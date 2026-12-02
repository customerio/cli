package cmd

import (
	_ "embed"
	"fmt"
	"os"
	"strings"

	"github.com/customerio/cli/internal/client"
	"github.com/spf13/cobra"
)

//go:embed prime_context.md
var primeContext string

// defaultCLILoginURL is the token page URL written into prime_context.md.
// prime swaps it for the resolved URL so non-production profiles see their
// own token page.
const defaultCLILoginURL = "https://fly.customer.io/cli"

var primeCmd = &cobra.Command{
	Use:   "prime",
	Short: "Print LLM-ready instructions for using this CLI",
	Long: `Output a compact reference for AI agents on how to use the Customer.io CLI.

For detailed domain knowledge, use 'cio skills read <name>'.

Example:
  cio prime | pbcopy
  cio prime >> system_prompt.txt`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		loginURL := resolveCLILoginURL(resolveLoginBaseURL(cmd))
		out := environmentWarnings() + strings.ReplaceAll(primeContext, defaultCLILoginURL, loginURL)
		_, err := fmt.Fprint(cmd.OutOrStdout(), out)
		return err
	},
}

// environmentWarnings explains, ahead of the reference, what this environment
// stops the CLI from doing, so the agent can tell the user before starting.
// It is empty when the CLI can save credentials. A read-only home needs no
// warning for caches: ciohome.CacheDir moves them to another folder.
func environmentWarnings() string {
	if os.Getenv("CIO_TOKEN") != "" {
		return ""
	}
	err := client.CheckConfigWritable()
	if err == nil {
		return ""
	}
	return "## Warning: this environment limits the CLI\n\n" +
		"- The CLI can't save credentials, so `cio auth login` and `cio auth signup verify` will fail. " +
		"Before you sign the user up or in, set `CIO_HOME` to a writable folder, or `CIO_CONFIG` to a writable file path. Cause: " +
		err.Error() + "\n\n"
}

func init() {
	rootCmd.AddCommand(primeCmd)
}
