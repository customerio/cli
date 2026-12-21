package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	flexAccount       = `{"id":1,"billing_vendor":"modern_stripe","sso_setting":"off"}`
	buyCreditsMint    = "/v1/accounts/1/billing/add_funds_link"
	buyCreditsToken   = "Zm9vYmFyYmF6cXV4MTIzNA"
	buyCreditsLinkOK  = `{"handoff_token":"` + buyCreditsToken + `","expires_in":900}`
	buyCreditsPageURL = "https://fly.example.test/cli/buy-credits#" + buyCreditsToken
)

// buyCreditsServer answers the token exchange, the account read and the link
// mint, and records every request so a test can show nothing was minted.
type buyCreditsServer struct {
	*httptest.Server
	requests int
	mints    int
	mintAuth string
	mintBody string
	// paths lists every path requested, in order.
	paths []string
	// commands maps each requested path to the X-CIO-Command header it carried.
	commands map[string]string
}

func newBuyCreditsServer(t *testing.T, account string, mintStatus int, mintResponse string) *buyCreditsServer {
	t.Helper()
	s := &buyCreditsServer{commands: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests++
		s.paths = append(s.paths, r.URL.Path)
		s.commands[r.URL.Path] = r.Header.Get("X-CIO-Command")
		switch r.URL.Path {
		case "/v1/service_accounts/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
		case "/v1/accounts/current":
			if r.Header.Get("Authorization") != "Bearer jwt-test-session" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"account":` + account + `}`))
		case buyCreditsMint:
			s.mints++
			s.mintAuth = r.Header.Get("Authorization")
			body, _ := io.ReadAll(r.Body)
			s.mintBody = string(body)
			if r.Method != http.MethodPost {
				t.Errorf("expected the link to be minted with POST, got %s", r.Method)
			}
			w.WriteHeader(mintStatus)
			_, _ = w.Write([]byte(mintResponse))
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func setupBuyCredits(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "sa_live_flex")
	t.Setenv("CIO_ACCESS_TOKEN", "")
	t.Setenv("CIO_API_URL", "")
	t.Setenv("CIO_UI_URL", "https://fly.example.test")
}

func TestBillingBuyCredits_PrintsBuyCreditsLink(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	stdout, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}

	if server.mints != 1 {
		t.Fatalf("expected 1 mint request, got %d", server.mints)
	}
	// The link is minted like any other API call: with the exchanged session,
	// never the long-lived service account token.
	if server.mintAuth != "Bearer jwt-test-session" {
		t.Errorf("expected the session token as the Bearer, got %q", server.mintAuth)
	}
	if strings.Contains(server.mintBody, "destination") {
		t.Errorf("the mint names no destination, got body %q", server.mintBody)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["url"] != buyCreditsPageURL {
		t.Errorf("expected url %q, got %v", buyCreditsPageURL, result["url"])
	}
	if result["status"] != "ok" || result["expires_in"] != float64(900) {
		t.Errorf("expected status ok and expires_in 900, got %v", result)
	}
	if _, ok := result["sign_in_required"]; ok {
		t.Errorf("the link needs no sign-in, got %v", result)
	}
	if !strings.Contains(stderr, buyCreditsPageURL) {
		t.Errorf("expected stderr to print the URL, got: %s", stderr)
	}
	if !strings.Contains(stderr, "15 minutes") || !strings.Contains(stderr, "doesn't sign the browser in") {
		t.Errorf("expected stderr to say how long the link lasts and that it doesn't sign in, got: %s", stderr)
	}
}

// The token must sit in the fragment, which a browser never sends, and never
// in the query string, which lands in access logs.
func TestBillingBuyCredits_PutsTheTokenInTheFragment(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	stdout, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL, "--jq", ".url", "-r")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if want := buyCreditsPageURL + "\n"; stdout != want {
		t.Errorf("expected stdout %q, got %q", want, stdout)
	}
	if strings.Contains(stdout, "?") {
		t.Errorf("the link must carry no query string, got %q", stdout)
	}
}

func TestBillingBuyCredits_NamesTheCommandOnEveryRequest(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	// Flag values must stay off the header: only the command name is sent.
	if _, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL, "--jq", ".url", "-r"); err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}

	for _, path := range []string{"/v1/service_accounts/oauth/token", "/v1/accounts/current", buyCreditsMint} {
		got, ok := server.commands[path]
		if !ok {
			t.Errorf("expected a request to %s", path)
			continue
		}
		if got != "billing buy-credits" {
			t.Errorf("X-CIO-Command on %s: got %q, want %q", path, got, "billing buy-credits")
		}
	}
}

// The old command minted a sign-in link here. Nothing may call that route now.
func TestBillingBuyCredits_NeverMintsASignInLink(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	if _, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL); err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	for _, path := range server.paths {
		if strings.Contains(path, "login_cli") {
			t.Errorf("unexpected sign-in link request to %s", path)
		}
	}
}

// Skills and scripts written before the rename still run add-funds.
func TestBillingBuyCredits_OldNameStillWorks(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	stdout, stderr, err := executeCommand("billing", "add-funds", "--api-url", server.URL, "--jq", ".url", "-r")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if server.mints != 1 {
		t.Errorf("expected one link minted, got %d", server.mints)
	}
	if want := buyCreditsPageURL + "\n"; stdout != want {
		t.Errorf("expected stdout %q, got %q", want, stdout)
	}
	if got := server.commands[buyCreditsMint]; got != "billing buy-credits" {
		t.Errorf("X-CIO-Command: got %q, want %q", got, "billing buy-credits")
	}
}

func TestBillingBuyCredits_RefusesOtherPlans(t *testing.T) {
	cases := map[string]string{
		"another vendor":         `{"id":1,"billing_vendor":"ordway","sso_setting":"off"}`,
		"no vendor":              `{"id":1,"sso_setting":"off"}`,
		"another vendor and SSO": `{"id":1,"billing_vendor":"ordway","sso_setting":"required"}`,
	}
	for name, account := range cases {
		t.Run(name, func(t *testing.T) {
			setupBuyCredits(t)
			server := newBuyCreditsServer(t, account, http.StatusOK, buyCreditsLinkOK)

			stdout, _, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
			if err == nil {
				t.Fatalf("expected an error, got stdout: %s", stdout)
			}
			if !strings.Contains(err.Error(), "Flex") {
				t.Errorf("expected the error to name the Flex plan, got %q", err)
			}
			if server.mints != 0 {
				t.Errorf("expected no mint request, got %d", server.mints)
			}
			if stdout != "" {
				t.Errorf("expected no stdout, got %q", stdout)
			}
		})
	}
}

// The link signs nobody in, so an account that requires SSO gets the same
// link as any other.
func TestBillingBuyCredits_SSOAccountGetsTheSameLink(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, `{"id":1,"billing_vendor":"modern_stripe","sso_setting":"required"}`, http.StatusOK, buyCreditsLinkOK)

	stdout, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if server.mints != 1 {
		t.Errorf("expected 1 mint request for an SSO account, got %d", server.mints)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["url"] != buyCreditsPageURL {
		t.Errorf("expected url %q, got %v", buyCreditsPageURL, result["url"])
	}
	if _, ok := result["sign_in_required"]; ok {
		t.Errorf("the link needs no sign-in, got %v", result)
	}
}

func TestBillingBuyCredits_DryRunMintsNothing(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	stdout, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL, "--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if server.mints != 0 {
		t.Errorf("expected no mint request on a dry run, got %d", server.mints)
	}
	if strings.Contains(stdout, "sa_live_flex") || strings.Contains(stdout, "jwt-test-session") {
		t.Errorf("dry run must not print a token, got: %s", stdout)
	}

	var result struct {
		DryRun bool   `json:"dry_run"`
		Method string `json:"method"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if !result.DryRun || result.Method != "POST" || result.URL != server.URL+buyCreditsMint {
		t.Errorf("expected a POST to %s, got %+v", buyCreditsMint, result)
	}
}

func TestBillingBuyCredits_ReadOnlyMintsNothing(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	_, _, err := executeCommand("billing", "buy-credits", "--api-url", server.URL, "--read-only")
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected a read-only error, got %v", err)
	}
	if server.requests != 0 {
		t.Errorf("expected no requests under --read-only, got %d", server.requests)
	}
}

func TestBillingBuyCredits_RequiresAToken(t *testing.T) {
	setupBuyCredits(t)
	t.Setenv("CIO_TOKEN", "")
	server := newBuyCreditsServer(t, flexAccount, http.StatusOK, buyCreditsLinkOK)

	_, _, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
	if err == nil {
		t.Fatal("expected an error without a token")
	}
	if server.mints != 0 {
		t.Errorf("expected no mint request without a token, got %d", server.mints)
	}
}

func TestBillingBuyCredits_PassesOnTheServerRefusal(t *testing.T) {
	cases := map[string]struct {
		status int
		detail string
	}{
		"no billing permission": {http.StatusForbidden, "Buying credits needs permission to manage billing on this account. Ask an account admin to buy credits or grant that permission."},
		"not on Flex":           {http.StatusBadRequest, "Buy credits is only available on the Flex plan."},
		"not approved":          {http.StatusBadRequest, "your account must be approved before it can buy credits or add-ons"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setupBuyCredits(t)
			refusal, _ := json.Marshal(map[string]any{"errors": []map[string]any{{"detail": tc.detail, "status": tc.status}}})
			server := newBuyCreditsServer(t, flexAccount, tc.status, string(refusal))

			stdout, _, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
			if err == nil {
				t.Fatalf("expected an error, got stdout: %s", stdout)
			}
			if err.Error() != tc.detail {
				t.Errorf("expected the server's message %q, got %q", tc.detail, err)
			}
			if stdout != "" {
				t.Errorf("expected no stdout, got %q", stdout)
			}
		})
	}
}

// An API deployed before the link exists answers 404 for its route.
func TestBillingBuyCredits_OlderAPI(t *testing.T) {
	setupBuyCredits(t)
	server := newBuyCreditsServer(t, flexAccount, http.StatusNotFound, `{"errors":[{"detail":"not found","status":404}]}`)

	stdout, _, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
	if err == nil {
		t.Fatalf("expected an error, got stdout: %s", stdout)
	}
	if !strings.Contains(err.Error(), "buy credits links") {
		t.Errorf("expected the error to say the API has no buy credits links, got %q", err)
	}
	if stdout != "" {
		t.Errorf("expected no stdout, got %q", stdout)
	}
}

// The token goes into a URL a person opens, so a response that could reshape
// that URL prints nothing.
func TestBillingBuyCredits_RefusesAnUnusableToken(t *testing.T) {
	cases := map[string]string{
		"missing":        `{"expires_in":900}`,
		"empty":          `{"handoff_token":"","expires_in":900}`,
		"another origin": `{"handoff_token":"@evil.example/cli/buy-credits","expires_in":900}`,
		"a query string": `{"handoff_token":"abcdefghijklmnop?next=//evil.example","expires_in":900}`,
		"a path":         `{"handoff_token":"../../settings/billing","expires_in":900}`,
		"not an object":  `[]`,
	}
	for name, response := range cases {
		t.Run(name, func(t *testing.T) {
			setupBuyCredits(t)
			server := newBuyCreditsServer(t, flexAccount, http.StatusOK, response)

			stdout, stderr, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
			if err == nil {
				t.Fatalf("expected an error, got stdout: %s", stdout)
			}
			if stdout != "" {
				t.Errorf("expected no stdout, got %q", stdout)
			}
			if strings.Contains(stderr, "/cli/buy-credits#") {
				t.Errorf("expected no link on stderr, got: %s", stderr)
			}
		})
	}
}

// The account id is read from the API and goes into a request path.
func TestBillingBuyCredits_RefusesAnInvalidAccountID(t *testing.T) {
	cases := map[string]string{
		"a path":  `{"id":"1/../8","billing_vendor":"modern_stripe"}`,
		"missing": `{"billing_vendor":"modern_stripe"}`,
	}
	for name, account := range cases {
		t.Run(name, func(t *testing.T) {
			setupBuyCredits(t)
			server := newBuyCreditsServer(t, account, http.StatusOK, buyCreditsLinkOK)

			stdout, _, err := executeCommand("billing", "buy-credits", "--api-url", server.URL)
			if err == nil {
				t.Fatalf("expected an error, got stdout: %s", stdout)
			}
			if len(server.paths) > 2 {
				t.Errorf("expected only the exchange and the account read, got %v", server.paths)
			}
		})
	}
}

func TestBilling_ListedInHelp(t *testing.T) {
	// Inspect the command instead of running --help, which mutates shared
	// command state on the global rootCmd.
	if !billingCmd.IsAvailableCommand() {
		t.Errorf("expected billing to be listed in 'cio --help'")
	}
}
