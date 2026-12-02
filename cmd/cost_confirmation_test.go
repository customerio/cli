package cmd

import (
	"bytes"
	"context"
	"net/http/httptest"

	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
)

func TestCostConfirmationError(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantCode string
		wantExit int
		wantMsg  string
	}{
		{
			name:     "a held send names its cost and the quote that approves it",
			status:   http.StatusPreconditionRequired,
			body:     `{"errors":[{"code":"cost_confirmation_required","detail":"Nothing was sent. The server explains the hold.","status":"428","meta":{"type":"newsletter","id":7,"cost_cents":420,"cost":"$4.20","audience":150,"audience_known":true,"quote":"newsletter.7.7.4200000.1900000000.sig"}}]}`,
			wantCode: "COST_CONFIRMATION_REQUIRED",
			wantExit: output.ExitAPI,
			wantMsg:  "Nothing was sent. The server explains the hold. To send it, run the same command again with --accept-quote newsletter.7.7.4200000.1900000000.sig.",
		},
		{
			name:     "a held send without a server message still names its cost and quote",
			status:   http.StatusPreconditionRequired,
			body:     `{"errors":[{"code":"cost_confirmation_required","status":"428","meta":{"type":"newsletter","id":7,"cost_cents":420,"cost":"$4.20","audience":150,"audience_known":true,"quote":"newsletter.7.7.4200000.1900000000.sig"}}]}`,
			wantCode: "COST_CONFIRMATION_REQUIRED",
			wantExit: output.ExitAPI,
			wantMsg:  "Nothing was sent. This send costs $4.20 from the Flex wallet. Ask the user to approve the cost first. To send it, run the same command again with --accept-quote newsletter.7.7.4200000.1900000000.sig.",
		},
		{
			name:     "another 428 stays an API error",
			status:   http.StatusPreconditionRequired,
			body:     `{"errors":[{"code":"something_else","detail":"x","status":"428"}]}`,
			wantCode: "API_ERROR",
			wantExit: output.ExitAPI,
		},
		{
			name:     "a held send with a negative cost stays an API error",
			status:   http.StatusPreconditionRequired,
			body:     `{"errors":[{"code":"cost_confirmation_required","status":"428","meta":{"cost_cents":-420,"quote":"newsletter.7.7.4200000.1900000000.sig"}}]}`,
			wantCode: "API_ERROR",
			wantExit: output.ExitAPI,
		},
		{
			name:     "a 401 exits as an authentication error",
			status:   http.StatusUnauthorized,
			body:     `{}`,
			wantCode: "AUTH_ERROR",
			wantExit: output.ExitAuth,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var exit int
			// Everything the command and Execute print goes to stderr, which must hold one error.
			stderr := captureStderr(t, func() {
				exit = exitStatus(handleAPIError(&client.APIError{StatusCode: tt.status, Body: []byte(tt.body)}))
			})
			if exit != tt.wantExit {
				t.Errorf("exit status = %d, want %d", exit, tt.wantExit)
			}
			var got struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(stderr)), &got); err != nil {
				t.Fatalf("stderr is not one JSON error: %q", stderr)
			}
			if got.Code != tt.wantCode {
				t.Fatalf("code = %q, want %q", got.Code, tt.wantCode)
			}
			if tt.wantCode != "COST_CONFIRMATION_REQUIRED" {
				return
			}
			if got.Details["accept_with"] != "--accept-quote newsletter.7.7.4200000.1900000000.sig" || got.Details["cost"] != "$4.20" || got.Details["audience"] != float64(150) {
				t.Errorf("details = %v", got.Details)
			}
			if got.Message != tt.wantMsg {
				t.Errorf("message = %q, want %q", got.Message, tt.wantMsg)
			}
		})
	}
}

func TestAcceptQuoteRefusesAMalformedQuote(t *testing.T) {
	// Flags persist on the shared root command between executeCommand calls.
	t.Cleanup(func() { _ = rootCmd.PersistentFlags().Set("accept-quote", "") })
	var err error
	stderr := captureStderr(t, func() {
		_, _, err = executeCommand("api", "/v1/environments", "--accept-quote", "abc\ndef")
	})
	if err == nil {
		t.Fatal("a malformed quote was accepted")
	}
	if !strings.Contains(stderr, "VALIDATION_ERROR") || !strings.Contains(stderr, "--accept-quote") {
		t.Errorf("stderr = %q, want a VALIDATION_ERROR naming --accept-quote", stderr)
	}
}

func TestReportSendCost(t *testing.T) {
	client.TakeSendCost()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-CIO-Send-Cost", "420")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := client.New(client.Config{BaseURL: server.URL, AccessToken: "test-jwt", RetryConfig: &client.RetryConfig{MaxRetries: 0, SleepFn: client.ContextSleep}})
	if _, err := c.Do(context.Background(), http.MethodPost, "/send", nil, nil); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	reportSendCost(cmd)
	if !strings.Contains(stderr.String(), `"code":"SEND_COST"`) || !strings.Contains(stderr.String(), "$4.20") {
		t.Errorf("stderr = %q, want a SEND_COST warning for $4.20", stderr.String())
	}
	stderr.Reset()
	reportSendCost(cmd)
	if stderr.Len() != 0 {
		t.Errorf("the cost was reported twice: %q", stderr.String())
	}
}
