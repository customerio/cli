package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

const (
	lockedOAuthBody = `{"error":"account_access_locked","error_description":"This account is under review."}`
	lockedAPIBody   = `{"errors":[{"code":"account_access_locked","detail":"This account is under review.","status":"403"}]}`
)

func TestIsAccountAccessLocked(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "token exchange refusal", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(lockedOAuthBody)}, want: true},
		{name: "API refusal", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(lockedAPIBody)}, want: true},
		{name: "wrapped", err: fmt.Errorf("token exchange failed: %w", &APIError{StatusCode: http.StatusForbidden, Body: []byte(lockedOAuthBody)}), want: true},
		{name: "another coded 403", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(`{"errors":[{"code":"update_requires_edit_permission","detail":"no","status":"403"}]}`)}},
		{name: "ip_blocked 403", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(`{"error":"ip_blocked"}`)}},
		{name: "plain 403", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(`{"errors":[{"detail":"Forbidden"}]}`)}},
		{name: "not JSON", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(`<html>account_access_locked</html>`)}},
		{name: "same code on another status", err: &APIError{StatusCode: http.StatusUnauthorized, Body: []byte(lockedOAuthBody)}},
		{name: "code only in a later error", err: &APIError{StatusCode: http.StatusForbidden, Body: []byte(`{"errors":[{"code":"x"},{"code":"account_access_locked"}]}`)}},
		{name: "not an API error", err: errors.New("account_access_locked")},
		{name: "nil", err: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAccountAccessLocked(tc.err); got != tc.want {
				t.Errorf("IsAccountAccessLocked = %v, want %v", got, tc.want)
			}
		})
	}
}

// An account under review is asked about once per run and never retried, but
// nothing is remembered, so the next run sees an unlock straight away.
func TestTokenExchange_AccessLockedAskedOncePerRun(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusForbidden, body: lockedOAuthBody}}, 0)
	sleep := &recordingSleep{}
	c := newBackoffClient(ts.URL, sleep)

	for range 3 {
		_, err := c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
		if !IsAccountAccessLocked(err) {
			t.Fatalf("err = %v, want the access lock", err)
		}
	}
	if got := ts.tokenCalls.Load(); got != 1 {
		t.Errorf("token endpoint calls in one run = %d, want 1", got)
	}
	if len(sleep.delays) != 0 {
		t.Errorf("slept %v, want no retry", sleep.delays)
	}

	next := newBackoffClient(ts.URL, &recordingSleep{})
	_, _ = next.EnsureAccessToken(context.Background())
	if got := ts.tokenCalls.Load(); got != 2 {
		t.Errorf("the next run should ask again; token endpoint calls = %d, want 2", got)
	}
}

// A cached access token passes the exchange, so the account read must keep the
// lock code for the caller to see.
func TestCurrentAccountInfo_KeepsAccessLock(t *testing.T) {
	isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			fmt.Fprint(w, okToken.body)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, lockedAPIBody)
	}))
	t.Cleanup(server.Close)
	c := newBackoffClient(server.URL, &recordingSleep{})

	_, err := c.CurrentAccountInfo(context.Background())
	if !IsAccountAccessLocked(err) {
		t.Fatalf("err = %v, want the access lock", err)
	}
}

// A 401 whose token refresh finds the account under review reports the lock,
// not the 401.
func TestDo_401ThenAccessLockedReportsTheLock(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{okToken, {status: http.StatusForbidden, body: lockedOAuthBody}}, http.StatusUnauthorized)
	c := newBackoffClient(ts.URL, &recordingSleep{})

	_, err := c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
	if !IsAccountAccessLocked(err) {
		t.Fatalf("err = %v, want the access lock", err)
	}
}

// Login must not fall back to a default region when the account read reports
// the lock.
func TestDiscoverRegion_AccessLockedAtAccountRead(t *testing.T) {
	isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			fmt.Fprint(w, okToken.body)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, lockedAPIBody)
	}))
	t.Cleanup(server.Close)

	if _, err := DiscoverRegion(context.Background(), "sa_live_x", server.URL); !IsAccountAccessLocked(err) {
		t.Fatalf("err = %v, want the access lock", err)
	}
}

// Other account read failures keep their short message, without the body.
func TestCurrentAccountInfo_OtherFailureKeepsShortMessage(t *testing.T) {
	isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			fmt.Fprint(w, okToken.body)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "<html>proxy error</html>")
	}))
	t.Cleanup(server.Close)
	c := newBackoffClient(server.URL, &recordingSleep{})

	_, err := c.CurrentAccountInfo(context.Background())
	if err == nil || err.Error() != "GET /v1/accounts/current returned 502" {
		t.Errorf("err = %v, want the status-only message", err)
	}
}
