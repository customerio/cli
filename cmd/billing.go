package cmd

import (
	"github.com/spf13/cobra"
)

var billingCmd = &cobra.Command{
	Use:   "billing",
	Short: "Check usage, buy credits and reset agent usage on a Flex account",
	Long: `Billing commands for Flex accounts, which pay for usage from a prepaid balance.

Examples:
  cio billing status
  cio billing buy-credits
  cio billing agent-reset`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

func init() {
	rootCmd.AddCommand(billingCmd)
}
