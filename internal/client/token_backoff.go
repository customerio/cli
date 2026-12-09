package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// The token endpoint is the one call every command makes first, so a caller
// that re-runs the CLI in a loop multiplies whatever it does there. These
// limits keep a dead credential or a rate-limited client from turning into a
// stream of requests:
//
//   - a refused credential is never retried, and later runs with the same
//     credential fail locally for rejectedCooldown instead of asking again;
//   - 429 and 5xx answers are retried a few times with backoff, honouring
//     Retry-After, within tokenMaxWait; later runs then wait out the server's
//     Retry-After (at least busyCooldown) before asking again.
const (
	tokenMaxRetries  = 4
	tokenMaxWait     = 60 * time.Second
	rejectedCooldown = 15 * time.Minute
	busyCooldown     = time.Minute
	maxBusyCooldown  = time.Hour
)

// CredentialRejectedError means the token endpoint refused the service-account
// credential itself: it has expired or been revoked, and asking again will not
// change the answer. The fix is to sign in again.
type CredentialRejectedError struct {
	StatusCode int
	// OAuthError is the RFC 6749 error code from the response, if any.
	OAuthError string
	// Until is set when this run did not call the endpoint because an earlier
	// run was refused; the CLI will not ask again with this credential before then.
	Until time.Time
	err   *APIError
}

func (e *CredentialRejectedError) Error() string {
	if !e.Until.IsZero() {
		return fmt.Sprintf("the service account token was rejected by an earlier request (login expired or revoked); not retrying it until %s — run 'cio auth login' to sign in again",
			e.Until.UTC().Format(time.RFC3339))
	}
	code := fmt.Sprintf("HTTP %d", e.StatusCode)
	if e.OAuthError != "" {
		code += " " + e.OAuthError
	}
	return fmt.Sprintf("the service account token was rejected (%s): the login has expired or was revoked — run 'cio auth login' to sign in again", code)
}

func (e *CredentialRejectedError) Unwrap() error {
	if e.err == nil {
		return nil
	}
	return e.err
}

// TokenEndpointBusyError means the token endpoint kept answering 429 or 5xx
// after bounded retries, or an earlier run was told to wait and that wait has
// not passed yet.
type TokenEndpointBusyError struct {
	StatusCode int
	Attempts   int
	// RetryAfter is how long to wait before asking again, when known.
	RetryAfter time.Duration
	// Cached is true when this run did not call the endpoint at all.
	Cached bool
	err    *APIError
}

func (e *TokenEndpointBusyError) Error() string {
	wait := ""
	if e.RetryAfter > 0 {
		wait = fmt.Sprintf("; retry after %s", e.RetryAfter.Round(time.Second))
	}
	if e.Cached {
		return fmt.Sprintf("the token endpoint asked this client to slow down (HTTP %d); not calling it again yet%s", e.StatusCode, wait)
	}
	if e.StatusCode == http.StatusTooManyRequests {
		return fmt.Sprintf("the token endpoint is rate limiting this client (HTTP 429) after %d attempts%s", e.Attempts, wait)
	}
	return fmt.Sprintf("the token endpoint is unavailable (HTTP %d) after %d attempts%s", e.StatusCode, e.Attempts, wait)
}

func (e *TokenEndpointBusyError) Unwrap() error {
	if e.err == nil {
		return nil
	}
	return e.err
}

// credentialRejected reports whether a token endpoint answer refuses the
// credential itself, as opposed to the request or the server's capacity.
func credentialRejected(apiErr *APIError) (bool, string) {
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(apiErr.Body, &body)
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		return true, body.Error
	case http.StatusBadRequest:
		switch body.Error {
		case "invalid_client", "invalid_grant", "unauthorized_client":
			return true, body.Error
		}
	}
	return false, ""
}

func tokenRetryable(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// tokenBackoff is exponential backoff with equal jitter, so a 429 without
// Retry-After still waits at least half the step rather than possibly nothing.
func tokenBackoff(attempt int, cfg RetryConfig) time.Duration {
	step := cfg.BaseDelay << attempt
	if step <= 0 || step > cfg.MaxDelay {
		step = cfg.MaxDelay
	}
	if step <= 0 {
		return 0
	}
	half := step / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// exchangeTokenWithRetry wraps exchangeTokenAt with the token endpoint's
// retry policy: a refused credential fails at once, 429/5xx are retried with
// backoff (never more than tokenMaxRetries times or tokenMaxWait in total),
// and anything else is returned as is.
func exchangeTokenWithRetry(ctx context.Context, httpClient *http.Client, baseURL, saToken string, readOnly bool, scopes []string, cfg RetryConfig) (string, int, error) {
	maxRetries := min(max(cfg.MaxRetries, 0), tokenMaxRetries)
	sleep := cfg.SleepFn
	if sleep == nil {
		sleep = ContextSleep
	}
	var waited time.Duration
	for attempt := 0; ; attempt++ {
		token, expiresIn, err := exchangeTokenAt(ctx, httpClient, baseURL, saToken, readOnly, scopes)
		if err == nil {
			return token, expiresIn, nil
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			return "", 0, err
		}
		if rejected, code := credentialRejected(apiErr); rejected {
			return "", 0, &CredentialRejectedError{StatusCode: apiErr.StatusCode, OAuthError: code, err: apiErr}
		}
		if !tokenRetryable(apiErr.StatusCode) {
			return "", 0, err
		}
		busy := &TokenEndpointBusyError{StatusCode: apiErr.StatusCode, Attempts: attempt + 1, RetryAfter: apiErr.RetryAfter, err: apiErr}
		if attempt >= maxRetries {
			return "", 0, busy
		}
		delay := max(tokenBackoff(attempt, cfg), apiErr.RetryAfter)
		if waited+delay > tokenMaxWait {
			// Sleeping only to fail the budget check next time helps no one.
			return "", 0, busy
		}
		if err := sleep(ctx, delay); err != nil {
			return "", 0, err
		}
		waited += delay
	}
}

// authBackoffState is what one run leaves for the next about a credential the
// token endpoint refused or asked to wait.
type authBackoffState struct {
	RejectedAt     time.Time `json:"rejected_at,omitzero"`
	RejectedStatus int       `json:"rejected_status,omitempty"`
	NotBefore      time.Time `json:"not_before,omitzero"`
	BusyStatus     int       `json:"busy_status,omitempty"`
}

// authBackoffPath names the state file for one credential at one API host.
// The name is a hash, so the file never holds the credential.
func authBackoffPath(saToken, baseURL string) string {
	home, err := configDirPath()
	if err != nil {
		return ""
	}
	key, _ := json.Marshal([]string{saToken, baseURL})
	return filepath.Join(home, "cache", "auth", fmt.Sprintf("%x.json", sha256.Sum256(key)))
}

// checkAuthBackoff returns the error an earlier run recorded for this
// credential, if it still applies, so this run fails without a request.
func checkAuthBackoff(path string, now time.Time) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st authBackoffState
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	if until := st.RejectedAt.Add(rejectedCooldown); !st.RejectedAt.IsZero() && now.Before(until) && !st.RejectedAt.After(now) {
		return &CredentialRejectedError{StatusCode: st.RejectedStatus, Until: until}
	}
	if !st.NotBefore.IsZero() && now.Before(st.NotBefore) && st.NotBefore.Sub(now) <= maxBusyCooldown {
		return &TokenEndpointBusyError{StatusCode: st.BusyStatus, RetryAfter: st.NotBefore.Sub(now), Cached: true}
	}
	return nil
}

// recordAuthBackoff remembers a refused credential or a wait the server asked
// for. It is best effort: a home that can't be written just loses the memory.
func recordAuthBackoff(path string, err error, now time.Time) {
	if path == "" {
		return
	}
	var st authBackoffState
	var rejected *CredentialRejectedError
	var busy *TokenEndpointBusyError
	switch {
	case errors.As(err, &rejected):
		st.RejectedAt = now
		st.RejectedStatus = rejected.StatusCode
	case errors.As(err, &busy):
		wait := min(max(busy.RetryAfter, busyCooldown), maxBusyCooldown)
		st.NotBefore = now.Add(wait)
		st.BusyStatus = busy.StatusCode
	default:
		return
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, configDirMode) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "auth-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	if json.NewEncoder(tmp).Encode(st) != nil {
		_ = tmp.Close()
		return
	}
	if tmp.Close() != nil {
		return
	}
	_ = os.Rename(tmp.Name(), path)
}

func clearAuthBackoff(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}
