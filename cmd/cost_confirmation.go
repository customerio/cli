package cmd

import (
	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
)

// printCostConfirmation prints a held Flex send as COST_CONFIRMATION_REQUIRED
// and reports whether the error was one.
func printCostConfirmation(apiErr *client.APIError) bool {
	held, ok := client.ParseCostConfirmation(apiErr)
	if !ok {
		return false
	}
	details := map[string]any{
		"status_code": apiErr.StatusCode,
		"cost_cents":  held.CostCents,
		"cost":        held.Cost,
		"quote":       held.Quote,
		"accept_with": "--accept-quote " + held.Quote,
	}
	for _, k := range []string{"type", "id", "audience", "audience_known", "balance_cents", "add_funds_url"} {
		if v, ok := held.Meta[k]; ok {
			details[k] = v
		}
	}
	// The server writes the explanation, including when to ask the user; the CLI
	// adds only how to approve the send from here.
	msg := held.Message
	if msg == "" {
		msg = "Nothing was sent. This send costs " + held.Cost + " from the Flex wallet. Ask the user to approve the cost first."
	}
	msg += " To send it, run the same command again with --accept-quote " + held.Quote + "."
	output.PrintError(output.CodeCostConfirmationRequired, msg, details)
	return true
}
