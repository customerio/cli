package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/runreport"
	"github.com/spf13/cobra"
)

var billingBuyCreditsCmd = &cobra.Command{
	Use:     "buy-credits",
	Aliases: []string{"add-funds"},
	Short:   "Print a sign-in link that opens Buy credits",
	Long: `Print a one-time link that signs the browser in to Customer.io and opens
Buy credits on the billing page. The CLI never charges anything: the person
picks an amount and pays on that page.

The link is valid for 60 seconds and works once. If it expires, run the
command again for a fresh one.

Flex accounts only. The person who created the token needs permission to
manage billing.

An account that requires SSO can't use sign-in links, so the command prints
the billing page URL instead, with sign_in_required set. The person opens it
and signs in with SSO there.

Output:
  {"status":"ok","url":"https://fly.customer.io/cli?token=...","expires_in":60}
  {"status":"ok","url":"https://fly.customer.io/settings/billing/...","sign_in_required":true}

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

// buyCreditsPagePath is the billing page with Buy credits open, where an add_funds
// sign-in link lands. from=cli reports the purchase as one started from the CLI.
const buyCreditsPagePath = "/settings/billing/your-plan?purchaseModal=account-funds&from=cli"

func runBillingBuyCredits(cmd *cobra.Command, args []string) error {
	c := clientFromCmd(cmd)
	if c == nil {
		return errNoClient(cmd)
	}

	// The link is minted outside the client's request path, which is where
	// --read-only is otherwise enforced, and the session it opens can spend.
	if c.ReadOnly() {
		err := fmt.Errorf("read-only mode: buy-credits creates a sign-in link (use without --read-only to allow it)")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	// Only a service account token can mint a link, and a pre-exchanged access
	// token may belong to a different account than the one it would mint for.
	if client.ResolveAccessToken() != "" {
		err := fmt.Errorf("buy-credits can't run with CIO_ACCESS_TOKEN set: the sign-in link needs a service account token")
		output.PrintError(output.CodeAuthError, err.Error(), map[string]any{
			"hint": "Unset CIO_ACCESS_TOKEN and sign in with 'cio auth login', or set CIO_TOKEN to a service account token.",
		})
		return err
	}
	saToken := c.ServiceAccountToken()
	if saToken == "" {
		err := fmt.Errorf("not authenticated. Run 'cio auth login' or set CIO_TOKEN")
		output.PrintError(output.CodeAuthError, err.Error(), nil)
		return err
	}

	raw, err := c.Do(cmd.Context(), "GET", "/v1/accounts/current", nil, nil)
	if err != nil {
		return handleAPIError(err)
	}
	var resp struct {
		Account struct {
			BillingVendor string `json:"billing_vendor"`
			SSOSetting    string `json:"sso_setting"`
		} `json:"account"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		output.PrintError(output.CodeGeneralError, "failed to parse account response", nil)
		return err
	}

	if resp.Account.BillingVendor != flexBillingVendor {
		err := fmt.Errorf("buy credits is only available on the Flex plan")
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"hint": "This account isn't on Flex, so it has no balance to buy credits for. Its plan is under Settings → Billing in Customer.io.",
		})
		return err
	}

	// The sign-in link refuses an account that requires SSO, so send the
	// person to the page itself to sign in there.
	if resp.Account.SSOSetting == "required" {
		pageURL := resolveUIBase(c.BaseURL()) + buyCreditsPagePath
		if GetDryRun(cmd) {
			return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
				"dry_run":          true,
				"url":              pageURL,
				"sign_in_required": true,
			})
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "This account signs in with SSO, so the CLI can't sign you in. Open this URL in your browser and sign in with SSO to buy credits:\n\n    %s\n\n", pageURL)
		return printBuyCreditsResult(cmd, map[string]any{
			"status":           "ok",
			"message":          "Open the URL in your browser and sign in with SSO to buy credits.",
			"url":              pageURL,
			"sign_in_required": true,
		})
	}

	body := map[string]string{"destination": client.LoginCLILinkDestinationAddFunds}
	if GetDryRun(cmd) {
		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"dry_run": true,
			"method":  "POST",
			"url":     c.BaseURL() + "/v1/login_cli/link",
			"headers": map[string]string{
				"Authorization": "Bearer [REDACTED]",
				"Content-Type":  "application/json",
			},
			"body": body,
		})
	}

	timeout, _ := cmd.Flags().GetDuration("timeout")
	link, err := client.MintLoginCLILink(cmd.Context(), c.BaseURL(), saToken, client.LoginCLILinkDestinationAddFunds, timeout)
	if err != nil {
		return handleBuyCreditsError(err)
	}

	linkURL := resolveCLILoginURL(c.BaseURL()) + "?token=" + url.QueryEscape(link.HandoffToken)

	fmt.Fprintf(cmd.ErrOrStderr(), "Open this URL in your browser to buy credits for your Customer.io account:\n\n    %s\n\n", linkURL)
	fmt.Fprintf(cmd.ErrOrStderr(), "This link is valid for %d seconds and works once. If it expires, run 'cio billing buy-credits' again.\n", link.ExpiresIn)

	return printBuyCreditsResult(cmd, map[string]any{
		"status":     "ok",
		"message":    "Open the URL in your browser to buy credits.",
		"url":        linkURL,
		"expires_in": link.ExpiresIn,
	})
}

func printBuyCreditsResult(cmd *cobra.Command, result map[string]any) error {
	data, _ := json.Marshal(result)
	return output.FprintProcess(cmd.OutOrStdout(), json.RawMessage(data), GetJQFlag(cmd), GetRawFlag(cmd))
}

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
