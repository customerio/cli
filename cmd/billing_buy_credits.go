package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/runreport"
	"github.com/customerio/cli/internal/validate"
	"github.com/spf13/cobra"
)

var billingBuyCreditsCmd = &cobra.Command{
	Use:     "buy-credits",
	Aliases: []string{"add-funds"},
	Short:   "Print a link to a page that buys credits",
	Long: `Print a link to a Customer.io page where a person buys credits for this
account with a card they enter there. The CLI never charges anything: the
person picks an amount and pays on that page.

The link does not sign the browser in. It only buys credits, and only for this
account, which the page names before the person pays. It never uses a card
already on the account.

The link can start a payment for 15 minutes. If it expires, run the command
again for a fresh one.

Flex accounts only, once the account is approved. The login needs permission
to view and manage billing.

Output:
  {"status":"ok","message":"...","url":"https://fly.customer.io/cli/buy-credits#...","expires_in":900}

Examples:
  cio billing buy-credits
  cio billing buy-credits --jq .url -r`,
	Args: cobra.NoArgs,
	RunE: runBillingBuyCredits,
}

func init() {
	billingCmd.AddCommand(billingBuyCreditsCmd)
}

// flexBillingVendor is the billing_vendor the account read reports for Flex.
const flexBillingVendor = "modern_stripe"

// buyCreditsPagePath is the public page a buy credits link opens. The handoff
// token follows it in the URL fragment.
const buyCreditsPagePath = "/cli/buy-credits"

// handoffTokenPattern is the base64url alphabet handoff codes are minted in.
var handoffTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// buyCreditsLinkResponse is the response from the add_funds_link endpoint: a
// handoff token the buy credits page sends back with each request it makes.
type buyCreditsLinkResponse struct {
	HandoffToken string `json:"handoff_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func runBillingBuyCredits(cmd *cobra.Command, args []string) error {
	c := clientFromCmd(cmd)
	if c == nil {
		return errNoClient(cmd)
	}

	// Refused before any request, with the reason, where the client would
	// refuse the POST only after the account read.
	if c.ReadOnly() {
		err := fmt.Errorf("read-only mode: buy-credits creates a buy credits link (use without --read-only to allow it)")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	raw, err := c.Do(cmd.Context(), "GET", "/v1/accounts/current", nil, nil)
	if err != nil {
		return handleAPIError(err)
	}
	var current struct {
		Account billingAccount `json:"account"`
	}
	if err := json.Unmarshal(raw, &current); err != nil {
		output.PrintError(output.CodeGeneralError, "failed to parse account response", nil)
		return err
	}

	if current.Account.BillingVendor != flexBillingVendor {
		err := fmt.Errorf("buy credits is only available on the Flex plan")
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"hint": "This account isn't on Flex, so it has no balance to buy credits for. Its plan is under Settings → Billing in Customer.io.",
		})
		return err
	}

	accountID := current.Account.ID.String()
	if err := validate.ValidateResourceID(accountID); err != nil {
		output.PrintError(output.CodeGeneralError, "the account read returned an invalid account id", nil)
		return err
	}
	linkPath := "/v1/accounts/" + url.PathEscape(accountID) + "/billing/add_funds_link"

	if GetDryRun(cmd) {
		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"dry_run": true,
			"method":  "POST",
			"url":     c.BaseURL() + linkPath,
		})
	}

	raw, err = c.Do(cmd.Context(), "POST", linkPath, nil, nil)
	if err != nil {
		return handleBuyCreditsError(err)
	}
	var link buyCreditsLinkResponse
	if err := json.Unmarshal(raw, &link); err != nil {
		output.PrintError(output.CodeGeneralError, "failed to parse buy credits link response", nil)
		return err
	}
	// The token goes into a URL the person opens, so it must be the plain
	// code the server mints and nothing that could reshape the URL.
	if !handoffTokenPattern.MatchString(link.HandoffToken) {
		err := errors.New("the buy credits link response has no usable handoff_token")
		output.PrintError(output.CodeGeneralError, err.Error(), nil)
		return err
	}

	// The token rides in the fragment, which the browser never sends to a
	// server, so it stays out of access logs and referrers.
	linkURL := resolveUIBase(c.BaseURL()) + buyCreditsPagePath + "#" + link.HandoffToken
	minutes := link.ExpiresIn / 60

	fmt.Fprintf(cmd.ErrOrStderr(), "Open this URL in your browser to buy credits for your Customer.io account:\n\n    %s\n\n", linkURL)
	fmt.Fprintf(cmd.ErrOrStderr(), "The page names the account and takes a card payment. It doesn't sign the browser in. The link can start a payment for %d minutes; if it expires, run 'cio billing buy-credits' again.\n", minutes)

	data, _ := json.Marshal(map[string]any{
		"status":     "ok",
		"message":    "Open the URL in your browser to buy credits.",
		"url":        linkURL,
		"expires_in": link.ExpiresIn,
	})
	return output.FprintProcess(cmd.OutOrStdout(), json.RawMessage(data), GetJQFlag(cmd), GetRawFlag(cmd))
}

// handleBuyCreditsError passes on the server's reason for refusing a link, which
// says what plan, approval and permission buying credits needs, where
// handleAPIError would reduce a 400 to its status line.
func handleBuyCreditsError(err error) error {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && !client.IsAccountAccessLocked(err) && (apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusForbidden) {
		if _, detail := apiErrorDetail(apiErr.Body); detail != "" {
			code := output.CodeValidationError
			if apiErr.StatusCode == http.StatusForbidden {
				code = output.CodeAuthzError
			}
			output.PrintError(code, detail, map[string]any{
				"status_code": apiErr.StatusCode,
			})
			return runreport.WithReason(errors.New(detail), "http_error")
		}
	}
	// An API that predates the link has no such route.
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		err := errors.New("this Customer.io API doesn't offer buy credits links yet")
		output.PrintError(output.CodeAPIError, err.Error(), map[string]any{
			"status_code": http.StatusNotFound,
			"hint":        "Buy credits in Customer.io under Settings → Billing.",
		})
		return runreport.WithReason(err, "http_error")
	}
	return handleAPIError(err)
}

func apiErrorDetail(body []byte) (code, detail string) {
	var parsed struct {
		Errors []struct {
			Code   json.RawMessage `json:"code"`
			Detail string          `json:"detail"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &parsed) != nil || len(parsed.Errors) == 0 {
		return "", ""
	}
	_ = json.Unmarshal(parsed.Errors[0].Code, &code)
	return strings.TrimSpace(code), strings.TrimSpace(parsed.Errors[0].Detail)
}
