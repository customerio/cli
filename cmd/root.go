package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/runreport"
	"github.com/customerio/cli/internal/tui"
	"github.com/customerio/cli/internal/useragent"
	"github.com/customerio/cli/internal/validate"
	"github.com/spf13/cobra"
)

// contextKey is an unexported type for context keys in this package.
type contextKey struct{ name string }

var clientKey = &contextKey{"client"}

func clientFromContext(ctx context.Context) *client.Client {
	c, _ := ctx.Value(clientKey).(*client.Client)
	return c
}

func contextWithClient(ctx context.Context, c *client.Client) context.Context {
	return context.WithValue(ctx, clientKey, c)
}

var rootCmd = &cobra.Command{
	Use:   "cio",
	Short: "Customer.io CLI",
	Long: `Agent-first CLI for Customer.io APIs.

Authenticates using service account tokens (sa_live_...). The CLI
exchanges them for short-lived JWTs via OAuth 2.0 client credentials.
All output is JSON.

Base URLs:
  US: https://us.fly.customer.io  (default)
  EU: https://eu.fly.customer.io

Use 'cio auth login' to open the browser-based login flow, or set CIO_TOKEN
for direct token-based usage. If you don't have a Customer.io account yet,
'cio auth signup' creates one.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

func init() {
	defaultHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd == rootCmd {
			tui.RenderHelp(cmd.OutOrStdout(), topLevelCommands(rootCmd))
			fmt.Fprintln(cmd.OutOrStdout(), "\nSet CIO_CONFIG to use a separate config file instead of ~/.cio/config.json.")
			return
		}
		defaultHelp(cmd, args)
	})

	flags := rootCmd.PersistentFlags()

	flags.String("json", "", "Raw JSON request body, @filename to read from a file, or - to read from stdin")
	flags.StringArray("params", nil, `Query parameters as a JSON object, e.g. '{"email":"a@b.com"}' (query-string form 'email=a@b.com' also accepted; encode spaces as %20 and a plus as %2B). Repeatable; each key may appear only once`)
	flags.String("jq", "", "jq expression filter (via gojq)")
	flags.BoolP("raw-output", "r", false, "Print string results unquoted, like jq -r (no external jq needed)")
	// Agents add jq's -c out of habit; output is always compact, so accept it instead of failing the command.
	flags.BoolP("compact-output", "c", false, "Accepted for jq compatibility; output is already compact JSON")
	_ = flags.MarkHidden("compact-output")
	flags.StringArray("arg", nil, "Bind a string variable for --json's jq program: --arg name=value, or name=@file to read the value from a file (repeatable). Makes --json a jq -n program — no external jq needed")
	flags.StringArray("argjson", nil, "Bind a JSON variable for --json's jq program: --argjson name=<json>, or name=@file (repeatable)")
	flags.Bool("dry-run", false, "Validate and print request, don't execute")
	flags.Bool("read-only", false, "Request a read-only session (scope=read_only); only GET requests are permitted")
	flags.StringSlice("scope", nil, "Additional OAuth scope(s) to request during token exchange")
	flags.String("api-url", "", "API base URL (default: derived from region)")
	flags.String("token", "", "Service account token (overrides stored credentials and CIO_TOKEN)")
	flags.String("profile", "", "Configuration profile to use (overrides CIO_PROFILE; default: current profile)")
	flags.Duration("timeout", client.DefaultTimeout, "HTTP request timeout")
	flags.Int("page", 0, "Page number")
	flags.Int("limit", 0, "Page size")
	flags.Bool("page-all", false, "Auto-paginate, emit NDJSON")
	flags.String("accept-quote", "", "Approve the Flex send a COST_CONFIRMATION_REQUIRED error quoted, after the user agreed to its cost")

	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		// Record the command for the X-CIO-Command header before anything can
		// send a request. CommandPath is built from command names alone, so
		// arguments and flag values stay out of the header. Dropping the root
		// name leaves bare `cio` with an empty command.
		client.SetCommand(commandPathBelowRoot(cmd))

		maybeHintSkillsInstall(cmd)

		// Select the active profile before any credential access so that auth
		// commands and credential lookups all resolve against the same profile.
		if profile, _ := cmd.Flags().GetString("profile"); profile != "" {
			if err := client.ValidateProfileName(profile); err != nil {
				output.PrintError(output.CodeValidationError, err.Error(), map[string]string{
					"flag": "--profile",
				})
				return err
			}
			client.SetActiveProfile(profile)
		}

		acceptQuote, _ := cmd.Flags().GetString("accept-quote")
		if acceptQuote = strings.TrimSpace(acceptQuote); acceptQuote != "" && !client.ValidQuote(acceptQuote) {
			err := fmt.Errorf("--accept-quote takes the quote from a COST_CONFIRMATION_REQUIRED error, unchanged")
			output.PrintError(output.CodeValidationError, err.Error(), map[string]string{"flag": "--accept-quote"})
			return err
		}
		client.SetAcceptQuote(acceptQuote)
		reportBespokeRoutes(cmd)

		// Bind environment variables as fallback defaults.
		if !cmd.Flags().Changed("timeout") {
			if v := os.Getenv("CIO_TIMEOUT"); v != "" {
				if d, err := time.ParseDuration(v); err == nil {
					_ = cmd.Flags().Set("timeout", d.String())
				}
			}
		}

		// Validate --params if provided.
		if paramsFlags, _ := cmd.Flags().GetStringArray("params"); len(paramsFlags) > 0 {
			if _, err := validate.MergeParams(paramsFlags); err != nil {
				output.PrintError(output.CodeValidationError, err.Error(), map[string]string{
					"flag": "--params",
				})
				return err
			}
		}

		// Resolve and validate --json if provided.
		jsonFlag, _ := cmd.Flags().GetString("json")
		if jsonFlag != "" {
			resolved, err := resolveJSONFlag(jsonFlag, cmd.InOrStdin())
			if err != nil {
				output.PrintError(output.CodeValidationError, err.Error(), map[string]string{
					"flag": "--json",
				})
				return err
			}
			// When --arg/--argjson are present, --json is a jq program (jq -n
			// style): evaluate it with those bindings, via the bundled gojq, to
			// build the body. Lets callers embed quoted/Liquid/multi-line values
			// without external jq or shell escaping. A binding value of @path
			// reads the value from a file (as --json does), handy for a large
			// body like compiled HTML.
			argVals, _ := cmd.Flags().GetStringArray("arg")
			argjsonVals, _ := cmd.Flags().GetStringArray("argjson")
			argVals, err = resolveArgFileRefs("arg", argVals)
			if err != nil {
				runreport.Reason("invalid_json")
				output.PrintError(output.CodeValidationError, err.Error(), map[string]string{"flag": "--arg"})
				return err
			}
			argjsonVals, err = resolveArgFileRefs("argjson", argjsonVals)
			if err != nil {
				runreport.Reason("invalid_json")
				output.PrintError(output.CodeValidationError, err.Error(), map[string]string{"flag": "--argjson"})
				return err
			}

			if len(argVals) > 0 || len(argjsonVals) > 0 {
				built, buildErr := output.BuildJSON(resolved, argVals, argjsonVals)
				if buildErr != nil {
					runreport.Reason("invalid_json")
					output.PrintError(output.CodeValidationError, buildErr.Error(), map[string]string{
						"flag": "--json",
					})
					return buildErr
				}
				resolved = string(built)
			}

			// Store the resolved value back so downstream code sees the file contents.
			_ = cmd.Flags().Set("json", resolved)
			if _, err := validate.ValidateJSONPayload(resolved); err != nil {
				valErr := err
				if strings.HasPrefix(jsonFlag, "@") {
					valErr = fmt.Errorf("%w (from file %s)", err, jsonFlag[1:])
				}
				output.PrintError(output.CodeValidationError, valErr.Error(), map[string]string{
					"flag": "--json",
				})
				return valErr
			}
		}

		// Skip client/token init for auth commands that operate without credentials.
		if isAuthCommand(cmd) {
			return nil
		}

		// Resolve token: explicit flag > env var > config file.
		tokenFlag, _ := cmd.Flags().GetString("token")
		saToken := client.ResolveServiceAccountToken(tokenFlag)

		// Resolve base URL: explicit flag > env var > profile URL > region.
		apiURLFlag, _ := cmd.Flags().GetString("api-url")
		apiURL := client.ResolveBaseURL(apiURLFlag, cmd.Flags().Changed("api-url"))

		timeout, _ := cmd.Flags().GetDuration("timeout")
		readOnly, _ := cmd.Flags().GetBool("read-only")
		scopes, _ := cmd.Flags().GetStringSlice("scope")

		c := client.New(client.Config{
			BaseURL:             apiURL,
			ServiceAccountToken: saToken,
			AccessToken:         client.ResolveAccessToken(),
			ReadOnly:            readOnly,
			Scopes:              scopes,
			Timeout:             timeout,
		})

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		cmd.SetContext(contextWithClient(ctx, c))

		// Automatic sandbox→live self-heal: if we're on a sandbox token and the
		// account has gone live, promote it transparently before the command
		// runs. Best-effort and throttled; never blocks the command. A dry run
		// skips it, since it would rewrite the saved token.
		if !GetDryRun(cmd) {
			maybePromoteSandboxToken(ctx, c, saToken, readOnly)
		}

		return nil
	}
}

// topLevelCommands returns the live set of user-facing top-level commands for
// the branded help screen, sorted by name. Cobra's built-in help and
// completion commands are omitted, as are hidden/unavailable ones.
func topLevelCommands(root *cobra.Command) []tui.Command {
	var out []tui.Command
	for _, c := range root.Commands() {
		if !c.IsAvailableCommand() || c.Name() == "help" || c.Name() == "completion" {
			continue
		}
		out = append(out, tui.Command{Name: c.Name(), Desc: c.Short})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// isAuthCommand returns true for subcommands that don't need the UI API client.
func isAuthCommand(cmd *cobra.Command) bool {
	switch cmd.CommandPath() {
	case "cio auth login",
		"cio auth logout",
		"cio auth signup",
		"cio auth signup start",
		"cio auth signup verify",
		"cio auth signup join",
		"cio profile",
		"cio profile list",
		"cio profile use",
		"cio profile remove":
		return true
	}
	// Track API send commands authenticate directly with the sa_live_ token
	// and don't need the UI API OAuth exchange — unless --watch is set, which
	// polls the REST API for delivery status.
	if isTrackSendCommand(cmd) {
		watch, _ := cmd.Flags().GetBool("watch")
		return !watch
	}
	return false
}

// clientFromCmd extracts the API client from the command's context.
func clientFromCmd(cmd *cobra.Command) *client.Client {
	return clientFromContext(cmd.Context())
}

// GetJQFlag returns the --jq flag value.
func GetJQFlag(cmd *cobra.Command) string {
	jq, _ := cmd.Flags().GetString("jq")
	return jq
}

// GetRawFlag returns the --raw-output flag value.
func GetRawFlag(cmd *cobra.Command) bool {
	raw, _ := cmd.Flags().GetBool("raw-output")
	return raw
}

// GetPaginationFlags returns the --page, --limit, and --page-all flag values.
func GetPaginationFlags(cmd *cobra.Command) (page, limit int, pageAll bool) {
	page, _ = cmd.Flags().GetInt("page")
	limit, _ = cmd.Flags().GetInt("limit")
	pageAll, _ = cmd.Flags().GetBool("page-all")
	return
}

// GetDryRun returns whether --dry-run was specified.
func GetDryRun(cmd *cobra.Command) bool {
	v, _ := cmd.Flags().GetBool("dry-run")
	return v
}

// GetParams parses and returns validated --params.
func GetParams(cmd *cobra.Command) (map[string]string, error) {
	raws, _ := cmd.Flags().GetStringArray("params")
	if len(raws) == 0 {
		return nil, nil
	}
	return validate.MergeParams(raws)
}

// GetJSONBody returns the validated --json payload.
func GetJSONBody(cmd *cobra.Command) ([]byte, error) {
	raw, _ := cmd.Flags().GetString("json")
	if raw == "" {
		return nil, nil
	}
	return validate.ValidateJSONPayload(raw)
}

// SetVersion sets the CLI version string (called from main with ldflags value).
func SetVersion(v string) {
	if v != "" {
		useragent.SetVersion(v)
		rootCmd.Version = v
	}
}

// resolveJSONFlag reads stdin if value is exactly "-", a file if it starts with
// "@", otherwise returns the value as-is.
func resolveJSONFlag(value string, stdin io.Reader) (string, error) {
	if value == "-" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", fmt.Errorf("--json -: %w", err)
		}
		return string(data), nil
	}
	if !strings.HasPrefix(value, "@") {
		return value, nil
	}
	path := value[1:]
	if path == "" {
		return "", fmt.Errorf("--json @filename: missing filename after @")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("--json @%s: %w", path, err)
	}
	return string(data), nil
}

// resolveArgFileRefs expands "name=@path" bindings for --arg / --argjson: the
// value is read from the file (mirroring --json's @file), so a large value like
// a compiled HTML body can come straight from disk. A plain "name=value" — or a
// malformed binding, which BuildJSON reports — is returned unchanged.
func resolveArgFileRefs(flag string, bindings []string) ([]string, error) {
	out := make([]string, 0, len(bindings))
	for _, kv := range bindings {
		name, value, found := strings.Cut(kv, "=")
		if !found || name == "" {
			out = append(out, kv) // let BuildJSON produce the canonical error
			continue
		}
		if path, ok := strings.CutPrefix(value, "@"); ok {
			if path == "" {
				return nil, fmt.Errorf("--%s %s=@: missing filename after @", flag, name)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("--%s %s: %w", flag, name, err)
			}
			value = string(data)
		}
		out = append(out, name+"="+value)
	}
	return out, nil
}

// Execute runs the root command.
func Execute() {
	reportPath := os.Getenv("CIO_RUN_REPORT")
	if reportPath != "" {
		runreport.Start(reportPath, useragent.Version())
		// Include the validators Cobra registers for shell completion.
		rootCmd.InitDefaultCompletionCmd()
		reportArgCounts(rootCmd)
	}

	cmd, err := rootCmd.ExecuteC()
	// After Execute, not in a post-run hook, so a command that fails after a send went through still reports the charge.
	reportSendCost(rootCmd)
	exitCode := 0
	if err != nil {
		exitCode = exitStatus(err)
	}
	if reportPath != "" {
		reportCommandFailure(cmd, err)
		runreport.Finish(commandPathBelowRoot(cmd), exitCode)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// exitStatus returns the exit status for err, printing it as a general error
// unless a command already printed a structured error.
func exitStatus(err error) int {
	if code := output.PrintedExitCode(); code != 0 {
		return code
	}
	if printAccountUnderReview(err) || printTokenExchangeError(err) {
		return output.PrintedExitCode()
	}
	return output.PrintError(output.CodeGeneralError, err.Error(), nil)
}

// reportSendCost warns with the cost of the Flex sends this run started, if any.
func reportSendCost(cmd *cobra.Command) {
	if cents, ok := client.TakeSendCost(); ok {
		printWarning(cmd, "SEND_COST", fmt.Sprintf("This send costs about %s from the Flex wallet (%d cents).", client.FormatCents(cents), cents))
	}
}
