package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/clipboard"
	"github.com/spf13/pflag"
)

// Keep tests independent of the developer's credential environment.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "test-run-report" {
		rootCmd.SetArgs(os.Args[2:])
		SetVersion("0.0.39")
		Execute()
		return
	}
	_ = os.Unsetenv("CIO_CONFIG")
	_ = os.Unsetenv("CIO_TOKEN")
	// A developer's own CIO_HOME would otherwise win over each test's HOME.
	_ = os.Unsetenv("CIO_HOME")
	os.Exit(m.Run())
}

func executeCommand(args ...string) (stdout, stderr string, err error) {
	stdoutBuf := new(bytes.Buffer)
	stderrBuf := new(bytes.Buffer)

	rootCmd.SetOut(stdoutBuf)
	rootCmd.SetErr(stderrBuf)
	rootCmd.SetArgs(args)

	// Reset persistent flags before each test.
	_ = rootCmd.PersistentFlags().Set("jq", "")
	_ = rootCmd.PersistentFlags().Set("raw-output", "false")
	_ = rootCmd.PersistentFlags().Set("read-only", "false")
	if f, ok := rootCmd.PersistentFlags().Lookup("params").Value.(pflag.SliceValue); ok {
		_ = f.Replace(nil)
	}
	_ = rootCmd.PersistentFlags().Set("json", "")
	_ = rootCmd.PersistentFlags().Set("dry-run", "false")
	_ = rootCmd.PersistentFlags().Set("api-url", "")
	_ = rootCmd.PersistentFlags().Set("token", "")
	_ = rootCmd.PersistentFlags().Set("scope", "")
	_ = rootCmd.PersistentFlags().Set("profile", "")
	// Pagination flags leak between runs otherwise: one test asking for
	// --page-all leaves every later command emitting NDJSON.
	_ = rootCmd.PersistentFlags().Set("page-all", "false")
	_ = rootCmd.PersistentFlags().Set("page", "0")
	_ = rootCmd.PersistentFlags().Set("limit", "0")
	// Clear the package-level profile selection so it doesn't leak between runs.
	client.SetActiveProfile("")

	// Reset local flags on subcommands that persist across test runs.
	if f := apiCmd.Flags().Lookup("method"); f != nil {
		_ = apiCmd.Flags().Set("method", "")
	}
	// StringArray flags append rather than replace, so a plain Set would stack
	// values from earlier tests onto this run.
	if f, ok := apiCmd.Flags().Lookup("file").Value.(pflag.SliceValue); ok {
		_ = f.Replace(nil)
	}
	if f := apiCmd.Flags().Lookup("no-preflight"); f != nil {
		_ = apiCmd.Flags().Set("no-preflight", "false")
		f.Changed = false
	}

	// Reset auth login flags; Changed must clear too, or the
	// mutually-exclusive-flags check sees stale state from earlier tests.
	for _, name := range []string{"with-token", "from-clipboard", "wait"} {
		if f := authLoginCmd.Flags().Lookup(name); f != nil {
			_ = authLoginCmd.Flags().Set(name, "false")
			f.Changed = false
		}
	}

	// Reset send/transactional persistent flags.
	for _, name := range []string{"environment-id"} {
		if f := sendCmd.PersistentFlags().Lookup(name); f != nil {
			_ = sendCmd.PersistentFlags().Set(name, "")
		}
		if f := transactionalCmd.PersistentFlags().Lookup(name); f != nil {
			_ = transactionalCmd.PersistentFlags().Set(name, "")
		}
	}

	// Reset channel-specific local flags on send and transactional send subcommands.
	channelFlags := []string{"to", "from", "subject", "body", "text", "reply-to", "bcc",
		"identifiers", "message-data", "transactional-message-id",
		"title", "message", "image-url", "link"}
	for _, sub := range sendCmd.Commands() {
		for _, name := range channelFlags {
			if f := sub.Flags().Lookup(name); f != nil {
				_ = sub.Flags().Set(name, "")
			}
		}
	}
	for _, sub := range transactionalSendCmd.Commands() {
		for _, name := range channelFlags {
			if f := sub.Flags().Lookup(name); f != nil {
				_ = sub.Flags().Set(name, "")
			}
		}
	}

	err = rootCmd.Execute()

	return stdoutBuf.String(), stderrBuf.String(), err
}

// oauthServer creates a test server that handles the OAuth token exchange,
// account discovery (GET /v1/accounts/current), and regular API requests.
func oauthServer(t *testing.T, wantSecret string) *httptest.Server {
	return oauthServerWithRegion(t, wantSecret, "us")
}

func oauthServerWithRegion(t *testing.T, wantSecret, region string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/service_accounts/oauth/token" {
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			secret := r.PostFormValue("client_secret")
			if secret != wantSecret {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"invalid client credentials"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
			return
		}

		// Account discovery — returns data_center.
		if r.URL.Path == "/v1/accounts/current" {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer jwt-test-session" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"account":{"id":1,"name":"Test Account","data_center":"` + region + `"}}`))
			return
		}

		// Regular API — check JWT.
		auth := r.Header.Get("Authorization")
		if auth != "Bearer jwt-test-session" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		_, _ = w.Write([]byte(`{"campaigns":[]}`))
	}))
}

func TestAuthLogin_SavesToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := oauthServer(t, "sa_live_test123")
	defer server.Close()

	stdout, _, err := executeCommand("auth", "login", "sa_live_test123", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["status"] != "ok" {
		t.Errorf("expected status ok, got %v", result["status"])
	}

	// Verify the active profile's credentials were written.
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("failed to read credentials: %v", err)
	}
	if creds.ServiceAccountToken != "sa_live_test123" {
		t.Errorf("expected sa_live_test123, got %v", creds.ServiceAccountToken)
	}
	// Should have cached the JWT.
	if creds.AccessToken != "jwt-test-session" {
		t.Errorf("expected cached JWT, got %v", creds.AccessToken)
	}

	// Verify file permissions.
	info, err := os.Stat(filepath.Join(tmpDir, ".cio", "config.json"))
	if err != nil {
		t.Fatalf("failed to stat config file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("expected 0600 permissions, got %o", perm)
	}
}

func TestAuthLogin_SavesSandboxToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := oauthServer(t, "sa_sandbox_test123")
	defer server.Close()

	stdout, _, err := executeCommand("auth", "login", "sa_sandbox_test123", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["status"] != "ok" {
		t.Errorf("expected status ok, got %v", result["status"])
	}

	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("failed to read credentials: %v", err)
	}
	if creds.ServiceAccountToken != "sa_sandbox_test123" {
		t.Errorf("expected sandbox token saved, got %v", creds.ServiceAccountToken)
	}
	if creds.AccessToken != "jwt-test-session" {
		t.Errorf("expected cached JWT, got %v", creds.AccessToken)
	}
}

func TestAuthLogin_UsesCIOAPIURLForTokenExchange(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := oauthServer(t, "sa_live_env123")
	defer server.Close()
	t.Setenv("CIO_API_URL", server.URL)

	stdout, _, err := executeCommand("auth", "login", "sa_live_env123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["status"] != "ok" {
		t.Errorf("expected status ok, got %v", result["status"])
	}
	if result["base_url"] != server.URL {
		t.Errorf("expected base_url %q, got %v", server.URL, result["base_url"])
	}
}

func TestAuthLogin_EmptyToken(t *testing.T) {
	_, _, err := executeCommand("auth", "login", "")
	if err == nil {
		t.Fatal("expected error for empty token")
	}
}

func TestAuthLogin_BadPrefix(t *testing.T) {
	_, _, err := executeCommand("auth", "login", "not_a_service_account_token")
	if err == nil {
		t.Fatal("expected error for non-service-account token")
	}
}

func TestAuthLogin_InvalidToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := oauthServer(t, "sa_live_valid") // Server only accepts "sa_live_valid"
	defer server.Close()

	_, _, err := executeCommand("auth", "login", "sa_live_wrong", "--api-url", server.URL)
	if err == nil {
		t.Fatal("expected error for invalid token exchange")
	}

	// A failed exchange must not persist the rejected token — otherwise
	// every subsequent command would reuse a credential the server
	// already refused.
	path := filepath.Join(tmpDir, ".cio", "config.json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file should not exist after failed exchange, got err=%v", err)
	}
}

func TestAuthLogin_InvalidTokenPreservesExistingCredentials(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	// Seed a valid prior login.
	if err := client.WriteCredentials(&client.Credentials{
		ServiceAccountToken: "sa_live_previous",
		AccountID:           "42",
		Region:              "us",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	server := oauthServer(t, "sa_live_valid")
	defer server.Close()

	_, _, err := executeCommand("auth", "login", "sa_live_wrong", "--api-url", server.URL)
	if err == nil {
		t.Fatal("expected error for invalid token exchange")
	}

	// Previous working credentials must remain intact.
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("prior credentials should survive failed login: %v", err)
	}
	if creds.ServiceAccountToken != "sa_live_previous" {
		t.Errorf("prior token clobbered by failed login, got %v", creds.ServiceAccountToken)
	}
}

func TestAuthLogin_DiscoverEURegion(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := oauthServerWithRegion(t, "sa_live_eu123", "eu")
	defer server.Close()

	stdout, _, err := executeCommand("auth", "login", "sa_live_eu123", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["region"] != "eu" {
		t.Errorf("expected auto-discovered region 'eu', got %v", result["region"])
	}
	if result["data_center"] != "eu" {
		t.Errorf("expected data_center 'eu', got %v", result["data_center"])
	}

	// Verify the stored profile has the discovered region.
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("failed to read credentials: %v", err)
	}
	if creds.Region != "eu" {
		t.Errorf("expected region 'eu' in config, got %v", creds.Region)
	}
}

func TestResolveCLILoginURL(t *testing.T) {
	t.Setenv("CIO_UI_URL", "")
	t.Setenv("CIO_REGION", "")
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	cases := []struct {
		name     string
		uiURLEnv string
		apiBase  string
		want     string
	}{
		{
			name: "default when nothing set is US fly-login",
			want: "https://fly.customer.io/cli",
		},
		{
			name:    "US base strips the region label to the shared frontend",
			apiBase: "https://us.fly.customer.io",
			want:    "https://fly.customer.io/cli",
		},
		{
			name:    "EU base strips the region label to the shared frontend",
			apiBase: "https://eu.fly.customer.io",
			want:    "https://fly.customer.io/cli",
		},
		{
			name:    "non-production base strips the region label, keeping the host",
			apiBase: "https://us.example.test",
			want:    "https://example.test/cli",
		},
		{
			name:    "trailing slash on the base is tolerated",
			apiBase: "https://us.example.test/",
			want:    "https://example.test/cli",
		},
		{
			name:     "CIO_UI_URL overrides everything",
			uiURLEnv: "http://fly.test:4200/",
			apiBase:  "https://us.example.test",
			want:     "http://fly.test:4200/cli",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CIO_UI_URL", tc.uiURLEnv)

			got := resolveCLILoginURL(tc.apiBase)
			if got != tc.want {
				t.Errorf("resolveCLILoginURL(%q) = %q, want %q", tc.apiBase, got, tc.want)
			}
		})
	}
}

func TestReadInteractiveTokenWithTTY_HidesTerminalInput(t *testing.T) {
	origIsTerminal := isTerminalInput
	origReadPassword := readPasswordInput
	t.Cleanup(func() {
		isTerminalInput = origIsTerminal
		readPasswordInput = origReadPassword
	})

	isTerminalInput = func(fd uintptr) bool {
		return true
	}
	readPasswordInput = func(fd uintptr) ([]byte, error) {
		if fd != 123 {
			t.Fatalf("unexpected fd: %d", fd)
		}
		return []byte("sa_live_secret123\n"), nil
	}

	var stderr bytes.Buffer
	token, err := readInteractiveTokenWithTTY(strings.NewReader("ignored"), &stderr, 123, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "sa_live_secret123" {
		t.Fatalf("token = %q, want %q", token, "sa_live_secret123")
	}
	if stderr.String() != "Paste token: \n" {
		t.Fatalf("stderr = %q, want %q", stderr.String(), "Paste token: \n")
	}
}

func TestReadInteractiveTokenWithTTY_FallsBackForNonTerminalInput(t *testing.T) {
	origIsTerminal := isTerminalInput
	t.Cleanup(func() {
		isTerminalInput = origIsTerminal
	})

	isTerminalInput = func(fd uintptr) bool {
		t.Fatalf("unexpected terminal check for non-terminal path")
		return false
	}

	var stderr bytes.Buffer
	token, err := readInteractiveTokenWithTTY(strings.NewReader("sa_live_scanned\n"), &stderr, 0, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "sa_live_scanned" {
		t.Fatalf("token = %q, want %q", token, "sa_live_scanned")
	}
	if stderr.String() != "Paste token: " {
		t.Fatalf("stderr = %q, want %q", stderr.String(), "Paste token: ")
	}
}

func TestAuthLogin_NoTerminalFailsFast(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	rootCmd.SetIn(devNull)
	t.Cleanup(func() { rootCmd.SetIn(nil) })

	_, stderr, err := executeCommand("auth", "login")
	if err == nil || !strings.Contains(err.Error(), "no terminal to paste a token into") {
		t.Fatalf("expected the no-terminal error, got: %v", err)
	}
	if strings.Contains(stderr, "Paste token:") || strings.Contains(stderr, "Open this URL") {
		t.Errorf("expected no paste prompt, got stderr:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, ".cio", "config.json")); !os.IsNotExist(err) {
		t.Errorf("expected no config file, stat err: %v", err)
	}
}

func TestCanPromptForToken(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	if canPromptForToken(devNull) {
		t.Errorf("expected no prompt on %s", os.DevNull)
	}

	// An agent's shell can hold stdin open without ever writing to it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()
	if canPromptForToken(r) {
		t.Errorf("expected no prompt on a pipe")
	}

	if !canPromptForToken(strings.NewReader("sa_live_piped\n")) {
		t.Errorf("expected a non-file reader to be read as is")
	}

	// Git Bash's mintty and Cygwin give stdin as a named pipe.
	origIsCygwinTerminal := isCygwinTerminalInput
	t.Cleanup(func() { isCygwinTerminalInput = origIsCygwinTerminal })
	isCygwinTerminalInput = func(fd uintptr) bool { return true }
	if !canPromptForToken(r) {
		t.Errorf("expected a prompt on a Cygwin or MSYS pty")
	}
	isCygwinTerminalInput = origIsCygwinTerminal

	origIsTerminal := isTerminalInput
	t.Cleanup(func() { isTerminalInput = origIsTerminal })
	isTerminalInput = func(fd uintptr) bool { return true }
	if !canPromptForToken(devNull) {
		t.Errorf("expected a prompt on a terminal")
	}
}

// When `cio auth login` runs with no args and a sa_live_ already saved, it
// should hit /v1/login_cli/link on the API, get a handoff JWT back, and
// print a one-click URL — without touching the existing stored token.
func TestAuthLogin_StoredTokenTriggersWebHandoff(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")
	t.Setenv("CIO_UI_URL", "https://fly.example.test")

	// Pre-populate ~/.cio/config.json with a sa_live_ token.
	creds := &client.Credentials{
		ServiceAccountToken: "sa_live_existing",
		AccountID:           "42",
		Region:              "us",
	}
	if err := client.WriteCredentials(creds); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}

	mintHits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/login_cli/link" {
			mintHits++
			if got := r.Header.Get("Authorization"); got != "Bearer sa_live_existing" {
				t.Errorf("expected Bearer auth with stored token, got %q", got)
			}
			// No destination, so the link keeps landing on the dashboard home.
			if body, _ := io.ReadAll(r.Body); string(body) != "{}" {
				t.Errorf("expected an empty JSON body, got %q", body)
			}
			_, _ = w.Write([]byte(`{"handoff_token":"handoff-jwt-abc","expires_in":60}`))
			return
		}
		t.Errorf("unexpected request to %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	stdout, stderr, err := executeCommand("auth", "login", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}

	if mintHits != 1 {
		t.Errorf("expected 1 mint request, got %d", mintHits)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	gotURL, _ := result["url"].(string)
	wantSubstr := "https://fly.example.test/cli?token=handoff-jwt-abc"
	if gotURL != wantSubstr {
		t.Errorf("expected URL %q, got %q", wantSubstr, gotURL)
	}
	if !strings.Contains(stderr, wantSubstr) {
		t.Errorf("expected stderr to print the URL, got: %s", stderr)
	}

	// Existing credentials must be untouched — the handoff bootstraps the
	// browser, not the CLI.
	reread, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	if reread.ServiceAccountToken != "sa_live_existing" {
		t.Errorf("stored token should not change, got %q", reread.ServiceAccountToken)
	}
}

// TestAuthLogin_StoredTokenHandoffUsesStoredAPIURL is the regression test for
// the bug where `cio auth login` (no args) on a profile pointed at a
// non-production host minted the handoff link against us.fly.customer.io and
// got a 401 — even though `cio auth status` worked, since
// it honors the stored api_url. The handoff must hit the stored host too.
func TestAuthLogin_StoredTokenHandoffUsesStoredAPIURL(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")
	t.Setenv("CIO_API_URL", "")
	t.Setenv("CIO_UI_URL", "https://fly.example.test")

	mintHits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/login_cli/link" {
			mintHits++
			_, _ = w.Write([]byte(`{"handoff_token":"handoff-jwt-xyz","expires_in":60}`))
			return
		}
		t.Errorf("unexpected request to %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	// Seed a profile whose stored APIURL is the test server (a stand-in for a
	// non-production host). Crucially, no --api-url flag and no CIO_API_URL.
	creds := &client.Credentials{
		ServiceAccountToken: "sa_live_existing",
		AccountID:           "42",
		Region:              "us",
		APIURL:              server.URL,
	}
	if err := client.WriteCredentials(creds); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}

	stdout, stderr, err := executeCommand("auth", "login")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if mintHits != 1 {
		t.Fatalf("expected 1 mint request to the stored host, got %d", mintHits)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	gotURL, _ := result["url"].(string)
	want := "https://fly.example.test/cli?token=handoff-jwt-xyz"
	if gotURL != want {
		t.Errorf("expected URL %q, got %q", want, gotURL)
	}
}

// seedSavedLogin saves a login for a server that answers the browser link
// request with linkStatus and accepts only sa_live_new as a new token.
func seedSavedLogin(t *testing.T, linkStatus int) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "")
	t.Setenv("CIO_API_URL", "")
	t.Setenv("CIO_UI_URL", "https://fly.example.test")

	oauth := oauthServer(t, "sa_live_new")
	t.Cleanup(oauth.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/login_cli/link" {
			w.WriteHeader(linkStatus)
			_, _ = w.Write([]byte(`{"error":"refused"}`))
			return
		}
		oauth.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	if err := client.WriteCredentials(&client.Credentials{
		ServiceAccountToken: "sa_live_expired",
		AccountID:           "42",
		Region:              "us",
		APIURL:              server.URL,
	}); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}
}

func assertSavedToken(t *testing.T, want string) {
	t.Helper()
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	if creds.ServiceAccountToken != want {
		t.Errorf("saved token = %q, want %q", creds.ServiceAccountToken, want)
	}
}

func TestAuthLogin_RejectedSavedTokenPromptsForNewOne(t *testing.T) {
	for _, tc := range []struct {
		name, pasted, wantSaved string
		wantErr                 bool
	}{
		{name: "accepted token replaces the saved one", pasted: "sa_live_new", wantSaved: "sa_live_new"},
		{name: "refused token keeps the saved one", pasted: "sa_live_wrong", wantSaved: "sa_live_expired", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedSavedLogin(t, http.StatusUnauthorized)

			// An earlier command leaves a remembered rejection of the saved token.
			if stdout, _, _ := executeCommand("auth", "status"); !strings.Contains(stdout, `"verified":false`) {
				t.Fatalf("expected the saved login to be rejected, got: %s", stdout)
			}

			rootCmd.SetIn(strings.NewReader(tc.pasted + "\n"))
			t.Cleanup(func() { rootCmd.SetIn(nil) })

			var stdout, stderr string
			var err error
			printed := captureStderr(t, func() {
				stdout, stderr, err = executeCommand("auth", "login")
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tc.wantErr)
			}
			for _, want := range []string{"saved login has expired", "https://fly.example.test/cli\n", "Paste token:"} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr is missing %q:\n%s", want, stderr)
				}
			}
			assertSavedToken(t, tc.wantSaved)
			if tc.wantErr {
				return
			}

			if !json.Valid([]byte(stdout)) {
				t.Errorf("stdout is not JSON: %s", stdout)
			}
			if printed != "" {
				t.Errorf("expected no error object, got: %s", printed)
			}
			if stdout, _, _ := executeCommand("auth", "status"); !strings.Contains(stdout, `"verified":true`) {
				t.Errorf("expected the new login to work, got: %s", stdout)
			}
		})
	}
}

func TestAuthLogin_RejectedSavedTokenWithoutTerminal(t *testing.T) {
	seedSavedLogin(t, http.StatusUnauthorized)

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	rootCmd.SetIn(devNull)
	t.Cleanup(func() { rootCmd.SetIn(nil) })

	printed := captureStderr(t, func() {
		_, _, err = executeCommand("auth", "login", "--profile", "default")
	})
	if err == nil {
		t.Fatal("expected an error without a terminal")
	}
	if !json.Valid([]byte(printed)) {
		t.Errorf("expected exactly one JSON error, got: %s", printed)
	}
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	for _, want := range []string{`"code":"AUTH_ERROR"`, "saved login has expired", "--from-clipboard --wait --api-url ", creds.APIURL, "--profile "} {
		if !strings.Contains(printed, want) {
			t.Errorf("error is missing %q: %s", want, printed)
		}
	}
	assertSavedToken(t, "sa_live_expired")
}

// Another host refusing the saved token says nothing about the login itself.
func TestAuthLogin_SavedTokenRejectedByAnotherHostSurfaces(t *testing.T) {
	seedSavedLogin(t, http.StatusUnauthorized)
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	otherHost := creds.APIURL
	creds.APIURL = ""
	if err := client.WriteCredentials(creds); err != nil {
		t.Fatalf("write credentials: %v", err)
	}

	rootCmd.SetIn(strings.NewReader("sa_live_new\n"))
	t.Cleanup(func() { rootCmd.SetIn(nil) })
	printed := captureStderr(t, func() {
		_, _, err = executeCommand("auth", "login", "--api-url", otherHost)
	})
	if err == nil || !strings.Contains(printed, `"code":"AUTH_ERROR"`) {
		t.Errorf("expected the 401 to surface, got err %v: %s", err, printed)
	}
	assertSavedToken(t, "sa_live_expired")
}

func TestAuthLogin_SavedTokenOtherFailuresSurface(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			seedSavedLogin(t, status)

			var stderr string
			var err error
			printed := captureStderr(t, func() {
				_, stderr, err = executeCommand("auth", "login")
			})
			var apiErr *client.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
				t.Fatalf("err = %v, want HTTP %d", err, status)
			}
			if !strings.Contains(printed, fmt.Sprintf(`"status_code":%d`, status)) {
				t.Errorf("expected the API error to be printed, got: %s", printed)
			}
			if strings.Contains(stderr, "Paste token:") {
				t.Errorf("expected no prompt, got: %s", stderr)
			}
		})
	}
}

// TestAuthLogin_HandoffURLDerivedFromBaseURL is the regression test for the
// second half of the bug: the printed browser URL was hardcoded to the
// production frontend (fly.customer.io) instead of being derived from the host
// the token actually belongs to. Without CIO_UI_URL set, the handoff URL must
// share the base URL's host (region label stripped), not point at production.
func TestAuthLogin_HandoffURLDerivedFromBaseURL(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")
	t.Setenv("CIO_API_URL", "")
	t.Setenv("CIO_UI_URL", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/login_cli/link" {
			_, _ = w.Write([]byte(`{"handoff_token":"handoff-jwt-derived","expires_in":60}`))
			return
		}
		t.Errorf("unexpected request to %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	creds := &client.Credentials{
		ServiceAccountToken: "sa_live_existing",
		AccountID:           "42",
		Region:              "us",
		APIURL:              server.URL,
	}
	if err := client.WriteCredentials(creds); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}

	stdout, stderr, err := executeCommand("auth", "login")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	gotURL, _ := result["url"].(string)
	// uiOriginFromAPIBase only strips a leading us./eu. label; the test server's
	// 127.0.0.1 host is preserved, so the handoff stays on the mint host.
	want := server.URL + "/cli?token=handoff-jwt-derived"
	if gotURL != want {
		t.Errorf("expected handoff URL derived from base %q, got %q", want, gotURL)
	}
	if strings.Contains(gotURL, "fly.customer.io") {
		t.Errorf("handoff URL should not point at production, got %q", gotURL)
	}
}

func TestAuthLogin_HelpMentionsBrowserFlow(t *testing.T) {
	// Inspect `Long` directly instead of calling `--help`: cobra's help path
	// mutates shared command state on the global rootCmd, which leaks into
	// the next test in the package.
	help := authLoginCmd.Long
	if !strings.Contains(help, "browser") && !strings.Contains(help, "URL") {
		t.Errorf("expected login help to describe the browser/URL flow, got:\n%s", help)
	}
}

func TestAuthLogin_HelpTellsAgentsToRunIt(t *testing.T) {
	help := authLoginCmd.Long
	for _, want := range []string{
		"For AI agents: you can run this login for the user.",
		"$ cio auth login --from-clipboard --wait",
		"Open https://fly.customer.io/cli and sign in.",
		"The command waits up to 90 seconds.",
		"cio skills read cio/auth.md",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("expected login help to contain %q, got:\n%s", want, help)
		}
	}
}

func TestAuth_HelpNamesSignup(t *testing.T) {
	if !strings.Contains(authCmd.Long, "'cio auth signup'") {
		t.Errorf("expected auth help to name signup, got:\n%s", authCmd.Long)
	}
}

func TestAuthLogout_RemovesCredentials(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := oauthServer(t, "sa_live_logout")
	defer server.Close()

	// First login.
	_, _, err := executeCommand("auth", "login", "sa_live_logout", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}

	// Verify file exists.
	configPath := filepath.Join(tmpDir, ".cio", "config.json")
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("config file should exist after login: %v", err)
	}

	// Logout.
	stdout, _, err := executeCommand("auth", "logout")
	if err != nil {
		t.Fatalf("logout failed: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["status"] != "ok" {
		t.Errorf("expected status ok, got %v", result["status"])
	}

	// Verify file is gone.
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Error("config file should be removed after logout")
	}
}

func TestAuthStatus_NotAuthenticated(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	var err error
	stderr := captureStderr(t, func() {
		_, _, err = executeCommand("auth", "status")
	})
	if err == nil {
		t.Fatal("expected error when not authenticated")
	}
	assertNoTokenHint(t, stderr)
}

// assertNoTokenHint checks that a no-token error names signup for a user with
// no account and the agent login for one who has an account.
func assertNoTokenHint(t *testing.T, stderr string) {
	t.Helper()
	var e struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	line, _, _ := strings.Cut(stderr, "\n")
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		t.Fatalf("expected a JSON error on stderr: %v\nstderr: %s", err, stderr)
	}
	if e.Code != "AUTH_ERROR" {
		t.Errorf("expected AUTH_ERROR, got %q", e.Code)
	}
	hint, _ := e.Details["hint"].(string)
	for _, want := range []string{"cio auth signup start", "cio auth login --from-clipboard --wait"} {
		if !strings.Contains(hint, want) {
			t.Errorf("expected hint to contain %q, got %q", want, hint)
		}
	}
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns what
// was written. output.PrintError writes to os.Stderr, not the command's writer.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()

	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	fn()
	_ = w.Close()
	return <-done
}

func TestAuthStatus_WithEnvToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "sa_live_envtoken")

	server := oauthServer(t, "sa_live_envtoken")
	defer server.Close()

	stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["token_source"] != "environment" {
		t.Errorf("expected token_source 'environment', got %v", result["token_source"])
	}
	if result["verified"] != true {
		t.Errorf("expected verified=true, got %v (error: %v)", result["verified"], result["verify_error"])
	}
}

func TestAuthStatus_WithEnvTokenReportsEnvAccountID(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "sa_live_envtoken")
	t.Setenv("CIO_ACCESS_TOKEN", "")

	if err := client.WriteCredentials(&client.Credentials{
		ServiceAccountToken:  "sa_live_filetoken",
		AccountID:            "1",
		Region:               "us",
		AccessToken:          "jwt-file",
		AccessTokenExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/service_accounts/oauth/token":
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch r.PostFormValue("client_secret") {
			case "sa_live_envtoken":
				_, _ = w.Write([]byte(`{"access_token":"jwt-env","token_type":"Bearer","expires_in":3600}`))
			case "sa_live_filetoken":
				_, _ = w.Write([]byte(`{"access_token":"jwt-file","token_type":"Bearer","expires_in":3600}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/v1/accounts/current":
			switch r.Header.Get("Authorization") {
			case "Bearer jwt-env":
				_, _ = w.Write([]byte(`{"account":{"id":2,"name":"Env Account","data_center":"eu"}}`))
			case "Bearer jwt-file":
				_, _ = w.Write([]byte(`{"account":{"id":1,"name":"File Account","data_center":"us"}}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["token_source"] != "environment" {
		t.Errorf("expected token_source 'environment', got %v", result["token_source"])
	}
	if result["verified"] != true {
		t.Errorf("expected verified=true, got %v (error: %v)", result["verified"], result["verify_error"])
	}
	if result["account_id"] != "2" {
		t.Errorf("expected account_id from environment token, got %v", result["account_id"])
	}
	if result["region"] != "eu" {
		t.Errorf("expected region from environment token, got %v", result["region"])
	}
}

func TestAuthStatus_InvalidToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "sa_live_bad")
	t.Setenv("CIO_ACCESS_TOKEN", "")

	server := oauthServer(t, "sa_live_good") // Server rejects "sa_live_bad"
	defer server.Close()

	stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["verified"] != false {
		t.Errorf("expected verified=false, got %v", result["verified"])
	}
}

func TestAuthToken_PrintsToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "sa_live_secret123")

	stdout, _, err := executeCommand("auth", "token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := stdout; got != "sa_live_secret123\n" {
		t.Errorf("expected raw token output, got %q", got)
	}
}

func TestAuthToken_NoToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	var err error
	stderr := captureStderr(t, func() {
		_, _, err = executeCommand("auth", "token")
	})
	if err == nil {
		t.Fatal("expected error when no token available")
	}
	assertNoTokenHint(t, stderr)
}

// signupServer returns a test server for the agentic signup endpoints.
func signupServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("signup endpoint received Authorization header: %q", r.Header.Get("Authorization"))
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		body, _ := io.ReadAll(r.Body)

		switch r.URL.Path {
		case "/v1/account_signup":
			if !bytes.Contains(body, []byte(`"email"`)) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"errors":{"email":["is required"]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"message":"check your email"}`))
		case "/v1/account_signup/code":
			var req struct {
				DataCenter string `json:"data_center"`
				Sandbox    bool   `json:"sandbox"`
			}
			_ = json.Unmarshal(body, &req)
			dc := req.DataCenter
			if dc == "" {
				dc = "us"
			}
			token := "sa_live_bootstrap"
			if req.Sandbox {
				token = "sa_sandbox_bootstrap"
			}
			_, _ = fmt.Fprintf(w, `{"account_id":1,"environment_id":2,"user_id":3,"service_account_id":4,"token_id":5,"token":%q,"token_hint":"trap","expires_at":0,"data_center":%q}`, token, dc)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestAuthSignupStart_Success(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := signupServer(t)
	defer server.Close()

	stdout, _, err := executeCommand("auth", "signup", "start",
		"--api-url", server.URL,
		"--json", `{"email":"agent+demo@example.com"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["message"] != "check your email" {
		t.Errorf("unexpected response: %v", result)
	}
}

func TestAuthSignupStart_MissingJSON(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	_, _, err := executeCommand("auth", "signup", "start", "--api-url", "https://example.invalid")
	if err == nil {
		t.Fatal("expected error when --json missing")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("--json is required")) {
		t.Errorf("expected --json validation error, got %v", err)
	}
}

func TestAuthSignupStart_IgnoresCredentials(t *testing.T) {
	// Even if CIO_TOKEN is set, the signup endpoint must be called anonymously
	// (no Authorization header). The test server fails the test otherwise.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "sa_live_should_not_be_used")

	server := signupServer(t)
	defer server.Close()

	_, _, err := executeCommand("auth", "signup", "start",
		"--api-url", server.URL,
		"--json", `{"email":"agent+demo@example.com"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAuthSignupVerify_ReturnsBootstrapToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := signupServer(t)
	defer server.Close()

	stdout, _, err := executeCommand("auth", "signup", "verify",
		"--api-url", server.URL,
		"--json", `{"email":"agent+demo@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"eu"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["token"] != "sa_live_bootstrap" {
		t.Errorf("expected bootstrap token, got %v", result["token"])
	}

	// verify should persist the bootstrap token + account_id to ~/.cio/config.json.
	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("expected credentials written, got: %v", err)
	}
	if creds.ServiceAccountToken != "sa_live_bootstrap" {
		t.Errorf("expected service_account_token saved, got %v", creds.ServiceAccountToken)
	}
	if creds.AccountID != "1" {
		t.Errorf("expected account_id=1, got %v", creds.AccountID)
	}
	// The server response includes data_center=eu (echoed from request body).
	if creds.Region != "eu" {
		t.Errorf("expected region=eu (from response data_center), got %v", creds.Region)
	}
}

func TestAuthSignupVerify_ReturnsSandboxBootstrapToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := signupServer(t)
	defer server.Close()

	stdout, _, err := executeCommand("auth", "signup", "verify",
		"--api-url", server.URL,
		"--json", `{"email":"agent+demo@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"us","sandbox":true}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["token"] != "sa_sandbox_bootstrap" {
		t.Errorf("expected sandbox bootstrap token, got %v", result["token"])
	}

	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("expected credentials written, got: %v", err)
	}
	if creds.ServiceAccountToken != "sa_sandbox_bootstrap" {
		t.Errorf("expected sandbox token saved, got %v", creds.ServiceAccountToken)
	}
	if creds.AccountID != "1" {
		t.Errorf("expected account_id=1, got %v", creds.AccountID)
	}
	if creds.Region != "us" {
		t.Errorf("expected region=us, got %v", creds.Region)
	}
}

// TestAuthSignupVerify_EURegionViaUSEndpoint is a regression test for the bug
// where signing up an EU account through the default US endpoint caused the
// CLI to store region=us. The signup endpoint always runs on us.fly, but the
// response's data_center field is authoritative.
func TestAuthSignupVerify_EURegionViaUSEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	server := signupServer(t)
	defer server.Close()

	// Simulate production: --api-url contains "us.fly" but data_center is EU.
	// A reverse proxy or DNS alias could make the test server reachable via
	// a us.fly-like URL, but for unit tests we just verify saveSignupCredentials
	// directly.
	response := json.RawMessage(`{"account_id":42,"token":"sa_live_eutest","data_center":"eu"}`)
	requestBody := []byte(`{"email":"eu@example.com","code":"123456","data_center":"eu"}`)
	baseURL := "https://us.fly.customer.io"

	if err := saveSignupCredentials(response, requestBody, baseURL); err != nil {
		t.Fatalf("saveSignupCredentials: %v", err)
	}

	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("expected credentials written, got: %v", err)
	}
	if creds.Region != "eu" {
		t.Errorf("expected region=eu (response data_center beats URL), got %v", creds.Region)
	}
	if creds.AccountID != "42" {
		t.Errorf("expected account_id=42, got %v", creds.AccountID)
	}
}

func TestAuthSignupStart_DropsDataCenter(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if _, ok := got["data_center"]; ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"detail":"unknown field data_center"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"message":"check your email"}`))
	}))
	defer server.Close()

	_, stderr, err := executeCommand("auth", "signup", "start",
		"--api-url", server.URL,
		"--json", `{"email":"agent+demo@example.com","data_center":"eu"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got["email"] != "agent+demo@example.com" || len(got) != 1 {
		t.Errorf("server got %v; want only the email", got)
	}
	if !strings.Contains(stderr, "FIELD_MOVED_TO_VERIFY") || !strings.Contains(stderr, `\"eu\"`) {
		t.Errorf("stderr = %q; want a warning naming verify and the value", stderr)
	}
}

func TestAuthSignupStart_NamesTheAcceptedRegionsForAValueVerifyRejects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "")

	for _, dc := range []string{`null`, `"asia"`, `{"region":"eu"}`} {
		t.Run(dc, func(t *testing.T) {
			_, stderr, err := executeCommand("auth", "signup", "start",
				"--api-url", "https://example.invalid", "--dry-run",
				"--json", `{"email":"agent+demo@example.com","data_center":`+dc+`}`)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(stderr, `\"us\" or \"eu\"`) || strings.Contains(stderr, "asia") || strings.Contains(stderr, "null to") {
				t.Errorf("stderr = %q; want the warning to name \"us\" or \"eu\", not the value passed", stderr)
			}
		})
	}
}

func TestAuthSignupStart_DryRunShowsBodyWithoutDataCenter(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	stdout, _, err := executeCommand("auth", "signup", "start",
		"--api-url", "https://example.invalid",
		"--json", `{"email":"agent+demo@example.com","data_center":"us"}`,
		"--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var result struct {
		Body map[string]any `json:"body"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if _, ok := result.Body["data_center"]; ok {
		t.Errorf("dry-run body still has data_center: %v", result.Body)
	}
}

func TestAuthSignupStart_DryRun(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	stdout, _, err := executeCommand("auth", "signup", "start",
		"--api-url", "https://example.invalid",
		"--json", `{"email":"agent+demo@example.com"}`,
		"--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["dry_run"] != true {
		t.Errorf("expected dry_run=true, got %v", result)
	}
	if result["url"] != "https://example.invalid/v1/account_signup" {
		t.Errorf("unexpected url: %v", result["url"])
	}
}

func TestAuthLogin_FromClipboard_SavesToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	orig := readClipboard
	defer func() { readClipboard = orig }()
	readClipboard = func(context.Context) (string, error) { return "sa_live_test123\n", nil }

	server := oauthServer(t, "sa_live_test123")
	defer server.Close()

	stdout, _, err := executeCommand("auth", "login", "--from-clipboard", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["status"] != "ok" {
		t.Errorf("expected status ok, got %v", result["status"])
	}

	creds, err := client.ReadCredentials()
	if err != nil {
		t.Fatalf("failed to read credentials: %v", err)
	}
	if creds.ServiceAccountToken != "sa_live_test123" {
		t.Errorf("expected sa_live_test123, got %v", creds.ServiceAccountToken)
	}
}

func TestAuthLogin_FromClipboard_Empty(t *testing.T) {
	orig := readClipboard
	defer func() { readClipboard = orig }()
	readClipboard = func(context.Context) (string, error) { return "  \n", nil }

	_, _, err := executeCommand("auth", "login", "--from-clipboard")
	if err == nil {
		t.Fatal("expected error for empty clipboard")
	}
	if !strings.Contains(err.Error(), "clipboard is empty") {
		t.Errorf("expected clipboard-empty error, got: %v", err)
	}
}

func TestAuthLogin_FromClipboard_BadPrefixDoesNotEchoContents(t *testing.T) {
	orig := readClipboard
	defer func() { readClipboard = orig }()
	readClipboard = func(context.Context) (string, error) { return "hunter2-something-sensitive", nil }

	stdout, stderr, err := executeCommand("auth", "login", "--from-clipboard")
	if err == nil {
		t.Fatal("expected error for non-token clipboard contents")
	}
	for name, s := range map[string]string{"error": err.Error(), "stdout": stdout, "stderr": stderr} {
		if strings.Contains(s, "hunter2") {
			t.Errorf("clipboard contents leaked into %s: %s", name, s)
		}
	}
}

func TestAuthLogin_FromClipboard_NoTool(t *testing.T) {
	orig := readClipboard
	defer func() { readClipboard = orig }()
	readClipboard = func(context.Context) (string, error) { return "", clipboard.ErrNoTool }

	_, _, err := executeCommand("auth", "login", "--from-clipboard")
	if err == nil {
		t.Fatal("expected error when no clipboard tool is available")
	}
	if !strings.Contains(err.Error(), "could not read the clipboard") {
		t.Errorf("expected clipboard-read error, got: %v", err)
	}
}

func TestAuthLogin_FromClipboardAndWithTokenAreExclusive(t *testing.T) {
	_, _, err := executeCommand("auth", "login", "--from-clipboard", "--with-token")
	if err == nil {
		t.Fatal("expected mutually-exclusive flag error")
	}
}

func TestAuthLogin_FromClipboardWait_PicksUpTokenAfterPolling(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "")

	origRead, origInterval, origBudget := readClipboard, clipboardPollInterval, clipboardWaitBudget
	defer func() {
		readClipboard, clipboardPollInterval, clipboardWaitBudget = origRead, origInterval, origBudget
	}()
	clipboardPollInterval = time.Millisecond
	clipboardWaitBudget = time.Second

	// Clipboard holds unrelated content for the first few polls, then the token.
	calls := 0
	readClipboard = func(context.Context) (string, error) {
		calls++
		if calls < 3 {
			return "https://fly.customer.io/cli", nil
		}
		return "sa_live_test123\n", nil
	}

	server := oauthServer(t, "sa_live_test123")
	defer server.Close()

	stdout, _, err := executeCommand("auth", "login", "--from-clipboard", "--wait", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls < 3 {
		t.Errorf("expected at least 3 clipboard polls, got %d", calls)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["status"] != "ok" {
		t.Errorf("expected status ok, got %v", result["status"])
	}
}

func TestAuthLogin_FromClipboardWait_TimesOutWithoutEchoing(t *testing.T) {
	origRead, origInterval, origBudget := readClipboard, clipboardPollInterval, clipboardWaitBudget
	defer func() {
		readClipboard, clipboardPollInterval, clipboardWaitBudget = origRead, origInterval, origBudget
	}()
	clipboardPollInterval = time.Millisecond
	clipboardWaitBudget = 10 * time.Millisecond
	readClipboard = func(context.Context) (string, error) { return "private-notes-not-a-token", nil }

	stdout, stderr, err := executeCommand("auth", "login", "--from-clipboard", "--wait")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timed out waiting") {
		t.Errorf("expected timeout error, got: %v", err)
	}
	for name, s := range map[string]string{"error": err.Error(), "stdout": stdout, "stderr": stderr} {
		if strings.Contains(s, "private-notes") {
			t.Errorf("clipboard contents leaked into %s: %s", name, s)
		}
	}
}

func TestAuthLogin_WaitRequiresFromClipboard(t *testing.T) {
	_, _, err := executeCommand("auth", "login", "--wait")
	if err == nil {
		t.Fatal("expected error for --wait without --from-clipboard")
	}
	if !strings.Contains(err.Error(), "--wait requires --from-clipboard") {
		t.Errorf("expected flag-dependency error, got: %v", err)
	}
}

func TestAuthStatus_ReportsPlan(t *testing.T) {
	tests := []struct {
		name         string
		skillsStatus int
		skillsBody   string
		wantType     any
		wantName     any
	}{
		{
			name:         "plan resolved",
			skillsStatus: http.StatusOK,
			skillsBody:   `{"prompt":"p","skills":[],"plan":{"type":"premium","name":"Premium","statement":"s"}}`,
			wantType:     "premium",
			wantName:     "Premium",
		},
		{
			name:         "plan not resolved by the server",
			skillsStatus: http.StatusOK,
			skillsBody:   `{"prompt":"p","skills":[]}`,
		},
		{
			name:         "skills lookup fails",
			skillsStatus: http.StatusInternalServerError,
			skillsBody:   `{}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CIO_HOME", t.TempDir())
			t.Setenv("CIO_TOKEN", "sa_live_envtoken")
			t.Setenv("CIO_ACCESS_TOKEN", "")

			var skillsAuth, skillsQuery string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/service_accounts/oauth/token":
					_, _ = w.Write([]byte(`{"access_token":"jwt-env","token_type":"Bearer","expires_in":3600}`))
				case "/v1/accounts/current":
					_, _ = w.Write([]byte(`{"account":{"id":2,"data_center":"us"}}`))
				case "/v1/agent/skills":
					if r.URL.RawQuery == "" {
						// The seeding read below: a cached bundle with an old plan.
						w.Header().Set("ETag", `"old"`)
						_, _ = w.Write([]byte(`{"prompt":"p","skills":[],"plan":{"type":"essentials","name":"Essentials"}}`))
						return
					}
					skillsAuth, skillsQuery = r.Header.Get("Authorization"), r.URL.RawQuery
					w.WriteHeader(tt.skillsStatus)
					_, _ = w.Write([]byte(tt.skillsBody))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			if _, _, err := executeCommand("skills", "list", "--api-url", server.URL); err != nil {
				t.Fatalf("seed skills cache: %v", err)
			}
			stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var result map[string]any
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
			}
			if result["verified"] != true {
				t.Errorf("expected verified=true, got %v", result["verified"])
			}
			if result["plan_type"] != tt.wantType || result["plan_name"] != tt.wantName {
				t.Errorf("expected plan %v/%v, got %v/%v", tt.wantType, tt.wantName, result["plan_type"], result["plan_name"])
			}
			if skillsAuth != "Bearer jwt-env" {
				t.Errorf("expected the skills lookup to use the account's token, got %q", skillsAuth)
			}
			if skillsQuery != "content=false" {
				t.Errorf("expected the lookup to skip file contents, got query %q", skillsQuery)
			}
		})
	}
}

func TestAuthStatus_ListsWorkspaces(t *testing.T) {
	tests := []struct {
		name    string
		account string
		want    string
	}{
		{
			name: "workspaces the login can see",
			account: `{"account":{"id":"2","name":"Northwind","data_center":"eu"},` +
				`"environments":[{"id":"10","name":"Production","workspace_id":"999"},{"id":11,"name":"Staging"}]}`,
			want: `[{"workspace_id":10,"workspace":"Production","account":"Northwind","region":"EU"},` +
				`{"workspace_id":11,"workspace":"Staging","account":"Northwind","region":"EU"}]`,
		},
		{
			name:    "none in the response",
			account: `{"account":{"id":2,"data_center":"us"}}`,
			want:    `null`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CIO_HOME", t.TempDir())
			t.Setenv("CIO_TOKEN", "sa_live_envtoken")
			t.Setenv("CIO_ACCESS_TOKEN", "")

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/service_accounts/oauth/token":
					_, _ = w.Write([]byte(`{"access_token":"jwt-env","token_type":"Bearer","expires_in":3600}`))
				case "/v1/accounts/current":
					_, _ = w.Write([]byte(tt.account))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got struct {
				Verified   bool            `json:"verified"`
				Workspaces json.RawMessage `json:"workspaces"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
			}
			if !got.Verified {
				t.Error("expected verified=true")
			}
			var gotList, wantList any
			if got.Workspaces != nil {
				if err := json.Unmarshal(got.Workspaces, &gotList); err != nil {
					t.Fatal(err)
				}
			}
			if err := json.Unmarshal([]byte(tt.want), &wantList); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotList, wantList) {
				t.Errorf("expected workspaces %s, got %s", tt.want, got.Workspaces)
			}
		})
	}
}

func TestAuthStatus_ReportsVerificationReview(t *testing.T) {
	tests := []struct {
		name    string
		account string
		want    any
		hint    any
	}{
		{"under review", `{"id":2,"data_center":"us","verification_state":"pending","verification_review_state":"pending"}`, "pending", nil},
		{"needs more info", `{"id":2,"data_center":"us","verification_state":"pending","verification_review_state":"needs_more_info"}`, "needs_more_info", needsMoreInfoHint},
		{"approved", `{"id":2,"data_center":"us","verification_state":"approved"}`, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CIO_HOME", t.TempDir())
			t.Setenv("CIO_TOKEN", "sa_live_envtoken")
			t.Setenv("CIO_ACCESS_TOKEN", "")

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/service_accounts/oauth/token":
					_, _ = w.Write([]byte(`{"access_token":"jwt-env","token_type":"Bearer","expires_in":3600}`))
				case "/v1/accounts/current":
					_, _ = w.Write([]byte(`{"account":` + tt.account + `}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			stdout, _, err := executeCommand("auth", "status", "--api-url", server.URL)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var result map[string]any
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
			}
			if result["verification_review_state"] != tt.want {
				t.Errorf("expected verification_review_state %v, got %v", tt.want, result["verification_review_state"])
			}
			if result["hint"] != tt.hint {
				t.Errorf("expected hint %v, got %v", tt.hint, result["hint"])
			}
			if result["verified"] != true {
				t.Errorf("expected verified=true, got %v", result["verified"])
			}
		})
	}
}
