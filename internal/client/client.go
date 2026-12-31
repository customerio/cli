package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/customerio/cli/internal/harness"
	"github.com/customerio/cli/internal/runreport"
	"github.com/customerio/cli/internal/useragent"
)

// command is the X-CIO-Command value. It is written once, before any request
// is sent, and only read after that, so it needs no lock.
var command string

// SetCommand records the path of the command being run, without the root name
// (for example "billing status"), for the X-CIO-Command header. Called once at
// the start of the root PersistentPreRunE, before any request is sent.
func SetCommand(path string) {
	command = strings.TrimSpace(path)
}

var agentCallHeaders = map[string]string{
	"CIO_SESSION_ID":   "X-CIO-Session-ID",
	"CIO_EXCHANGE_ID":  "X-CIO-Exchange-ID",
	"CIO_TOOL_CALL_ID": "X-CIO-Tool-Call-ID",
}

// setStandardHeaders stamps headers that every outgoing CLI request should
// carry:
//
//   - User-Agent — identifies this CLI and its release version in API logs.
//   - X-Validate: strict — opts into strict server-side JSON validation so
//     that unknown/typo'd body fields produce a 400 instead of a silent 200.
//     Harmless on GETs and form-encoded bodies (the server only consults it
//     when unmarshaling JSON request bodies).
//   - X-CIO-Agent: 1 — set only when the CIO_AGENT env var is "1". The
//     sandbox that runs the CLI on behalf of an AI agent sets this so
//     downstream metrics can attribute traffic to the agent.
//   - X-CIO-Source — identifies the originating tool for server-side analytics
//     (e.g. the "Design Studio: Email Created" source). "AI Assistant" when run
//     by the agent sandbox (CIO_AGENT=1), otherwise "CLI".
//   - X-CIO-Command — the command that sent the request (e.g. "billing status"),
//     so API logs can tell CLI commands apart when they call the same
//     endpoints. The value is the command name alone, so arguments and flag
//     values stay out of it. Omitted when no command has been recorded with
//     SetCommand.
//   - X-CIO-Capability-Grant — forwarded from $X_CIO_CAPABILITY_GRANT so the env carries a session-scoped grant without a CLI flag.
//   - X-CIO-Session-ID, X-CIO-Exchange-ID, X-CIO-Tool-Call-ID — forwarded from
//     $CIO_SESSION_ID, $CIO_EXCHANGE_ID and $CIO_TOOL_CALL_ID when run by the
//     agent sandbox, so audit logs can name the agent turn that made a change.
//     Outside the sandbox only X-CIO-Session-ID is sent, holding the session ID
//     of the AI coding tool running the CLI, so its requests can be grouped.
func setStandardHeaders(req *http.Request) {
	req.Header.Set("User-Agent", useragent.Get())
	req.Header.Set("X-Validate", "strict")
	if os.Getenv("CIO_AGENT") == "1" {
		req.Header.Set("X-CIO-Agent", "1")
		req.Header.Set("X-CIO-Source", "AI Assistant")
		for env, header := range agentCallHeaders {
			if v := os.Getenv(env); v != "" {
				req.Header.Set(header, v)
			}
		}
	} else {
		req.Header.Set("X-CIO-Source", "CLI")
	}
	harness.SetSessionHeader(req.Header)
	if command != "" {
		req.Header.Set("X-CIO-Command", command)
	}
	if grant := os.Getenv("X_CIO_CAPABILITY_GRANT"); grant != "" {
		req.Header.Set("X-CIO-Capability-Grant", grant)
	}
}

const (
	defaultBaseURL = "https://us.fly.customer.io"
	defaultTimeout = 30 * time.Second
)

// DefaultTimeout is exported so the cmd package can reference the default value.
const DefaultTimeout = defaultTimeout

// Config holds the configuration for the Customer.io API client.
type Config struct {
	// BaseURL is the API base URL. Defaults to https://us.fly.customer.io.
	BaseURL string
	// ServiceAccountToken is the long-lived sa_live_ credential.
	ServiceAccountToken string
	// AccessToken is an already-exchanged short-lived JWT. If set, skips OAuth exchange.
	AccessToken string
	// ReadOnly requests a read-only session (scope=read_only) during OAuth exchange.
	ReadOnly bool
	// Scopes holds additional OAuth scope values to include in the token exchange.
	Scopes []string
	// Timeout is the HTTP client timeout. Defaults to 30s.
	Timeout time.Duration
	// HTTPClient is an optional custom HTTP client. If nil, a default is used.
	HTTPClient *http.Client
	// RetryConfig overrides default retry behavior. If nil, defaults are used.
	RetryConfig *RetryConfig
}

// Client is an HTTP client for Customer.io APIs.
type Client struct {
	baseURL              string
	serviceAccountToken  string
	accessToken          string
	accessTokenExpiresAt time.Time
	rejectedAccessToken  string
	readOnly             bool
	scopes               []string
	httpClient           *http.Client
	retry                RetryConfig
	// exchangeErr holds a token exchange failure that asking again in this
	// run would only repeat: a refused credential, or an endpoint that stayed
	// rate limited through every retry.
	exchangeErr error
	// refreshedAfter401 limits a run to one token refresh triggered by a 401,
	// so a credential the API keeps refusing can't start a refresh storm.
	refreshedAfter401 bool
}

// New creates a new Customer.io API client from the given config.
func New(cfg Config) *Client {
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	retryCfg := DefaultRetryConfig()
	if cfg.RetryConfig != nil {
		retryCfg = *cfg.RetryConfig
	}

	c := &Client{
		baseURL:             baseURL,
		serviceAccountToken: cfg.ServiceAccountToken,
		accessToken:         cfg.AccessToken,
		readOnly:            cfg.ReadOnly,
		scopes:              cfg.Scopes,
		httpClient:          httpClient,
		retry:               retryCfg,
	}
	// When an access token is provided directly (e.g. via CIO_ACCESS_TOKEN),
	// try to extract the expiry from the JWT's exp claim. If that fails
	// (e.g. opaque token), fall back to a far-future expiry so the
	// expiry check never clears it.
	if cfg.AccessToken != "" {
		if exp, err := parseJWTExpiry(cfg.AccessToken); err == nil {
			c.accessTokenExpiresAt = exp
		} else {
			c.accessTokenExpiresAt = time.Now().Add(24 * 365 * time.Hour)
		}
	}
	return c
}

// APIError represents a structured error from the API.
//
// Body holds the raw response body. It is []byte (not json.RawMessage)
// because some upstream errors return non-JSON content (HTML proxy pages,
// plaintext) and we don't want consumers to trip MarshalJSON validation.
type APIError struct {
	StatusCode int           `json:"status_code"`
	Body       []byte        `json:"-"`
	RetryAfter time.Duration `json:"-"`
	// ReadOnly means the failed request could not have changed anything.
	ReadOnly bool `json:"-"`
}

func (e *APIError) Error() string {
	if len(e.Body) > 0 {
		return fmt.Sprintf("API error %d: %s", e.StatusCode, string(e.Body))
	}
	return fmt.Sprintf("API error %d", e.StatusCode)
}

// EnsureAccessToken exchanges the sa_live_ credential for a short-lived JWT
// via POST /v1/service_accounts/oauth/token (OAuth 2.0 client credentials grant).
// Returns the access token, or error. Caches the result and refreshes
// automatically before expiry.
func (c *Client) EnsureAccessToken(ctx context.Context) (string, error) {
	// If we already have an in-memory access token that hasn't expired, use it.
	// Refresh 60 seconds before actual expiry to avoid edge-case 401s.
	if c.accessToken != "" && time.Now().Before(c.accessTokenExpiresAt.Add(-60*time.Second)) {
		return c.accessToken, nil
	}

	// Token missing or expired — clear in-memory cache.
	c.accessToken = ""
	c.accessTokenExpiresAt = time.Time{}

	if c.serviceAccountToken == "" {
		return "", runreport.WithReason(fmt.Errorf("no service account token configured"), "auth")
	}
	if c.exchangeErr != nil {
		return "", c.exchangeErr
	}

	envToken := c.serviceAccountToken == os.Getenv("CIO_TOKEN")
	cachePath, unlock := c.lockEnvTokenCache(ctx)
	defer unlock()
	if cachePath != "" {
		var cached envTokenCache
		data, err := os.ReadFile(cachePath)
		if err == nil && json.Unmarshal(data, &cached) == nil &&
			cached.AccessToken != "" && cached.AccessToken != c.rejectedAccessToken &&
			time.Now().Before(cached.ExpiresAt.Add(-60*time.Second)) {
			c.accessToken = cached.AccessToken
			c.accessTokenExpiresAt = cached.ExpiresAt
			return c.accessToken, nil
		}
	}
	if cached := CachedAccessTokenForServiceAccount(c.serviceAccountToken, c.readOnly, c.scopes); !envToken && cached != "" && cached != c.rejectedAccessToken {
		c.accessToken = cached
		// File cache already applies 60s buffer, so set a conservative in-memory expiry.
		c.accessTokenExpiresAt = time.Now().Add(55 * time.Minute)
		return cached, nil
	}

	// An earlier run found this credential refused, or was told to wait:
	// fail here rather than ask the token endpoint again.
	backoffPath := authBackoffPath(c.serviceAccountToken, c.baseURL)
	if err := checkAuthBackoff(backoffPath, time.Now()); err != nil {
		c.exchangeErr = runreport.WithReason(fmt.Errorf("%w: %w", errTokenExchange, err), exchangeFailureReason(err))
		return "", c.exchangeErr
	}

	// Exchange sa_live_ credential for a JWT.
	token, expiresIn, err := c.exchangeToken(ctx)
	if err != nil {
		wrapped := runreport.WithReason(fmt.Errorf("%w: %w", errTokenExchange, err), exchangeFailureReason(err))
		if isTerminalExchangeError(err) && ctx.Err() == nil {
			c.exchangeErr = wrapped
			recordAuthBackoff(backoffPath, err, time.Now())
		}
		// Ask once per run for an account under review; nothing is recorded, so an unlock applies on the next run.
		if IsAccountAccessLocked(err) {
			c.exchangeErr = wrapped
		}
		return "", wrapped
	}
	clearAuthBackoff(backoffPath)

	c.accessToken = token
	c.rejectedAccessToken = ""
	// Prefer the JWT's own exp claim; fall back to expires_in from the
	// token response; last resort is 55 minutes.
	if exp, err := parseJWTExpiry(token); err == nil {
		c.accessTokenExpiresAt = exp
	} else if expiresIn > 0 {
		c.accessTokenExpiresAt = time.Now().Add(time.Duration(expiresIn) * time.Second)
	} else {
		c.accessTokenExpiresAt = time.Now().Add(55 * time.Minute)
	}

	// Cache for future invocations.
	if envToken {
		if cachePath != "" {
			c.writeEnvTokenCache(cachePath)
		}
	} else {
		_ = CacheAccessTokenForServiceAccount(c.serviceAccountToken, token, expiresIn, c.readOnly, c.scopes)
	}

	return token, nil
}

// Remember the rejected JWT so EnsureAccessToken cannot reload it from disk.
func (c *Client) clearAccessToken() {
	c.rejectedAccessToken = c.accessToken
	c.accessToken = ""
	c.accessTokenExpiresAt = time.Time{}
}

// exchangeToken performs the OAuth 2.0 client credentials grant.
func (c *Client) exchangeToken(ctx context.Context) (accessToken string, expiresIn int, err error) {
	return exchangeTokenWithRetry(ctx, c.httpClient, c.baseURL, c.serviceAccountToken, c.readOnly, c.scopes, c.retry)
}

// isTerminalExchangeError reports whether asking the token endpoint again in
// this run would only repeat the failure.
func isTerminalExchangeError(err error) bool {
	var rejected *CredentialRejectedError
	var busy *TokenEndpointBusyError
	return errors.As(err, &rejected) || errors.As(err, &busy)
}

// exchangeTokenAt performs the OAuth exchange against a specific base URL.
// If readOnly is true, the scope=read_only parameter is included to request
// a read-only session that only permits GET requests. Additional scopes are
// appended space-separated per RFC 6749.
func exchangeTokenAt(ctx context.Context, httpClient *http.Client, baseURL, saToken string, readOnly bool, scopes []string) (accessToken string, expiresIn int, err error) {
	tokenURL := baseURL + "/v1/service_accounts/oauth/token"

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_secret", saToken)

	// Build scope value: read_only (if requested) + any additional scopes.
	var scopeParts []string
	if readOnly {
		scopeParts = append(scopeParts, ScopeReadOnly)
	}
	scopeParts = append(scopeParts, scopes...)
	if len(scopeParts) > 0 {
		form.Set("scope", strings.Join(scopeParts, ScopeSeparator))
	}

	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	setStandardHeaders(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", 0, runreport.WithReason(fmt.Errorf("read token response: %w", err), "network")
	}

	if resp.StatusCode != http.StatusOK {
		apiErr := &APIError{
			StatusCode: resp.StatusCode,
			Body:       body,
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			apiErr.RetryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return "", 0, apiErr
	}

	var tokenResp OAuthTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", 0, fmt.Errorf("parse token response: %w", err)
	}

	if tokenResp.AccessToken == "" {
		return "", 0, fmt.Errorf("token response missing access_token")
	}

	// Verify the server actually granted the read-only scope when requested.
	if readOnly {
		grantedScopes := strings.Fields(tokenResp.Scope)
		hasReadOnly := false
		for _, s := range grantedScopes {
			if s == ScopeReadOnly {
				hasReadOnly = true
				break
			}
		}
		if !hasReadOnly {
			return "", 0, fmt.Errorf("requested read-only scope but server granted %q", tokenResp.Scope)
		}
	}

	return tokenResp.AccessToken, tokenResp.ExpiresIn, nil
}

// DiscoverRegionResult holds the result of data center discovery.
type DiscoverRegionResult struct {
	Region      string
	BaseURL     string
	AccessToken string
	ExpiresIn   int
	AccountID   string
}

// AccountInfo describes the account represented by the active access token.
type AccountInfo struct {
	Region    string
	AccountID string
	// VerificationReviewState is where Customer.io's review of a new account
	// stands. Empty once approved, or when no review is on record.
	VerificationReviewState string
	// Workspaces are the ones this login can see.
	Workspaces []Workspace
}

// Workspace names one workspace. The JSON matches the workspaces list of the
// MCP server's cio_auth_status, so skills can describe both the same way.
type Workspace struct {
	WorkspaceID int    `json:"workspace_id"`
	Workspace   string `json:"workspace"`
	Account     string `json:"account"`
	Region      string `json:"region"`
}

// CurrentAccountInfo returns account metadata for the active token.
func (c *Client) CurrentAccountInfo(ctx context.Context) (*AccountInfo, error) {
	accessToken, err := c.EnsureAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	return fetchAccountInfo(ctx, c.httpClient, c.baseURL, accessToken)
}

// DiscoverRegion exchanges the sa_live_ token against the default US endpoint,
// then calls GET /v1/accounts/current to read the account's data_center field.
//
// If tokenBaseURL is non-empty, the token exchange hits that URL instead
// (for testing). The account lookup always uses the same base URL.
func DiscoverRegion(ctx context.Context, saToken string, tokenBaseURL string) (*DiscoverRegionResult, error) {
	httpClient := &http.Client{Timeout: 15 * time.Second}

	// Token exchange starts at the default US endpoint, unless overridden for tests.
	exchangeURL := BaseURLForRegion("us")
	if tokenBaseURL != "" {
		exchangeURL = strings.TrimRight(tokenBaseURL, "/")
	}

	accessToken, expiresIn, err := exchangeTokenWithRetry(ctx, httpClient, exchangeURL, saToken, false, nil, DefaultRetryConfig())
	if err != nil {
		return nil, runreport.WithReason(fmt.Errorf("token exchange failed: %w", err), exchangeFailureReason(err))
	}

	// Now discover the account's data center and ID via GET /v1/accounts/current.
	var region, accountID string
	info, err := fetchAccountInfo(ctx, httpClient, exchangeURL, accessToken)
	if IsAccountAccessLocked(err) {
		return nil, err
	}
	if err != nil {
		// If we can't determine the region, default to US (token exchange succeeded there).
		// AccountID will be empty — commands requiring it will prompt the user.
		region = "us"
	} else {
		region, accountID = info.Region, info.AccountID
	}

	baseURL := BaseURLForRegion(region)
	if tokenBaseURL != "" {
		// In test mode, keep using the test server URL.
		baseURL = exchangeURL
	}
	// Signing in again with this credential lifts any wait an earlier run
	// recorded for it.
	clearAuthBackoff(authBackoffPath(saToken, baseURL))

	return &DiscoverRegionResult{
		Region:      region,
		BaseURL:     baseURL,
		AccessToken: accessToken,
		ExpiresIn:   expiresIn,
		AccountID:   accountID,
	}, nil
}

// fetchAccountInfo reads the account and its workspaces from GET /v1/accounts/current.
func fetchAccountInfo(ctx context.Context, httpClient *http.Client, baseURL, accessToken string) (*AccountInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", baseURL+"/v1/accounts/current", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	setStandardHeaders(req)

	resp, err := runreport.Do(httpClient, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("GET /v1/accounts/current returned %d", resp.StatusCode)
		// Only a 403 can carry the access lock; its body is small, so read a bounded part.
		if resp.StatusCode == http.StatusForbidden {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxLockBodyBytes))
			if lock := (&APIError{StatusCode: resp.StatusCode, Body: body}); IsAccountAccessLocked(lock) {
				statusErr = fmt.Errorf("%w: %w", statusErr, lock)
			}
		}
		return nil, runreport.WithHTTPStatus(statusErr, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, runreport.ReadFailure(err, resp.StatusCode)
	}

	var parsed struct {
		Account struct {
			ID                      json.Number `json:"id"`
			Name                    string      `json:"name"`
			DataCenter              string      `json:"data_center"`
			VerificationReviewState string      `json:"verification_review_state"`
		} `json:"account"`
		Environments []struct {
			ID   json.Number `json:"id"`
			Name string      `json:"name"`
		} `json:"environments"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}

	accountID := parsed.Account.ID.String()
	if accountID == "" || accountID == "0" {
		return nil, fmt.Errorf("GET /v1/accounts/current response missing required field 'id'")
	}

	region := strings.ToLower(parsed.Account.DataCenter)
	if region == "" {
		region = "us"
	}

	info := &AccountInfo{Region: region, AccountID: accountID, VerificationReviewState: parsed.Account.VerificationReviewState}
	for _, env := range parsed.Environments {
		id, err := strconv.Atoi(env.ID.String())
		if err != nil {
			continue
		}
		info.Workspaces = append(info.Workspaces, Workspace{
			WorkspaceID: id,
			Workspace:   env.Name,
			Account:     parsed.Account.Name,
			Region:      strings.ToUpper(region),
		})
	}
	return info, nil
}

// Do executes an HTTP request against the configured Customer.io API base URL.
//
// If the client has a service account token (sa_live_), it automatically
// exchanges it for a JWT before making the request.
//
// Parameters:
//   - method: HTTP method (GET, POST, PUT, DELETE, etc.)
//   - path: API path (e.g. "/v1/accounts/current"). Will be appended to base URL.
//   - params: query parameters to append to the URL (may be nil)
//   - body: request body as JSON (may be nil for GET/DELETE)
//
// Returns the raw JSON response body on success (2xx status).
// Returns an *APIError for 4xx/5xx responses.
func (c *Client) Do(ctx context.Context, method, path string, params map[string]string, body json.RawMessage) (json.RawMessage, error) {
	var b *Body
	if body != nil {
		b = &Body{ContentType: "application/json", Bytes: body}
	}
	resp, err := c.DoWithBody(ctx, method, path, params, b)
	if err != nil {
		return nil, err
	}
	return resp.JSON, nil
}

// Response is a successful answer from the API.
type Response struct {
	JSON json.RawMessage
	// ReadOnly means the request changed nothing.
	ReadOnly bool
}

// DoWithBody carries payloads that are not JSON, such as a multipart file upload.
func (c *Client) DoWithBody(ctx context.Context, method, path string, params map[string]string, body *Body) (*Response, error) {
	// Block non-GET requests in read-only mode as a client-side safety net.
	if c.readOnly && method != http.MethodGet {
		return nil, fmt.Errorf("read-only mode: %s requests are not permitted (use without --read-only to allow writes)", method)
	}

	// Ensure we have a valid access token.
	accessToken, err := c.EnsureAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	u, err := url.Parse(c.baseURL + path)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	if len(params) > 0 {
		q := u.Query()
		for k, v := range params {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}

	var lastErr error
	for attempt := 0; attempt <= c.retry.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := BackoffDelay(attempt-1, c.retry)
			if apiErr, ok := lastErr.(*APIError); ok && apiErr.RetryAfter > 0 {
				if apiErr.RetryAfter > delay {
					delay = apiErr.RetryAfter
				}
			}
			if err := c.retry.SleepFn(ctx, delay); err != nil {
				return nil, err
			}
		}

		result, err := c.doOnce(ctx, method, u.String(), accessToken, body)
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			// Preserve send tracking so cancelled writes still report an unknown outcome.
			return nil, err
		}

		apiErr, ok := err.(*APIError)
		if !ok {
			if isRetryableTimeout(method, err) {
				lastErr = err
				continue
			}
			return nil, err
		}

		// If we get a 401, the token may have expired between our check
		// and the request (race condition or clock skew). Clear it and
		// retry once with a fresh token — once per run, not once per
		// request, so an API that keeps refusing us can't drive a storm of
		// token exchanges.
		if apiErr.StatusCode == http.StatusUnauthorized && c.serviceAccountToken != "" && !c.refreshedAfter401 {
			c.refreshedAfter401 = true
			c.clearAccessToken()
			freshToken, tokenErr := c.EnsureAccessToken(ctx)
			if tokenErr != nil {
				var rejected *CredentialRejectedError
				if errors.As(tokenErr, &rejected) || IsAccountAccessLocked(tokenErr) {
					// The credential itself is dead; say so rather than
					// reporting the API's 401.
					return nil, tokenErr
				}
				return nil, err // return original 401 error
			}
			accessToken = freshToken
			// Retry once with the fresh token; if it also fails, return error.
			result, err = c.doOnce(ctx, method, u.String(), accessToken, body)
			if err == nil {
				return result, nil
			}
			return nil, err
		}

		if !IsRetryable(apiErr) {
			return nil, err
		}
		lastErr = err
	}

	return nil, lastErr
}

// Bytes rather than a stream: a body can be sent more than once, since the retry
// loop and the 401 token refresh both re-issue the request.
type Body struct {
	ContentType string
	Bytes       []byte
}

// sendTracked sends req and marks an error that came after the request left
// the machine, since only then can the server have acted on it.
func sendTracked(httpClient *http.Client, req *http.Request) (*http.Response, error) {
	var sent atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteHeaders: func() { sent.Store(true) },
	}))
	resp, err := runreport.Do(httpClient, req)
	if err != nil {
		if sent.Load() {
			return nil, fmt.Errorf("http request: %w: %w", errResponseLost, err)
		}
		return nil, fmt.Errorf("http request: %w: %w", errRequestNotSent, err)
	}
	return resp, nil
}

// exchangeFailureReason separates an exchange that never reached the token
// endpoint, an outage, from one the endpoint refused, a credential problem.
func exchangeFailureReason(err error) string {
	if reason := runreport.FailureReason(err); reason != "" {
		return reason
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "network"
	}
	var rejected *CredentialRejectedError
	if errors.As(err, &rejected) {
		return "auth"
	}
	var busy *TokenEndpointBusyError
	if errors.As(err, &busy) {
		return "http_error"
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= http.StatusInternalServerError) {
		return "http_error"
	}
	return "auth"
}

func responseReadError(err error, status int) error {
	return runreport.ReadFailure(fmt.Errorf("read response: %w: %w", errResponseLost, err), status)
}

// doOnce executes a single HTTP request (no retry).
func (c *Client) doOnce(ctx context.Context, method, rawURL, accessToken string, body *Body) (*Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body.Bytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	if body != nil {
		req.Header.Set("Content-Type", body.ContentType)
	}
	req.Header.Set("Accept", "application/json")

	// Inject Bearer token (the short-lived JWT).
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	setStandardHeaders(req)
	// Only App API and Track API calls can send, so only they carry the cost headers (see cost.go).
	setCostHeaders(req)

	resp, err := sendTracked(c.httpClient, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, responseReadError(err, resp.StatusCode)
	}

	readOnly := answeredReadOnly(method, resp.Header)
	if resp.StatusCode >= http.StatusBadRequest {
		apiErr := &APIError{
			StatusCode: resp.StatusCode,
			ReadOnly:   readOnly,
		}
		if len(respBody) > 0 {
			apiErr.Body = respBody
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			apiErr.RetryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return nil, apiErr
	}

	recordSendCost(resp.Header)

	if len(respBody) == 0 {
		return &Response{JSON: json.RawMessage("null"), ReadOnly: readOnly}, nil
	}

	if !json.Valid(respBody) {
		return nil, &NonJSONResponseError{
			StatusCode:  resp.StatusCode,
			ContentType: resp.Header.Get("Content-Type"),
		}
	}

	return &Response{JSON: respBody, ReadOnly: readOnly}, nil
}

// NonJSONResponseError is returned when the server responds with a success
// status but a body that isn't valid JSON. This typically means the request
// hit an upstream proxy or SPA catch-all rather than the API itself (e.g. an
// unknown path on fly.customer.io returns a 200 HTML page).
type NonJSONResponseError struct {
	StatusCode  int
	ContentType string
}

func (e *NonJSONResponseError) Error() string {
	return fmt.Sprintf(
		"endpoint did not return JSON (status %d, Content-Type %q); the path may not exist on this API host",
		e.StatusCode, e.ContentType,
	)
}

// ServiceAccountToken returns the configured sa_live_ token (for status display).
func (c *Client) ServiceAccountToken() string {
	return c.serviceAccountToken
}

// SetServiceAccountToken replaces the in-memory service account credential and
// clears any cached access token, so the next request re-authenticates with the
// new token. Used by the sandbox→live self-heal after promoting the token.
func (c *Client) SetServiceAccountToken(token string) {
	c.serviceAccountToken = token
	c.exchangeErr = nil
	c.clearAccessToken()
}

// AccessToken returns the current JWT access token.
func (c *Client) AccessToken() string {
	return c.accessToken
}

// BaseURL returns the configured base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// ReadOnly returns whether the client was configured for read-only access.
func (c *Client) ReadOnly() bool {
	return c.readOnly
}

// PostAnonymous performs an unauthenticated POST against baseURL+path with the
// given JSON body. Used for endpoints that accept no credentials (e.g. the
// agentic signup flow). Returns the raw response body on 2xx, or *APIError
// for 4xx/5xx.
func PostAnonymous(ctx context.Context, baseURL, path string, body json.RawMessage, timeout time.Duration) (json.RawMessage, error) {
	return doAnonymous(ctx, http.MethodPost, baseURL, path, body, timeout)
}

// GetAnonymous is PostAnonymous for a GET with no body.
func GetAnonymous(ctx context.Context, baseURL, path string, timeout time.Duration) (json.RawMessage, error) {
	return doAnonymous(ctx, http.MethodGet, baseURL, path, nil, timeout)
}

func doAnonymous(ctx context.Context, method, baseURL, path string, body json.RawMessage, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := &http.Client{Timeout: timeout}

	u := strings.TrimRight(baseURL, "/") + path
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reqBody)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	setStandardHeaders(req)

	resp, err := sendTracked(httpClient, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, responseReadError(err, resp.StatusCode)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		if len(respBody) > 0 {
			apiErr.Body = respBody
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			apiErr.RetryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return nil, apiErr
	}

	if len(respBody) == 0 {
		return json.RawMessage("null"), nil
	}
	if !json.Valid(respBody) {
		return nil, &NonJSONResponseError{
			StatusCode:  resp.StatusCode,
			ContentType: resp.Header.Get("Content-Type"),
		}
	}
	return json.RawMessage(respBody), nil
}

// LoginCLILinkResponse holds the short-lived JWT minted by /v1/login_cli/link.
type LoginCLILinkResponse struct {
	HandoffToken string `json:"handoff_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// MintLoginCLILink asks the backend for a short-lived JWT that the user can
// click to bootstrap a browser session for fly.customer.io. The CLI's
// existing sa_live_ token is the credential — we send it as a Bearer token,
// not in the URL.
func MintLoginCLILink(ctx context.Context, baseURL, saToken string, timeout time.Duration) (*LoginCLILinkResponse, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := &http.Client{Timeout: timeout}

	body := []byte("{}")

	u := strings.TrimRight(baseURL, "/") + "/v1/login_cli/link"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+saToken)
	setStandardHeaders(req)

	resp, err := runreport.Do(httpClient, req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, runreport.ReadFailure(fmt.Errorf("read response: %w", err), resp.StatusCode)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		if len(respBody) > 0 {
			apiErr.Body = respBody
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			apiErr.RetryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return nil, apiErr
	}

	var out LoginCLILinkResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if out.HandoffToken == "" {
		return nil, fmt.Errorf("response missing handoff_token")
	}
	return &out, nil
}

// decodeJWTClaims decodes a JWT's payload into claims without verifying the
// signature. The client reads claims only as hints — an expiry to schedule a
// refresh, an identifier to partition a cache — never to decide what a token
// may do; the server verifies every request it receives.
func decodeJWTClaims(token string, claims any) error {
	parts := strings.SplitN(token, ".", 4)
	if len(parts) != 3 {
		return fmt.Errorf("not a JWT")
	}

	// The payload is base64url-encoded (no padding).
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("decode JWT payload: %w", err)
	}

	if err := json.Unmarshal(payload, claims); err != nil {
		return fmt.Errorf("parse JWT claims: %w", err)
	}
	return nil
}

// parseJWTExpiry extracts the exp claim from a JWT without verifying the
// signature. Returns the expiry time or an error if the token is not a
// valid 3-part JWT or lacks an exp claim.
func parseJWTExpiry(token string) (time.Time, error) {
	var claims struct {
		Exp json.Number `json:"exp"`
	}
	if err := decodeJWTClaims(token, &claims); err != nil {
		return time.Time{}, err
	}

	expFloat, err := claims.Exp.Float64()
	if err != nil || expFloat == 0 {
		return time.Time{}, fmt.Errorf("missing or invalid exp claim")
	}

	return time.Unix(int64(expFloat), 0), nil
}

// JWTID returns a JWT's jti claim without verifying the signature, and false
// when the token is not a JWT or carries no jti.
//
// For the session tokens this CLI is handed, jti names the session rather
// than the individual signing: the issuer signs a fresh token for the same
// session on each request, which changes iat and with it every byte of the
// token, while jti stays the same. That makes jti the handle for anything
// that must hold steady across those re-signs — a cache partition, say —
// where the token bytes do not.
func JWTID(token string) (string, bool) {
	var claims struct {
		ID string `json:"jti"`
	}
	if err := decodeJWTClaims(token, &claims); err != nil || claims.ID == "" {
		return "", false
	}
	return claims.ID, true
}
