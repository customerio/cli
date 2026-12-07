package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const addOnsURL = "https://fly.example.test/settings/billing/add-ons"

const billingEditor = `{"id":7,"account_permissions":["account/billing/view","account/billing/edit"]}`

// usedUpAgentUsage is a wallet usage read with every agent credit used.
const usedUpAgentUsage = `{"meters":{"agent_usage":{"grant_total":100000,"grant_used":100000,"grant_remaining":0}}}`

// newAgentResetServer answers the token exchange and the account read with the
// given account and user, or with status and body when status is set. The
// wallet usage read answers usage, or usedUpAgentUsage when usage is empty.
// The exchange grants read_only so --read-only runs work too.
func newAgentResetServer(t *testing.T, account, user string, status int, body string, usage string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/service_accounts/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600,"scope":"read_only"}`))
		case "/v1/accounts/current":
			if status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
				return
			}
			_, _ = w.Write([]byte(`{"account":` + account + `,"user":` + user + `}`))
		case "/v1/accounts/1/billing/wallet/usage", "/v1/accounts/7/billing/wallet/usage":
			if usage == "" {
				usage = usedUpAgentUsage
			}
			_, _ = w.Write([]byte(usage))
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func assertAgentResetLink(t *testing.T, stdout, stderr string) {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout: %s", err, stdout)
	}
	if result["status"] != "ok" || result["url"] != addOnsURL || result["sign_in_required"] != true {
		t.Errorf("expected status ok, url %q and sign_in_required, got %v", addOnsURL, result)
	}
	if !strings.Contains(stderr, addOnsURL) {
		t.Errorf("expected stderr to print the URL, got: %s", stderr)
	}
}

func TestBillingAgentReset_PrintsTheAddOnsPage(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", "")

	stdout, stderr, err := executeCommand("billing", "agent-reset", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	assertAgentResetLink(t, stdout, stderr)
}

func TestBillingAgentReset_JQReadsTheURL(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", "")

	stdout, stderr, err := executeCommand("billing", "agent-reset", "--api-url", server.URL, "--jq", ".url", "-r")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if want := addOnsURL + "\n"; stdout != want {
		t.Errorf("expected stdout %q, got %q", want, stdout)
	}
}

func TestBillingAgentReset_WithoutBillingEditAsksForAnAdmin(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, `{"id":7,"account_permissions":["account/billing/view"]}`, 0, "", "")

	var stdout string
	var err error
	errOut := captureStderr(t, func() {
		stdout, _, err = executeCommand("billing", "agent-reset", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatalf("expected an error, got stdout: %s", stdout)
	}
	if strings.Contains(stdout, "add-ons") {
		t.Errorf("expected no URL on stdout, got %q", stdout)
	}
	if !strings.Contains(errOut, "Ask an account admin") {
		t.Errorf("expected the error to ask for an admin, got %s", errOut)
	}
}

func TestBillingAgentReset_NoUserStillPrintsTheLink(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, "null", 0, "", "")

	stdout, stderr, err := executeCommand("billing", "agent-reset", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	assertAgentResetLink(t, stdout, stderr)
}

func TestBillingAgentReset_RefusesOtherPlans(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, `{"id":1,"billing_vendor":"ordway"}`, billingEditor, 0, "", "")

	var stdout string
	var err error
	errOut := captureStderr(t, func() {
		stdout, _, err = executeCommand("billing", "agent-reset", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatalf("expected an error, got stdout: %s", stdout)
	}
	if strings.Contains(stdout, "add-ons") {
		t.Errorf("expected no URL on stdout, got %q", stdout)
	}
	if !strings.Contains(errOut, "Flex") {
		t.Errorf("expected the error to name the Flex plan, got %s", errOut)
	}
}

func TestBillingAgentReset_PassesOnTheServerRefusal(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, "", "", http.StatusForbidden, `{"errors":[{"detail":"nope"}]}`, "")

	var stdout, stderr string
	var err error
	errOut := captureStderr(t, func() {
		stdout, stderr, err = executeCommand("billing", "agent-reset", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatalf("expected an error, got stdout: %s", stdout)
	}
	if strings.Contains(stdout+stderr, "add-ons") {
		t.Errorf("expected no URL, got stdout %q stderr %q", stdout, stderr)
	}
	if !strings.Contains(errOut, "nope") {
		t.Errorf("expected the server's message, got %s", errOut)
	}
}

func TestBillingAgentReset_WorksUnderReadOnly(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", "")

	stdout, stderr, err := executeCommand("billing", "agent-reset", "--api-url", server.URL, "--read-only")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	assertAgentResetLink(t, stdout, stderr)
}

func agentUsageRemaining(remaining int) string {
	return fmt.Sprintf(`{"meters":{"agent_usage":{"grant_total":100000,"grant_used":%d,"grant_remaining":%d}}}`, 100000-remaining, remaining)
}

func TestBillingAgentReset_RefusesBelowTheSmallestRefill(t *testing.T) {
	setupBuyCredits(t)
	// 2,000 credits used is 2 points, under the server's 3 point minimum.
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", agentUsageRemaining(98000))

	var stdout, stderr string
	var err error
	errOut := captureStderr(t, func() {
		stdout, stderr, err = executeCommand("billing", "agent-reset", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatal("expected an error below the smallest refill")
	}
	if strings.Contains(stdout+stderr, addOnsURL) {
		t.Errorf("expected no link below the smallest refill, got stdout %q stderr %q", stdout, stderr)
	}
	if !strings.Contains(errOut, "smallest refill is 3%") {
		t.Errorf("expected the server's smallest refill message, got %s", errOut)
	}
}

func TestBillingAgentReset_OffersAtTheSmallestRefill(t *testing.T) {
	setupBuyCredits(t)
	// 2,001 credits used rounds up to 3 points.
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", agentUsageRemaining(97999))

	stdout, stderr, err := executeCommand("billing", "agent-reset", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	assertAgentResetLink(t, stdout, stderr)
}

func TestBillingAgentReset_NoAgentMeterIsNotAvailable(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", `{"meters":{}}`)

	var stdout, stderr string
	var err error
	errOut := captureStderr(t, func() {
		stdout, stderr, err = executeCommand("billing", "agent-reset", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatal("expected an error without an agent usage meter")
	}
	if strings.Contains(stdout+stderr, addOnsURL) {
		t.Errorf("expected no link without an agent usage meter, got stdout %q stderr %q", stdout, stderr)
	}
	if !strings.Contains(errOut, "isn't available for this account") {
		t.Errorf("expected the server's not available message, got %s", errOut)
	}
}

func TestBillingAgentReset_ExpiredGrantReadsAsFullyUsed(t *testing.T) {
	setupBuyCredits(t)
	server := newAgentResetServer(t, flexAccount, billingEditor, 0, "", `{"meters":{"agent_usage":{"grant_total":0,"grant_used":0,"grant_remaining":0}}}`)

	stdout, stderr, err := executeCommand("billing", "agent-reset", "--api-url", server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	assertAgentResetLink(t, stdout, stderr)
}

func TestBillingAgentReset_WalletForbiddenAsksForAccess(t *testing.T) {
	setupBuyCredits(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/service_accounts/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
		case "/v1/accounts/current":
			_, _ = w.Write([]byte(`{"account":` + flexAccount + `,"user":null}`))
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"detail":"missing account/billing/view"}]}`))
		}
	}))
	t.Cleanup(server.Close)

	var err error
	errOut := captureStderr(t, func() {
		_, _, err = executeCommand("billing", "agent-reset", "--api-url", server.URL)
	})
	if err == nil {
		t.Fatal("expected an error when the wallet read is forbidden")
	}
	if !strings.Contains(errOut, "can't read this account's billing") || strings.Contains(errOut, "account/billing/view") {
		t.Errorf("expected the billing access message without the permission name, got %s", errOut)
	}
}
