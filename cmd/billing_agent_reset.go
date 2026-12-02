package cmd

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"

	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/validate"
	"github.com/spf13/cobra"
)

var billingAgentResetCmd = &cobra.Command{
	Use:   "agent-reset",
	Short: "Print the Add-ons page link to buy an agent usage reset",
	Long: `Print the link to the Add-ons page in Customer.io, where the person buys an
agent usage reset. The reset ends the account's agent credits and grants a
fresh 100,000. The CLI never charges anything. The person signs in and buys
it on that page with the card on file.

Flex accounts only. The login needs permission to manage billing. It refuses
when the account has no agent credits to reset or has used too few for the
smallest refill.

Output:
  {"status":"ok","message":"...","url":"https://fly.customer.io/settings/billing/add-ons","sign_in_required":true}

Examples:
  cio billing agent-reset
  cio billing agent-reset --jq .url -r`,
	Args: cobra.NoArgs,
	RunE: runBillingAgentReset,
}

func init() {
	billingCmd.AddCommand(billingAgentResetCmd)
}

// addOnsPagePath is the billing page where the agent usage reset is bought.
const addOnsPagePath = "/settings/billing/add-ons"

// billingEditPermission is the account permission the dashboard requires to buy.
const billingEditPermission = "account/billing/edit"

// The server bills the reset 1 point per 1,000 agent credits used of the
// 100,000 grant, rounded up, and refuses under 3 points. These mirror
// AgentResetPoints and minRefillPoints in services.
const (
	agentResetGrantCredits    = 100000
	agentCreditsPerResetPoint = 1000
	minAgentResetPoints       = 3
)

func runBillingAgentReset(cmd *cobra.Command, args []string) error {
	c := clientFromCmd(cmd)
	if c == nil {
		return errNoClient(cmd)
	}

	if GetDryRun(cmd) {
		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"dry_run": true,
			"method":  "GET",
			"urls": []string{
				c.BaseURL() + "/v1/accounts/current",
				c.BaseURL() + "/v1/accounts/{account_id}/billing/wallet/usage",
			},
		})
	}

	raw, err := c.Do(cmd.Context(), "GET", "/v1/accounts/current", nil, nil)
	if err != nil {
		return handleAPIError(err)
	}
	var resp struct {
		Account billingAccount `json:"account"`
		// User is null for a system service account.
		User *struct {
			AccountPermissions []string `json:"account_permissions"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		output.PrintError(output.CodeGeneralError, "failed to parse account response", nil)
		return err
	}

	if resp.Account.BillingVendor != flexBillingVendor {
		err := fmt.Errorf("the agent usage reset is only available on the Flex plan")
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"hint": "This account isn't on Flex. Its plan is under Settings → Billing in Customer.io.",
		})
		return err
	}

	// Without a user the page itself checks access after sign-in.
	if resp.User != nil && !slices.Contains(resp.User.AccountPermissions, billingEditPermission) {
		err := fmt.Errorf("buying an agent usage reset needs permission to manage billing on this account")
		output.PrintError(output.CodeAuthzError, err.Error(), map[string]any{
			"hint": "Ask an account admin to buy it in Customer.io under Settings → Billing → Add-ons.",
		})
		return err
	}

	accountID := resp.Account.ID.String()
	if err := validate.ValidateResourceID(accountID); err != nil {
		output.PrintError(output.CodeGeneralError, "the account read returned an invalid account id", nil)
		return err
	}
	raw, err = c.Do(cmd.Context(), "GET", "/v1/accounts/"+url.PathEscape(accountID)+"/billing/wallet/usage", nil, nil)
	if err != nil {
		return handleBillingStatusError(err)
	}
	var usage walletUsage
	if err := json.Unmarshal(raw, &usage); err != nil {
		output.PrintError(output.CodeGeneralError, "failed to parse wallet usage response", nil)
		return err
	}
	meter, ok := usage.Meters[agentUsageMeter]
	if !ok {
		err := fmt.Errorf("the agent usage reset isn't available for this account")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}
	// The server counts from the fixed starter grant, so an expired grant reads as fully used.
	used := max(agentResetGrantCredits-meter.GrantRemaining, 0)
	if points := (used + agentCreditsPerResetPoint - 1) / agentCreditsPerResetPoint; points < minAgentResetPoints {
		err := fmt.Errorf("the smallest refill is %d%%", minAgentResetPoints)
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"hint": fmt.Sprintf("Only %d of %d agent credits are used, so there's nothing to reset yet.", used, agentResetGrantCredits),
		})
		return err
	}

	pageURL := resolveUIBase(c.BaseURL()) + addOnsPagePath
	fmt.Fprintf(cmd.ErrOrStderr(), "Open this URL in your browser, sign in, and buy the agent usage reset under Add-ons. It's paid with the card on file:\n\n    %s\n\n", pageURL)

	data, _ := json.Marshal(map[string]any{
		"status":           "ok",
		"message":          "Open the URL in your browser, sign in, and buy the agent usage reset under Add-ons.",
		"url":              pageURL,
		"sign_in_required": true,
	})
	return output.FprintProcess(cmd.OutOrStdout(), json.RawMessage(data), GetJQFlag(cmd), GetRawFlag(cmd))
}
