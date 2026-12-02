package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCostHeaders(t *testing.T) {
	tests := []struct {
		name        string
		quote       string
		wantConfirm string
		wantQuote   string
	}{
		{name: "asks by default", wantConfirm: "1"},
		{name: "carries an approved quote", quote: "newsletter.7.1.4200000.1900000000.sig", wantConfirm: "1", wantQuote: "newsletter.7.1.4200000.1900000000.sig"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(func() { SetAcceptQuote("") })
			SetAcceptQuote(tt.quote)
			var got http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()
			c := New(Config{BaseURL: server.URL, AccessToken: "test-jwt", RetryConfig: &RetryConfig{MaxRetries: 0, SleepFn: ContextSleep}})
			if _, err := c.Do(context.Background(), http.MethodGet, "/test", nil, nil); err != nil {
				t.Fatal(err)
			}
			if v := got.Get(confirmCostHeader); v != tt.wantConfirm {
				t.Errorf("%s = %q, want %q", confirmCostHeader, v, tt.wantConfirm)
			}
			if v := got.Get(acceptQuoteHeader); v != tt.wantQuote {
				t.Errorf("%s = %q, want %q", acceptQuoteHeader, v, tt.wantQuote)
			}
		})
	}
}

func TestSendCostIsReportedOnce(t *testing.T) {
	TakeSendCost()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/send" {
			w.Header().Set(sendCostHeader, "420")
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := New(Config{BaseURL: server.URL, AccessToken: "test-jwt", RetryConfig: &RetryConfig{MaxRetries: 0, SleepFn: ContextSleep}})

	if _, err := c.Do(context.Background(), http.MethodGet, "/other", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := TakeSendCost(); ok {
		t.Fatal("a response without the header reported a cost")
	}
	if _, err := c.Do(context.Background(), http.MethodPost, "/send", nil, nil); err != nil {
		t.Fatal(err)
	}
	if cents, ok := TakeSendCost(); !ok || cents != 420 {
		t.Fatalf("TakeSendCost() = %d, %v, want 420, true", cents, ok)
	}
	if _, ok := TakeSendCost(); ok {
		t.Fatal("the cost was reported twice")
	}
	if _, err := DoTrack(context.Background(), TrackRequest{TrackBaseURL: server.URL, Path: "/send", Body: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if cents, ok := TakeSendCost(); !ok || cents != 420 {
		t.Fatalf("a Track API send: TakeSendCost() = %d, %v, want 420, true", cents, ok)
	}
}

func TestCostHeadersSkipTheTokenExchange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { SetAcceptQuote("") })
	SetAcceptQuote("newsletter.7.1.4200000.1900000000.sig")
	got := map[string]http.Header{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got[r.URL.Path] = r.Header.Clone()
		if r.URL.Path == "/v1/service_accounts/oauth/token" {
			_, _ = w.Write([]byte(`{"access_token":"jwt-session-abc","token_type":"Bearer","expires_in":3600}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := New(Config{BaseURL: server.URL, ServiceAccountToken: "sa_live_test123", RetryConfig: &RetryConfig{MaxRetries: 0, SleepFn: ContextSleep}})
	if _, err := c.Do(context.Background(), http.MethodPost, "/send", nil, nil); err != nil {
		t.Fatal(err)
	}
	exchange, send := got["/v1/service_accounts/oauth/token"], got["/send"]
	if exchange == nil || send == nil {
		t.Fatalf("requests seen = %v, want the token exchange and the send", got)
	}
	if exchange.Get(confirmCostHeader) != "" || exchange.Get(acceptQuoteHeader) != "" {
		t.Errorf("the token exchange carried cost headers: %v", exchange)
	}
	if send.Get(confirmCostHeader) != "1" || send.Get(acceptQuoteHeader) == "" {
		t.Errorf("the send is missing its cost headers: %v", send)
	}
}

func TestValidQuote(t *testing.T) {
	tests := []struct {
		quote string
		want  bool
	}{
		{"newsletter.7.1.Ab-_9.k.4200000.1900000000.sig", true},
		{"", false},
		{"newsletter.7.1\r\nX-Evil: 1", false},
		{"newsletter 7", false},
		{strings.Repeat("a", 513), false},
	}
	for _, tt := range tests {
		if got := ValidQuote(tt.quote); got != tt.want {
			t.Errorf("ValidQuote(%q) = %v, want %v", tt.quote, got, tt.want)
		}
	}
}
