package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const tokenPath = "/v1/service_accounts/oauth/token"

// tokenServer answers the token endpoint with the scripted responses in
// order (repeating the last one) and any other path with 200, or with
// apiStatus when it is set.
type tokenServer struct {
	*httptest.Server
	tokenCalls atomic.Int32
	apiCalls   atomic.Int32
}

type tokenReply struct {
	status     int
	body       string
	retryAfter string
}

func newTokenServer(t *testing.T, replies []tokenReply, apiStatus int) *tokenServer {
	t.Helper()
	ts := &tokenServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			n := int(ts.tokenCalls.Add(1)) - 1
			reply := replies[min(n, len(replies)-1)]
			if reply.retryAfter != "" {
				w.Header().Set("Retry-After", reply.retryAfter)
			}
			w.WriteHeader(reply.status)
			fmt.Fprint(w, reply.body)
			return
		}
		ts.apiCalls.Add(1)
		if apiStatus != 0 {
			w.WriteHeader(apiStatus)
			fmt.Fprint(w, `{"errors":[{"detail":"unauthorized"}]}`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(ts.Close)
	return ts
}

var okToken = tokenReply{status: http.StatusOK, body: `{"access_token":"jwt-ok","token_type":"Bearer","expires_in":3600}`}

// recordingSleep stands in for the real sleep and records each delay.
type recordingSleep struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (s *recordingSleep) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delays = append(s.delays, d)
	return ctx.Err()
}

func isolatedHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_HOME", "")
	t.Setenv("CIO_CONFIG", "")
	t.Setenv("CIO_TOKEN", "")
}

func newBackoffClient(baseURL string, sleep *recordingSleep) *Client {
	return New(Config{
		BaseURL:             baseURL,
		ServiceAccountToken: "sa_live_dead",
		RetryConfig: &RetryConfig{
			MaxRetries: 3,
			BaseDelay:  500 * time.Millisecond,
			MaxDelay:   30 * time.Second,
			SleepFn:    sleep.sleep,
		},
	})
}

// A refused credential is asked about once, never retried, and the error
// tells the user to sign in again.
func TestTokenExchange_401SingleAttempt(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusUnauthorized, body: `{"error":"invalid_client"}`}}, 0)
	sleep := &recordingSleep{}
	c := newBackoffClient(ts.URL, sleep)

	_, err := c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
	var rejected *CredentialRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("err = %v, want CredentialRejectedError", err)
	}
	if rejected.StatusCode != http.StatusUnauthorized || rejected.OAuthError != "invalid_client" {
		t.Errorf("rejected = %+v", rejected)
	}
	if !strings.Contains(err.Error(), "cio auth login") {
		t.Errorf("error should name the login command: %v", err)
	}
	if MayHaveApplied(err) {
		t.Error("a refused token exchange cannot have applied anything")
	}

	// Further work in the same run does not ask again.
	for range 5 {
		_, _ = c.EnsureAccessToken(context.Background())
		_, _ = c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
	}
	if got := ts.tokenCalls.Load(); got != 1 {
		t.Errorf("token endpoint calls = %d, want 1", got)
	}
	if got := ts.apiCalls.Load(); got != 0 {
		t.Errorf("API calls = %d, want 0", got)
	}
	if len(sleep.delays) != 0 {
		t.Errorf("slept %v, want no backoff for a refused credential", sleep.delays)
	}
}

// 400 invalid_grant is as final as a 401.
func TestTokenExchange_400InvalidGrantNotRetried(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`}}, 0)
	c := newBackoffClient(ts.URL, &recordingSleep{})

	_, err := c.EnsureAccessToken(context.Background())
	var rejected *CredentialRejectedError
	if !errors.As(err, &rejected) || rejected.OAuthError != "invalid_grant" {
		t.Fatalf("err = %v, want CredentialRejectedError invalid_grant", err)
	}
	if got := ts.tokenCalls.Load(); got != 1 {
		t.Errorf("token endpoint calls = %d, want 1", got)
	}
}

// A run that re-invokes the CLI with the same dead credential fails locally
// instead of asking the token endpoint again, until the cooldown passes or
// the user signs in again.
func TestTokenExchange_RejectionRememberedAcrossRuns(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusUnauthorized, body: `{"error":"invalid_client"}`}}, 0)

	for range 10 {
		c := newBackoffClient(ts.URL, &recordingSleep{})
		_, err := c.EnsureAccessToken(context.Background())
		var rejected *CredentialRejectedError
		if !errors.As(err, &rejected) {
			t.Fatalf("err = %v, want CredentialRejectedError", err)
		}
	}
	if got := ts.tokenCalls.Load(); got != 1 {
		t.Errorf("token endpoint calls across 10 runs = %d, want 1", got)
	}

	// A different credential is not affected.
	other := New(Config{BaseURL: ts.URL, ServiceAccountToken: "sa_live_other", RetryConfig: &RetryConfig{SleepFn: noRetryDelay}})
	_, _ = other.EnsureAccessToken(context.Background())
	if got := ts.tokenCalls.Load(); got != 2 {
		t.Errorf("a different credential should still be tried; calls = %d", got)
	}
}

func TestAuthBackoff_RejectionExpires(t *testing.T) {
	isolatedHome(t)
	path := authBackoffPath("sa_live_x", "https://example.test")
	now := time.Now()
	recordAuthBackoff(path, &CredentialRejectedError{StatusCode: 401}, now)

	if err := checkAuthBackoff(path, now.Add(time.Minute)); err == nil {
		t.Fatal("rejection should apply inside the cooldown")
	}
	if err := checkAuthBackoff(path, now.Add(rejectedCooldown+time.Second)); err != nil {
		t.Fatalf("rejection should lapse after the cooldown: %v", err)
	}
}

// 429 with Retry-After: each wait honours the header, the total is capped,
// and the client gives up with a clear error.
func TestTokenExchange_429RetryAfterHonouredThenGivesUp(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusTooManyRequests, body: `{"error":"rate_limited"}`, retryAfter: "7"}}, 0)
	sleep := &recordingSleep{}
	c := newBackoffClient(ts.URL, sleep)

	_, err := c.EnsureAccessToken(context.Background())
	var busy *TokenEndpointBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want TokenEndpointBusyError", err)
	}
	if busy.StatusCode != http.StatusTooManyRequests || busy.RetryAfter != 7*time.Second {
		t.Errorf("busy = %+v", busy)
	}
	if got := ts.tokenCalls.Load(); got != 4 {
		t.Errorf("token endpoint calls = %d, want 4 (1 + MaxRetries)", got)
	}
	if len(sleep.delays) != 3 {
		t.Fatalf("delays = %v, want 3", sleep.delays)
	}
	for _, d := range sleep.delays {
		if d < 7*time.Second {
			t.Errorf("delay %v is shorter than Retry-After", d)
		}
	}

	// The same run does not try again, and the next run waits out Retry-After.
	_, _ = c.EnsureAccessToken(context.Background())
	next := newBackoffClient(ts.URL, &recordingSleep{})
	_, err = next.EnsureAccessToken(context.Background())
	if !errors.As(err, &busy) || !busy.Cached {
		t.Fatalf("next run err = %v, want a cached TokenEndpointBusyError", err)
	}
	if got := ts.tokenCalls.Load(); got != 4 {
		t.Errorf("token endpoint calls after later runs = %d, want still 4", got)
	}
}

// A Retry-After longer than the total wait budget gives up at once rather
// than sleeping only to fail.
func TestTokenExchange_429LongRetryAfterGivesUpWithoutSleeping(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusTooManyRequests, retryAfter: "600"}}, 0)
	sleep := &recordingSleep{}
	c := newBackoffClient(ts.URL, sleep)

	_, err := c.EnsureAccessToken(context.Background())
	var busy *TokenEndpointBusyError
	if !errors.As(err, &busy) || busy.RetryAfter != 10*time.Minute {
		t.Fatalf("err = %v, want TokenEndpointBusyError with 10m RetryAfter", err)
	}
	if got := ts.tokenCalls.Load(); got != 1 {
		t.Errorf("token endpoint calls = %d, want 1", got)
	}
	if len(sleep.delays) != 0 {
		t.Errorf("slept %v, want none", sleep.delays)
	}
}

func TestTokenExchange_429ThenSucceeds(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{
		{status: http.StatusTooManyRequests, retryAfter: "2"},
		okToken,
	}, 0)
	sleep := &recordingSleep{}
	c := newBackoffClient(ts.URL, sleep)

	result, err := c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if string(result) != `{"ok":true}` {
		t.Errorf("result = %s", result)
	}
	if got := ts.tokenCalls.Load(); got != 2 {
		t.Errorf("token endpoint calls = %d, want 2", got)
	}
	if len(sleep.delays) != 1 || sleep.delays[0] < 2*time.Second {
		t.Errorf("delays = %v, want one of at least 2s", sleep.delays)
	}
}

// 5xx without Retry-After backs off exponentially and stops at the cap.
func TestTokenExchange_5xxBacksOffAndStops(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusBadGateway}}, 0)
	sleep := &recordingSleep{}
	c := newBackoffClient(ts.URL, sleep)

	_, err := c.EnsureAccessToken(context.Background())
	var busy *TokenEndpointBusyError
	if !errors.As(err, &busy) || busy.Attempts != 4 {
		t.Fatalf("err = %v, want TokenEndpointBusyError after 4 attempts", err)
	}
	for i, d := range sleep.delays {
		step := 500 * time.Millisecond << i
		if d < step/2 || d > step {
			t.Errorf("delay %d = %v, want within [%v, %v]", i, d, step/2, step)
		}
	}
}

// CIO_MAX_RETRIES cannot lift the token endpoint above its own cap.
func TestTokenExchange_RetriesCapped(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{{status: http.StatusServiceUnavailable}}, 0)
	c := New(Config{
		BaseURL: ts.URL, ServiceAccountToken: "sa_live_x",
		RetryConfig: &RetryConfig{MaxRetries: 100, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, SleepFn: noRetryDelay},
	})
	_, _ = c.EnsureAccessToken(context.Background())
	if got := ts.tokenCalls.Load(); got != tokenMaxRetries+1 {
		t.Errorf("token endpoint calls = %d, want %d", got, tokenMaxRetries+1)
	}
}

// An API that answers 401 to every request triggers at most one token
// refresh per run, however many requests the command makes.
func TestDo_API401RefreshesAtMostOnce(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{okToken}, http.StatusUnauthorized)
	c := newBackoffClient(ts.URL, &recordingSleep{})

	for range 5 {
		_, err := c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("err = %v, want API 401", err)
		}
	}
	// One exchange for the first request, one refresh after its 401.
	if got := ts.tokenCalls.Load(); got != 2 {
		t.Errorf("token endpoint calls = %d, want 2", got)
	}
}

// When the refresh after an API 401 is itself refused, the run stops with
// the login error rather than the API's 401.
func TestDo_API401RefreshRefusedStops(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{
		okToken,
		{status: http.StatusUnauthorized, body: `{"error":"invalid_client"}`},
	}, http.StatusUnauthorized)
	c := newBackoffClient(ts.URL, &recordingSleep{})

	_, err := c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
	var rejected *CredentialRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("err = %v, want CredentialRejectedError", err)
	}
	_, _ = c.Do(context.Background(), http.MethodGet, "/v1/anything", nil, nil)
	if got := ts.tokenCalls.Load(); got != 2 {
		t.Errorf("token endpoint calls = %d, want 2", got)
	}
	if got := ts.apiCalls.Load(); got != 1 {
		t.Errorf("API calls = %d, want 1", got)
	}
}

// Signing in successfully clears what an earlier run recorded.
func TestTokenExchange_SuccessClearsBackoff(t *testing.T) {
	isolatedHome(t)
	ts := newTokenServer(t, []tokenReply{okToken}, 0)
	path := authBackoffPath("sa_live_dead", ts.URL)
	recordAuthBackoff(path, &TokenEndpointBusyError{StatusCode: 429}, time.Now().Add(-2*maxBusyCooldown))

	c := newBackoffClient(ts.URL, &recordingSleep{})
	if _, err := c.EnsureAccessToken(context.Background()); err != nil {
		t.Fatalf("EnsureAccessToken: %v", err)
	}
	if err := checkAuthBackoff(path, time.Now()); err != nil {
		t.Errorf("state should be cleared, got %v", err)
	}
}
