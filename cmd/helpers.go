package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/routes"
	"github.com/customerio/cli/internal/runreport"
	"github.com/spf13/cobra"
)

// specCacheKey picks the value that partitions the spec cache for a
// pre-exchanged access token.
//
// The cache is per identity because the served spec is: an authenticated
// fetch returns the plan-filtered spec for that account, and two identities
// must never read each other's. A service-account token is a stable secret and
// serves as its own key. A pre-exchanged JWT does not: its issuer re-signs it
// on every request, so the bytes change while the identity does not, and a key
// made of those bytes hands every call an empty cache — and a fresh download.
// The token's jti names the session and survives the re-signs, so it is the
// key, with the raw token as the fallback for a JWT that carries none.
func specCacheKey(accessToken string) string {
	if id, ok := client.JWTID(accessToken); ok {
		return id
	}
	return accessToken
}

// specLoadOptions builds the spec-download options shared by the commands that
// read the route registry, so `cio api`'s pre-send check and `cio schema`
// always resolve the same spec — and the same cache entry — for one identity.
//
// A service-account caller has its token exchanged here, under ctx: a caller
// working to a deadline passes it so the exchange is bounded like the download
// that follows it, rather than being an unbounded step in front of a bounded one.
func specLoadOptions(ctx context.Context, c *client.Client) routes.LoadRegistryOptions {
	var opts routes.LoadRegistryOptions
	if c == nil {
		return opts
	}

	opts.BaseURL = c.BaseURL()
	switch {
	case c.ServiceAccountToken() != "":
		jwt, err := c.EnsureAccessToken(ctx)
		if err == nil {
			opts.AccessToken = jwt
			opts.CacheKey = c.ServiceAccountToken()
		}
	case c.AccessToken() != "":
		// Pre-exchanged JWT (e.g. CIO_ACCESS_TOKEN, as the in-product agent uses)
		// — send it so the server returns the plan-filtered spec, not the full one.
		opts.AccessToken = c.AccessToken()
		opts.CacheKey = specCacheKey(opts.AccessToken)
	}
	return opts
}

// specCacheOptions locates the spec cache for the current identity without
// acquiring a token for it. Only a download needs credentials — reading what
// the cache already holds needs the cache key alone, and asking for a token
// would mean an exchange over the network, which is far more than a local
// lookup should cost. The key matches the one specLoadOptions uses, so both
// commands read and write the same directory.
func specCacheOptions(c *client.Client) routes.LoadRegistryOptions {
	if c == nil {
		return routes.LoadRegistryOptions{}
	}

	return routes.LoadRegistryOptions{
		BaseURL:  c.BaseURL(),
		CacheKey: specCacheIdentity(c.ServiceAccountToken(), c.AccessToken()),
	}
}

func specCacheIdentity(serviceAccountToken, accessToken string) string {
	if serviceAccountToken != "" {
		return serviceAccountToken
	}
	if accessToken != "" {
		return specCacheKey(accessToken)
	}
	return ""
}

// doPageAll runs auto-pagination and writes NDJSON to stdout.
func doPageAll(cmd *cobra.Command, c *client.Client, path string, params map[string]string, startPage, limit int) error {
	jq := GetJQFlag(cmd)
	raw := GetRawFlag(cmd)

	var w io.Writer = cmd.OutOrStdout()
	if jq != "" || raw {
		w = &filterWriter{w: cmd.OutOrStdout(), jq: jq, raw: raw}
	}

	runreport.Method(http.MethodGet)
	err := c.PageAll(client.PageAllConfig{
		Ctx:       cmd.Context(),
		Method:    http.MethodGet,
		Path:      path,
		Params:    params,
		Limit:     limit,
		StartPage: startPage,
		Writer:    w,
	})
	if err != nil {
		return handleAPIError(err)
	}
	return nil
}

// filterWriter wraps an io.Writer and applies --jq / --raw-output to each line written.
type filterWriter struct {
	w   io.Writer
	jq  string
	raw bool
}

func (fw *filterWriter) Write(p []byte) (int, error) {
	trimmed := bytes.TrimRight(p, "\n")
	if len(trimmed) == 0 {
		return len(p), nil
	}
	if err := output.FprintProcess(fw.w, json.RawMessage(trimmed), fw.jq, fw.raw); err != nil {
		return 0, err
	}
	return len(p), nil
}

// errNoClient prints an auth error and returns a non-nil error.
func errNoClient(cmd *cobra.Command) error {
	err := fmt.Errorf("no API client available — check authentication")
	output.PrintError(output.CodeAuthError, err.Error(), nil)
	return err
}

// printTokenExchangeError prints a token exchange failure that retrying the
// command will not fix — a refused credential or a rate-limited client — and
// reports whether err was one. Both name what to do instead of retrying, since
// callers that re-run the CLI on failure would otherwise hammer the token
// endpoint.
func printTokenExchangeError(err error) bool {
	var rejected *client.CredentialRejectedError
	if errors.As(err, &rejected) {
		details := map[string]any{
			"hint": "Run 'cio auth login' to sign in again, then retry. Retrying with the same token will keep failing.",
		}
		if rejected.StatusCode != 0 {
			details["status_code"] = rejected.StatusCode
		}
		if !rejected.Until.IsZero() {
			details["retry_not_before"] = rejected.Until.UTC().Format(time.RFC3339)
		}
		if os.Getenv("CIO_TOKEN") != "" {
			details["hint"] = "The token in CIO_TOKEN was rejected. Replace it with a current service account token, or unset CIO_TOKEN and run 'cio auth login'."
		}
		output.PrintError(output.CodeAuthError, "Your Customer.io login has expired or was revoked. Run 'cio auth login' to sign in again.", details)
		return true
	}
	var busy *client.TokenEndpointBusyError
	if errors.As(err, &busy) {
		details := map[string]any{
			"status_code": busy.StatusCode,
			"hint":        "Wait before running the command again; do not retry in a loop.",
		}
		if busy.Attempts > 0 {
			details["attempts"] = busy.Attempts
		}
		if busy.RetryAfter > 0 {
			details["retry_after_seconds"] = int(busy.RetryAfter.Round(time.Second) / time.Second)
		}
		output.PrintError(output.CodeAPIError, "Could not sign in: "+busy.Error(), details)
		return true
	}
	return false
}

// accountUnderReviewMessage and accountUnderReviewHint describe an account
// Customer.io has under review: no request works until staff lift the review.
const (
	accountUnderReviewMessage = "This Customer.io account is under review, so the CLI can't use it yet."
	accountUnderReviewHint    = "Retrying or signing in again won't help. Contact Customer.io support; once the review is lifted, run 'cio auth login'."
)

// needsMoreInfoHint is for a new account whose approval waits on the user.
const needsMoreInfoHint = "Customer.io needs more information from the user before it can approve this account. Tell them, then follow \"Verification needs more info\" in 'cio skills read cio/onboarding.md'."

// printAccountUnderReview prints the API's refusal of an account under review
// and reports whether err was one.
func printAccountUnderReview(err error) bool {
	if !client.IsAccountAccessLocked(err) {
		return false
	}
	output.PrintError(output.CodeAccountUnderReview, accountUnderReviewMessage, map[string]any{
		"status_code": http.StatusForbidden,
		"api_code":    "account_access_locked",
		"hint":        accountUnderReviewHint,
	})
	return true
}

// handleAPIError maps API errors to structured CLI errors.
func handleAPIError(err error) error {
	if printAccountUnderReview(err) || printTokenExchangeError(err) {
		return err
	}
	if njErr, ok := err.(*client.NonJSONResponseError); ok {
		output.PrintError(output.CodeAPIError, njErr.Error(), map[string]any{
			"status_code":  njErr.StatusCode,
			"content_type": njErr.ContentType,
		})
		return err
	}
	apiErr, ok := err.(*client.APIError)
	if !ok {
		output.PrintError(output.CodeGeneralError, err.Error(), nil)
		return err
	}
	if apiErr.StatusCode == http.StatusPreconditionRequired && printCostConfirmation(apiErr) {
		return err
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		output.PrintError(output.CodeAuthError, "Not authenticated. Run 'cio auth login' first.", map[string]any{
			"status_code": apiErr.StatusCode,
		})
	case http.StatusForbidden:
		code, detail := apiErrorDetail(apiErr.Body)
		msg := "Insufficient permissions."
		if detail != "" && !strings.EqualFold(detail, "forbidden") {
			msg = detail
		}
		details := map[string]any{"status_code": apiErr.StatusCode}
		if code != "" {
			details["api_code"] = code
		}
		output.PrintError(output.CodeAuthzError, msg, details)
	default:
		output.PrintError(output.CodeAPIError, apiErr.Error(), map[string]any{
			"status_code": apiErr.StatusCode,
		})
	}
	return err
}
