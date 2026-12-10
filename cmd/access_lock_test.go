package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
)

const (
	lockedTokenBody = `{"error":"account_access_locked","error_description":"This account is under review."}`
	lockedAPIBody   = `{"errors":[{"code":"account_access_locked","detail":"This account is under review.","status":"403"}]}`
	lockedSignup    = `{"account_id":77,"environment_id":2,"user_id":3,"data_center":"eu","access_locked":true}`
)

// lockedSignupServer answers verify as the API does for an account created under review (no token);
// team.example.com emails get a join offer first, whose lookup names no account.
func lockedSignupServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/account_signup/code":
			body := decodeBody(t, r.Body)
			email, _ := body["email"].(string)
			if offer, _ := body["offer_join"].(bool); offer && strings.HasSuffix(email, "@team.example.com") {
				_, _ = fmt.Fprint(w, `{"join_available":true,"join_token":"jrt_abc","signup_token":"st_xyz"}`)
				return
			}
			_, _ = fmt.Fprint(w, lockedSignup)
		case strings.HasPrefix(r.URL.Path, "/v1/join_request_tokens/"):
			_, _ = fmt.Fprint(w, `{"domain":"team.example.com"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestAuthSignupVerify_UnderReviewSavesNothing(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "verify with a code", body: `{"email":"ada@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"eu"}`},
		{name: "verify that continues past a join offer", body: teamVerifyBody},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolatedHome(t)
			server := lockedSignupServer(t)

			var stdout, stderr string
			var err error
			printed := captureStderr(t, func() {
				stdout, stderr, err = executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--json", tc.body)
			})
			if err != nil {
				t.Fatalf("an account created under review is a success, got %v\nstderr: %s%s", err, stderr, printed)
			}
			if strings.Contains(printed, `"error":true`) {
				t.Errorf("expected no error envelope, got %s", printed)
			}

			var result map[string]any
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
			}
			if result["status"] != "under_review" || result["access_locked"] != true {
				t.Errorf("expected status under_review and access_locked, got %s", stdout)
			}
			if result["account_id"] != float64(77) || result["data_center"] != "eu" {
				t.Errorf("expected the server's account fields kept, got %s", stdout)
			}
			if _, ok := result["token"]; ok {
				t.Errorf("expected no token, got %s", stdout)
			}
			steps, _ := result["next_steps"].(string)
			for _, want := range []string{"under review", "No credentials", "cio auth login"} {
				if !strings.Contains(steps, want) {
					t.Errorf("next_steps should mention %q, got %q", want, steps)
				}
			}
			if _, err := client.ReadCredentials(); err == nil {
				t.Error("an account under review must not save credentials")
			}
		})
	}
}

func TestAuthSignupVerify_UnderReviewKeepsExistingLogin(t *testing.T) {
	isolatedHome(t)
	t.Setenv("CIO_HOME", t.TempDir())
	if err := client.WriteCredentials(&client.Credentials{ServiceAccountToken: "sa_live_previous", AccountID: "42", Region: "us"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	server := lockedSignupServer(t)

	if _, _, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--json",
		`{"email":"ada@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"eu"}`); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	creds, err := client.ReadCredentials()
	if err != nil || creds.ServiceAccountToken != "sa_live_previous" {
		t.Errorf("the existing login must be kept, got %+v, %v", creds, err)
	}
}

func TestAuthLogin_UnderReviewIsNamedAndNotSaved(t *testing.T) {
	isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, lockedTokenBody)
	}))
	t.Cleanup(server.Close)

	var err error
	printed := captureStderr(t, func() {
		_, _, err = executeCommand("auth", "login", "sa_live_locked", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatal("expected login to fail")
	}
	got := decodeCLIError(t, printed)
	if got.Code != output.CodeAccountUnderReview {
		t.Errorf("code = %q, want %q", got.Code, output.CodeAccountUnderReview)
	}
	if _, err := client.ReadCredentials(); err == nil {
		t.Error("a refused login must not save credentials")
	}
}

func TestAuthStatus_UnderReview(t *testing.T) {
	isolatedHome(t)
	t.Setenv("CIO_TOKEN", "sa_live_locked")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, lockedTokenBody)
	}))
	t.Cleanup(server.Close)

	stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["verified"] != false || result["verify_error_code"] != output.CodeAccountUnderReview {
		t.Errorf("expected verified=false with %s, got %s", output.CodeAccountUnderReview, stdout)
	}
	if msg, _ := result["verify_error"].(string); !strings.Contains(msg, "under review") {
		t.Errorf("verify_error should say the account is under review, got %q", msg)
	}
}

// Every command reaches the access lock through the shared error handling, at
// the token exchange or on the request itself; other 403s keep AUTHZ_ERROR.
func TestExecute_AccountUnderReview(t *testing.T) {
	cases := []struct {
		desc        string
		lockToken   bool
		path        string
		args        []string
		wantCode    string
		wantAPICall int32
	}{
		{desc: "the token exchange refuses the account", lockToken: true, path: "/v1/anything", wantCode: output.CodeAccountUnderReview},
		{desc: "the API refuses the account", path: "/v1/locked", wantCode: output.CodeAccountUnderReview, wantAPICall: 1},
		{desc: "another coded 403 stays an AUTHZ_ERROR", path: "/v1/forbidden", wantCode: output.CodeAuthzError, wantAPICall: 1},
		{desc: "a domain lookup reports the lock, not a bad domain", lockToken: true, args: []string{"domains", "get", "example.com", "--env-id", "1"}, wantCode: output.CodeAccountUnderReview},
		{desc: "a domain lookup refused for another reason is an AUTHZ_ERROR, not a bad domain", args: []string{"domains", "get", "example.com", "--env-id", "1"}, wantCode: output.CodeAuthzError, wantAPICall: 1},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			var apiCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/service_accounts/oauth/token" {
					if tc.lockToken {
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprint(w, lockedTokenBody)
						return
					}
					_, _ = fmt.Fprint(w, `{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`)
					return
				}
				apiCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
				if r.URL.Path == "/v1/locked" {
					_, _ = fmt.Fprint(w, lockedAPIBody)
					return
				}
				_, _ = fmt.Fprint(w, `{"errors":[{"code":"update_requires_edit_permission","detail":"Updating this one-time send requires the Edit permission.","status":"403"}]}`)
			}))
			t.Cleanup(server.Close)

			args := tc.args
			if args == nil {
				args = []string{"api", tc.path, "--no-preflight"}
			}
			args = append(args, "--api-url", server.URL, "--token", "sa_live_test123")
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestExecuteHelperProcess$", "--"}, args...)...)
			cmd.Env = append(os.Environ(), "CIO_EXECUTE_HELPER=1", "HOME="+t.TempDir())
			var stderr bytes.Buffer
			cmd.Stderr = &stderr

			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected a non-zero exit, got %v", err)
			}
			if exitErr.ExitCode() != output.ExitAuthz {
				t.Errorf("exit code = %d, want %d", exitErr.ExitCode(), output.ExitAuthz)
			}
			got := decodeCLIError(t, stderr.String())
			if got.Code != tc.wantCode {
				t.Errorf("code = %q, want %q\nstderr: %s", got.Code, tc.wantCode, stderr.String())
			}
			if tc.wantCode == output.CodeAccountUnderReview && !strings.Contains(got.Message, "under review") {
				t.Errorf("message should say the account is under review, got %q", got.Message)
			}
			if n := apiCalls.Load(); n != tc.wantAPICall {
				t.Errorf("API calls = %d, want %d (no retry)", n, tc.wantAPICall)
			}
		})
	}
}

// decodeCLIError reads the single error envelope printed to stderr.
func decodeCLIError(t *testing.T, stderr string) output.CLIError {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		if strings.Contains(line, `"error":true`) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("expected one error envelope, got %d:\n%s", len(lines), stderr)
	}
	var got output.CLIError
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("stderr should be a JSON error: %v\n%s", err, stderr)
	}
	return got
}

// A --jq filter must not hide that the account is under review and nothing was saved.
func TestAuthSignupVerify_UnderReviewIgnoresJQ(t *testing.T) {
	isolatedHome(t)
	server := lockedSignupServer(t)

	stdout, stderr, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--jq", ".account_id", "--json",
		`{"email":"ada@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"eu"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(stdout, `"status":"under_review"`) {
		t.Errorf("expected the whole under-review result, got %s", stdout)
	}
	if !strings.Contains(stderr, "JQ_NOT_APPLIED") {
		t.Errorf("expected a JQ_NOT_APPLIED warning, got %s", stderr)
	}
}

// The printed login keeps the --api-url and profile the signup used.
func TestAuthSignupVerify_UnderReviewLoginKeepsFlags(t *testing.T) {
	isolatedHome(t)
	t.Setenv("CIO_HOME", t.TempDir())
	t.Setenv("CIO_PROFILE", "")
	server := lockedSignupServer(t)

	stdout, _, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--profile", "new-account", "--json",
		`{"email":"ada@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"eu"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	want := "cio auth login --from-clipboard --wait --api-url " + server.URL + " --profile new-account"
	if steps, _ := result["next_steps"].(string); !strings.Contains(steps, want) {
		t.Errorf("next_steps should name %q, got %q", want, steps)
	}
}
