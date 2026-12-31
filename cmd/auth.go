package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/clipboard"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/runreport"
	"github.com/customerio/cli/internal/skills"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var isTerminalInput = func(fd uintptr) bool {
	return term.IsTerminal(int(fd))
}

// isCygwinTerminalInput reports a mintty, MSYS or Cygwin pty. Windows gives
// one as a named pipe, which term.IsTerminal doesn't count as a terminal.
var isCygwinTerminalInput = isatty.IsCygwinTerminal

var readPasswordInput = func(fd uintptr) ([]byte, error) {
	return term.ReadPassword(int(fd))
}

var readClipboard = clipboard.Read

// Clipboard polling knobs; shrunk in tests. The wait budget stays under
// typical agent tool-call timeouts (~2m) so a timed-out wait returns a clean
// error the caller can react to instead of being killed mid-poll.
var (
	clipboardPollInterval = time.Second
	clipboardWaitBudget   = 90 * time.Second
)

// clipboardToken reads a service-account token from the system clipboard.
//
// With wait=true it polls until a token-shaped value appears or the budget
// runs out, so the command can be started before the user has copied the
// token — no confirmation round-trip. While polling, non-token clipboard
// contents are ignored; they are never echoed, stored, or sent anywhere.
func clipboardToken(cmd *cobra.Command, wait bool) (string, error) {
	if wait {
		fmt.Fprintf(cmd.ErrOrStderr(), "Sign in and copy your token from:\n\n    %s\n\nWaiting for it on your clipboard (Ctrl-C cancels)...\n", resolveCLILoginURL(resolveLoginBaseURL(cmd)))
	}
	deadline := time.Now().Add(clipboardWaitBudget)
	for {
		text, err := readClipboard(cmd.Context())
		if err != nil {
			err = fmt.Errorf("could not read the clipboard: %w", err)
			output.PrintError(output.CodeGeneralError, err.Error(), map[string]any{
				"hint": "Remote shells (SSH, containers) can't see your local clipboard. Run 'cio auth login' in your own terminal, or pipe the token: pbpaste | cio auth login --with-token",
			})
			return "", err
		}
		token := strings.TrimSpace(text)
		if client.IsServiceAccountToken(token) {
			return token, nil
		}

		if !wait {
			if token == "" {
				err := fmt.Errorf("clipboard is empty")
				output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
					"hint": "Copy the token from the token page, then re-run, or add --wait to start watching the clipboard before the token is copied. If the token was already copied, this shell can't see your local clipboard (SSH, containers), so run 'cio auth login' in your own terminal instead.",
				})
				return "", err
			}
			// Unlike the generic token validation, don't echo any of the
			// input — whatever is on the clipboard may be unrelated and
			// sensitive.
			err := fmt.Errorf("clipboard contents don't look like a service account token (expected a %q or %q prefix)",
				client.ServiceAccountTokenPrefix, client.SandboxServiceAccountTokenPrefix)
			output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
				"hint": "Copy the token last — it must be the most recent thing on your clipboard — then re-run.",
			})
			return "", err
		}

		if time.Now().After(deadline) {
			err := fmt.Errorf("timed out waiting for a token on the clipboard")
			output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
				"hint": "Re-run the same command to keep waiting. If the token was already copied, this shell can't see your local clipboard (SSH, containers), so run 'cio auth login' in your own terminal instead.",
			})
			return "", err
		}
		select {
		case <-cmd.Context().Done():
			return "", cmd.Context().Err()
		case <-time.After(clipboardPollInterval):
		}
	}
}

var authCmd = &cobra.Command{
	Use:   "auth",
	Short: "Authenticate Customer.io CLI with the Customer.io API",
	Long: `Manage authentication for the Customer.io CLI.

Credentials are stored in ~/.cio/config.json by default.
Set CIO_CONFIG to use a separate config file.
You can also set the CIO_TOKEN environment variable or pass --token on any command.

AI agents can sign the user in: see 'cio auth login --help'. If the user
has no Customer.io account, 'cio auth signup' creates one.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

// ---------------------------------------------------------------------------
// auth login
// ---------------------------------------------------------------------------

var authLoginCmd = &cobra.Command{
	Use:   "login",
	Short: "Authenticate the Customer.io CLI",
	Long: `Sign in to the Customer.io CLI.

For AI agents: you can run this login for the user. Start the waiting
login and, in the same message, give the user these steps (they may not
see this command's output):
  $ cio auth login --from-clipboard --wait
  1. I've started a login command that watches your clipboard.
  2. Open https://fly.customer.io/cli and sign in.
  3. Copy the token shown. It's picked up automatically.
The command waits up to 90 seconds. On timeout, re-run it right away
without ending your turn. Never have the user paste a token into the
conversation. Plain 'cio auth login' asks for a pasted token when none is
stored or the stored one has expired, so it fails without a terminal. For
signup, remote shells and EU accounts, run 'cio skills read cio/auth.md'.

If you're already signed in, this prints a link to open Customer.io in
your browser — no password needed.

If this is your first time, you'll be guided to sign in at
fly.customer.io and paste a token back into your terminal.

After copying a token from the token page, you can read it straight from
your clipboard without pasting:
  $ cio auth login --from-clipboard

Add --wait to start the command first and have it pick the token up the
moment you copy it:
  $ cio auth login --from-clipboard --wait

For CI or non-interactive use:
  $ echo "$TOKEN" | cio auth login --with-token
  $ cio auth login <token>

Credentials are saved to the active profile and that profile becomes current.
Pass --profile <name> to log into a specific profile; without it, login
re-authenticates whichever profile is currently selected (see 'cio profile').`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		withToken, _ := cmd.Flags().GetBool("with-token")
		fromClipboard, _ := cmd.Flags().GetBool("from-clipboard")
		waitForClipboard, _ := cmd.Flags().GetBool("wait")

		if waitForClipboard && !fromClipboard {
			err := fmt.Errorf("--wait requires --from-clipboard")
			output.PrintError(output.CodeValidationError, err.Error(), nil)
			return err
		}

		var (
			token string
			err   error
		)
		apiURL := resolveLoginAPIURL(cmd)

		switch {
		case fromClipboard:
			token, err = clipboardToken(cmd, waitForClipboard)
			if err != nil {
				return err
			}
		case withToken:
			scanner := bufio.NewScanner(os.Stdin)
			if scanner.Scan() {
				token = strings.TrimSpace(scanner.Text())
			}
			if err := scanner.Err(); err != nil {
				err = fmt.Errorf("failed to read token from stdin: %w", err)
				output.PrintError(output.CodeGeneralError, err.Error(), nil)
				return err
			}
		case len(args) == 1:
			token = strings.TrimSpace(args[0])
		default:
			// If we already have a sa_live_ on disk, do the CLI → web
			// handoff: print a URL with a short-lived JWT that signs the
			// user into fly directly. Skips the password-reset detour for
			// users who signed up via CLI.
			existing := loadStoredServiceAccountToken()
			if existing != "" {
				if err := runLoginCLILink(cmd, existing); !errors.Is(err, errSavedLoginRejected) {
					return err
				}

				// The token page is on the saved host, so verify the new token there too.
				// A saved regional default is left out, since the new account may be in another region.
				if creds, err := client.ReadCredentials(); err == nil && apiURL == "" && creds.APIURL != client.BaseURLForRegion(creds.Region) {
					apiURL = creds.APIURL
				}
			}

			// Without a terminal, as in an agent's shell, stdin may never
			// close, so the prompt would hang. Say what works instead.
			if !canPromptForToken(cmd.InOrStdin()) {
				if existing != "" {
					err := fmt.Errorf("%w, and there is no terminal to paste a new token into", errSavedLoginRejected)
					output.PrintError(output.CodeAuthError, err.Error(), map[string]any{
						"status_code": http.StatusUnauthorized,
						"hint":        fmt.Sprintf("Run '%s' and have the user copy the token from the token page (see 'cio auth login --help').", clipboardLoginCommand(cmd, apiURL)),
					})
					return err
				}

				err := fmt.Errorf("no terminal to paste a token into")
				runreport.Reason("auth")
				output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
					"hint": "Run 'cio auth login --from-clipboard --wait' and have the user copy the token from the token page (see 'cio auth login --help'). To pipe a token in, use 'cio auth login --with-token'.",
				})
				return err
			}

			if existing != "" {
				fmt.Fprint(cmd.ErrOrStderr(), "Your saved login has expired or was revoked. Sign in again to replace it.\n\n")
			}

			// Print the URL rather than shelling out to a browser — works
			// under SSH, headless CI, and restrictive sandboxes.
			loginURL := resolveCLILoginURL(resolveLoginBaseURL(cmd))
			fmt.Fprintf(cmd.ErrOrStderr(), "Open this URL in a browser to create a CLI token:\n\n    %s\n\n", loginURL)
			fmt.Fprint(cmd.ErrOrStderr(), "After logging in, copy the token shown and paste it here.\n")

			token, err = readInteractiveToken(cmd.InOrStdin(), cmd.ErrOrStderr())
			if err != nil {
				output.PrintError(output.CodeGeneralError, err.Error(), nil)
				return err
			}
		}

		if token == "" {
			err := fmt.Errorf("token must not be empty")
			runreport.Reason("auth")
			output.PrintError(output.CodeValidationError, err.Error(), nil)
			return err
		}

		if !client.IsServiceAccountToken(token) {
			err := fmt.Errorf("token must start with %q or %q — got %q",
				client.ServiceAccountTokenPrefix,
				client.SandboxServiceAccountTokenPrefix,
				token[:min(len(token), 10)])
			runreport.Reason("auth")
			output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
				"hint": fmt.Sprintf("Service account tokens start with sa_live_. Copy the token from the token page (%s) or run cio auth signup for a new account.",
					resolveCLILoginURL(resolveLoginBaseURL(cmd))),
			})
			return err
		}

		// Discover region: exchange token through the default endpoint, then
		// call GET /v1/accounts/current to read data_center.
		result, err := client.DiscoverRegion(cmd.Context(), token, apiURL)
		if err != nil {
			// Don't persist on failure — a rejected token would pollute
			// ~/.cio/config.json and break every subsequent command.
			if printAccountUnderReview(err) {
				return err
			}
			output.PrintError(output.CodeAuthError, fmt.Sprintf("Authentication failed: %s", err.Error()), map[string]any{
				"hint": "Check that your token is valid, then re-run 'cio auth login'.",
			})
			return err
		}

		creds := &client.Credentials{
			ServiceAccountToken:  token,
			AccountID:            result.AccountID,
			Region:               result.Region,
			AccessToken:          result.AccessToken,
			AccessTokenExpiresAt: time.Now().Add(time.Duration(result.ExpiresIn) * time.Second),
		}

		// Persist a custom base URL (e.g. staging) so the profile reuses it
		// without re-passing --api-url on every command.
		if apiURL != "" {
			creds.APIURL = apiURL
		}

		if err := client.WriteCredentials(creds); err != nil {
			output.PrintError(output.CodeGeneralError, err.Error(), nil)
			return err
		}

		// Logging into a profile makes it the active one for later commands.
		profile := client.ActiveProfileName()
		if err := client.SetCurrentProfile(profile); err != nil {
			output.PrintError(output.CodeGeneralError, err.Error(), nil)
			return err
		}

		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"status":      "ok",
			"message":     "Authenticated successfully. Credentials saved to the selected config file",
			"profile":     profile,
			"account_id":  result.AccountID,
			"region":      result.Region,
			"base_url":    result.BaseURL,
			"token":       client.MaskToken(token),
			"data_center": result.Region,
		})
	},
}

// ---------------------------------------------------------------------------
// auth logout
// ---------------------------------------------------------------------------

var authLogoutCmd = &cobra.Command{
	Use:   "logout",
	Short: "Remove stored authentication credentials",
	Long:  "Delete the active profile's stored credentials from the selected config file.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		profile := client.ActiveProfileName()
		if err := client.DeleteCredentials(); err != nil {
			output.PrintError(output.CodeGeneralError, err.Error(), nil)
			return err
		}

		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"status":  "ok",
			"message": fmt.Sprintf("Credentials for profile %q removed from the selected config file", profile),
			"profile": profile,
		})
	},
}

// ---------------------------------------------------------------------------
// auth status
// ---------------------------------------------------------------------------

// noTokenHint follows the no-token errors from auth status and auth token.
// Agents run auth status first, so it names signup for a user with no account
// as well as the agent login for one who has an account.
const noTokenHint = "If the user has no Customer.io account, create one with 'cio auth signup start' (see 'cio auth signup --help'). For an existing account, run 'cio auth login --from-clipboard --wait' (see 'cio auth login --help')."

var authStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Display active authentication state",
	Long: `Show which token the CLI is currently using and whether it's valid, with
the account's plan and the workspaces this login can see. While Customer.io is
reviewing a new account, it also shows where the review stands.

Token resolution order:
  1. --token flag
  2. CIO_TOKEN environment variable
  3. Config file selected by CIO_CONFIG, or ~/.cio/config.json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		tokenFlag, _ := cmd.Flags().GetString("token")

		// Determine token source.
		var tokenSource string
		var token string

		switch {
		case tokenFlag != "":
			tokenSource = "flag"
			token = tokenFlag
		case os.Getenv("CIO_TOKEN") != "":
			tokenSource = "environment"
			token = os.Getenv("CIO_TOKEN")
		default:
			tokenSource = "config_file"
			if creds, err := client.ReadCredentials(); err == nil {
				token = creds.ServiceAccountToken
			}
			// Logins are saved to the config file, so say now if they can't
			// be, before the agent walks the user through one.
			if err := client.CheckConfigWritable(); err != nil {
				printWarning(cmd, "CONFIG_NOT_WRITABLE", "the CLI can't save credentials, so 'cio auth login' and 'cio auth signup verify' will fail until this is fixed. Cause: "+err.Error())
			}
		}

		if token == "" {
			err := fmt.Errorf("not authenticated. Run 'cio auth login' or set CIO_TOKEN")
			output.PrintError(output.CodeAuthError, err.Error(), map[string]any{
				"token_source": "none",
				"hint":         noTokenHint,
			})
			return err
		}

		statusResult := map[string]any{
			"status":       "authenticated",
			"profile":      client.ActiveProfileName(),
			"token_source": tokenSource,
			"token":        client.MaskToken(token),
		}

		// Stored metadata is only authoritative when the stored token is active.
		if tokenSource == "config_file" {
			if creds, err := client.ReadCredentials(); err == nil {
				if creds.Region != "" {
					statusResult["region"] = creds.Region
				}
				if creds.AccountID != "" {
					statusResult["account_id"] = creds.AccountID
				}
			}
		}

		// Verify the active token and derive account metadata from that session.
		c := clientFromCmd(cmd)
		if c != nil {
			statusResult["base_url"] = c.BaseURL()
			statusResult["read_only"] = c.ReadOnly()
			_, err := c.EnsureAccessToken(cmd.Context())
			if err == nil {
				var info *client.AccountInfo
				if info, err = c.CurrentAccountInfo(cmd.Context()); err == nil {
					if info.Region != "" {
						statusResult["region"] = info.Region
					}
					if info.AccountID != "" {
						statusResult["account_id"] = info.AccountID
					}
					if info.VerificationReviewState != "" {
						statusResult["verification_review_state"] = info.VerificationReviewState
						if info.VerificationReviewState == "needs_more_info" {
							statusResult["hint"] = needsMoreInfoHint
						}
					}
					if len(info.Workspaces) > 0 {
						statusResult["workspaces"] = info.Workspaces
					}
				} else if !client.IsAccountAccessLocked(err) {
					if tokenSource != "config_file" {
						statusResult["account_info_error"] = err.Error()
					}
					err = nil
				}
			}
			// A cached access token passes the exchange, so the account read can be the first refusal.
			switch {
			case client.IsAccountAccessLocked(err):
				statusResult["verified"] = false
				statusResult["verify_error"] = accountUnderReviewMessage
				statusResult["verify_error_code"] = output.CodeAccountUnderReview
				statusResult["hint"] = accountUnderReviewHint
			case err != nil:
				statusResult["verified"] = false
				statusResult["verify_error"] = err.Error()
			default:
				statusResult["verified"] = true
				if plan := accountPlan(cmd); plan != nil {
					statusResult["plan_type"] = plan.Type
					statusResult["plan_name"] = plan.Name
				}
			}
		}

		jq := GetJQFlag(cmd)
		data, _ := json.Marshal(statusResult)
		return output.FprintProcess(cmd.OutOrStdout(), json.RawMessage(data), jq, GetRawFlag(cmd))
	},
}

// planLookupTimeout bounds the plan lookup, so a slow answer can't hold up auth status.
const planLookupTimeout = 5 * time.Second

// accountPlan returns the plan the server scopes this account's skills to, or
// nil when it can't be resolved: auth status must still report the login.
func accountPlan(cmd *cobra.Command) *skills.Plan {
	opts := skillsLoadOptions(cmd)
	if opts.AccessToken == "" {
		return nil
	}

	// Untracked keeps a failed lookup out of the run report of a command that succeeded.
	ctx, cancel := context.WithTimeout(runreport.Untracked(cmd.Context()), planLookupTimeout)
	defer cancel()
	plan, err := skills.FetchPlan(ctx, opts)
	if err != nil {
		return nil
	}
	return plan
}

// ---------------------------------------------------------------------------
// auth token
// ---------------------------------------------------------------------------

var authTokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Print the active token",
	Long: `Print the active token to stdout.

Token resolution order:
  1. --token flag
  2. CIO_TOKEN environment variable
  3. Config file selected by CIO_CONFIG, or ~/.cio/config.json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		tokenFlag, _ := cmd.Flags().GetString("token")
		token := client.ResolveServiceAccountToken(tokenFlag)

		if token == "" {
			err := fmt.Errorf("no token found. Run 'cio auth login' or set CIO_TOKEN")
			output.PrintError(output.CodeAuthError, err.Error(), map[string]any{
				"hint": noTokenHint,
			})
			return err
		}

		// Print raw token to stdout (no JSON wrapping, like gh auth token).
		fmt.Fprintln(cmd.OutOrStdout(), token)
		return nil
	},
}

// ---------------------------------------------------------------------------
// auth signup
// ---------------------------------------------------------------------------

var authSignupCmd = &cobra.Command{
	Use:   "signup",
	Short: "Create a new Customer.io account",
	Long: `Create a new Customer.io account from the command line.

Step 1: 'cio auth signup start' sends a verification code to your email.
Step 2: 'cio auth signup verify' confirms the code and creates your account.

We strongly recommend passing company_name to verify. It names your account
and its first workspace, and helps us get your account ready.

If your company already has a Customer.io account, verify creates nothing
and offers a choice: 'cio auth signup join' asks to join your team's
account, and verify with the offer's signup_token creates a new account.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var authSignupStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Email a 6-digit verification code to the given address",
	Long: `Send a verification code to the given email address.

  cio auth signup start --json '{"email":"you@example.com"}'

Only the email goes here. The data center, company name, and the user's
name go on 'cio auth signup verify'. Have the company name ready: it's
optional but strongly recommended.`,
	Args: cobra.NoArgs,
	RunE: runAuthSignupStart,
}

var authSignupVerifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Confirm the verification code and create the account",
	Long: `Confirm the verification code and create the account.

  cio auth signup verify --json '{
    "email": "you@example.com",
    "code": "123456",
    "company_name": "Acme",
    "first_name": "Ada",
    "last_name": "Lovelace",
    "data_center": "us"
  }'

data_center is required and is "us" or "eu". It can't be changed once the
account exists.

company_name is optional but strongly recommended. It names your account and
its first workspace, and helps us get your account ready. Without it, we guess
a name from your email. Agents: ask the user for it, and leave it out rather
than making one up.

On success, your credentials are saved automatically and you're ready
to use the CLI.

If Customer.io creates the account under review, the response has
access_locked: true, status "under_review" and next_steps, and no token:
nothing is saved and signing in is refused until the review is lifted.
Don't sign up again. After that, sign in to the new account with
'cio auth login --from-clipboard --wait'.

If your company already has a Customer.io account, no account is created.
The response has join_available, a message, and two ready-to-run choices:
request_access ('cio auth signup join') and create_new_account (verify
again with signup_token in place of code).`,
	Args: cobra.NoArgs,
	RunE: runAuthSignupVerify,
}

func runAuthSignupStart(cmd *cobra.Command, args []string) error {
	return runSignupStart(cmd, "/v1/account_signup")
}

func runAuthSignupVerify(cmd *cobra.Command, args []string) error {
	body, err := GetJSONBody(cmd)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), map[string]string{
			"flag": "--json",
		})
		return err
	}
	if body == nil {
		err := fmt.Errorf("--json is required (request body for /v1/account_signup/code)")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}
	body = withOfferJoin(body)

	baseURL := resolveSignupBaseURL(cmd)
	timeout, _ := cmd.Flags().GetDuration("timeout")

	if GetDryRun(cmd) {
		dryRun := map[string]any{
			"dry_run": true,
			"method":  "POST",
			"url":     baseURL + "/v1/account_signup/code",
			"headers": map[string]string{
				"Content-Type": "application/json",
			},
			"body": json.RawMessage(body),
		}
		return output.FprintJSON(cmd.OutOrStdout(), dryRun)
	}

	// Verify creates the account, so check first that its credentials can be
	// saved: otherwise a read-only home leaves the user with an account and no
	// saved login.
	if err := client.CheckConfigWritable(); err != nil {
		output.PrintError(output.CodeGeneralError, err.Error(), map[string]any{
			"hint": "No account was created. Fix the location, then run this command again. If the code has expired, run 'cio auth signup start' for a new one.",
		})
		return err
	}

	result, err := client.PostAnonymous(cmd.Context(), baseURL, "/v1/account_signup/code", body, timeout)
	if err != nil {
		return handleWriteError(cmd, "POST", err)
	}
	if offer, ok := parseJoinOffer(result); ok {
		result, err = resolveJoinOffer(cmd, baseURL, timeout, body, offer)
		if err != nil || result == nil {
			return err
		}
	}

	if out, ok := underReviewSignupResult(result, underReviewLoginCommand(cmd)); ok {
		// As with a join offer, a --jq filter could hide that nothing was saved, so it prints whole.
		if GetJQFlag(cmd) != "" {
			printWarning(cmd, "JQ_NOT_APPLIED", "the account was created under review and no credentials were saved, so --jq was not applied and the whole result is printed.")
		}
		return output.FprintJSON(cmd.OutOrStdout(), out)
	}

	// Persist the bootstrap token so subsequent cio calls are authenticated.
	// The returned service account token is shown once by the server; saving
	// it here is the agent-friendly default. On save failure we still print
	// the response so the caller can capture the token manually.
	saveErr := saveSignupCredentials(result, body, baseURL)

	if err := printWriteResult(cmd, "POST", result, GetJQFlag(cmd)); err != nil {
		return err
	}
	if saveErr != nil {
		output.PrintError(output.CodeGeneralError,
			fmt.Sprintf("signup succeeded but saving credentials failed: %s", saveErr.Error()),
			map[string]any{
				"hint": "Capture 'token' from the response above and run: cio auth login --with-token",
			})
		return saveErr
	}
	return nil
}

// signupUnderReviewNextSteps is what verify prints when Customer.io created the
// account under review: it has no token, so the CLI saves nothing.
const signupUnderReviewNextSteps = "The account was created and is under review by Customer.io. No credentials were issued or saved, and signing in is refused until the review is lifted. " +
	"Don't run signup again. Once Customer.io lifts the review, sign in to the new account with '%s' (see 'cio auth login --help'). For help, contact Customer.io support."

// underReviewLoginCommand is the login for the new account, with the --api-url
// and profile this signup used, so it signs in to the same host and profile.
func underReviewLoginCommand(cmd *cobra.Command) string {
	apiURL, _ := cmd.Flags().GetString("api-url")
	return clipboardLoginCommand(cmd, apiURL)
}

// clipboardLoginCommand is the waiting login for apiURL, if set, and the
// profile this command was asked to use.
func clipboardLoginCommand(cmd *cobra.Command, apiURL string) string {
	parts := []string{"cio auth login --from-clipboard --wait"}
	if apiURL != "" {
		parts = append(parts, "--api-url", shellQuote(apiURL))
	}
	profile, _ := cmd.Flags().GetString("profile")
	if profile == "" {
		profile = strings.TrimSpace(os.Getenv("CIO_PROFILE"))
	}
	if profile != "" {
		parts = append(parts, "--profile", shellQuote(profile))
	}
	return strings.Join(parts, " ")
}

// underReviewSignupResult adds status and next_steps to a verify response that
// has access_locked set, and reports whether it had.
func underReviewSignupResult(result json.RawMessage, loginCommand string) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(result, &fields) != nil {
		return nil, false
	}
	var locked bool
	if json.Unmarshal(fields["access_locked"], &locked) != nil || !locked {
		return nil, false
	}
	fields["status"] = mustJSON("under_review")
	fields["next_steps"] = mustJSON(fmt.Sprintf(signupUnderReviewNextSteps, loginCommand))
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return out, true
}

// saveSignupCredentials extracts the bootstrap token + account_id from a
// successful /v1/account_signup/code response and writes them to
// the selected config file. Region priority: response data_center (authoritative
// from server), then request body data_center, then --api-url, then "us".
func saveSignupCredentials(response json.RawMessage, requestBody []byte, baseURL string) error {
	var parsed struct {
		Token      string          `json:"token"`
		AccountID  json.RawMessage `json:"account_id"`
		DataCenter string          `json:"data_center"`
	}
	if err := json.Unmarshal(response, &parsed); err != nil {
		return fmt.Errorf("parse signup response: %w", err)
	}
	if parsed.Token == "" {
		return fmt.Errorf("signup response missing 'token'")
	}
	if !client.IsServiceAccountToken(parsed.Token) {
		return fmt.Errorf("signup response token is not a supported service account credential")
	}

	accountID := strings.Trim(string(parsed.AccountID), `"`)
	if accountID == "" || accountID == "null" {
		accountID = ""
	}

	region := strings.ToLower(strings.TrimSpace(parsed.DataCenter))
	if region == "" {
		var req struct {
			DataCenter string `json:"data_center"`
		}
		_ = json.Unmarshal(requestBody, &req)
		region = strings.ToLower(strings.TrimSpace(req.DataCenter))
	}
	if region == "" {
		region = client.RegionFromBaseURL(baseURL)
	}
	if region == "" {
		region = "us"
	}

	creds := &client.Credentials{
		ServiceAccountToken: parsed.Token,
		AccountID:           accountID,
		Region:              region,
	}
	return client.WriteCredentials(creds)
}

// runSignupStart sends signup start: validates --json, drops data_center
// (verify takes it), resolves the base URL, honors --dry-run, and prints the
// response as JSON. Verify has its own handler because it saves credentials.
func runSignupStart(cmd *cobra.Command, path string) error {
	body, err := GetJSONBody(cmd)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), map[string]string{
			"flag": "--json",
		})
		return err
	}
	if body == nil {
		err := fmt.Errorf("--json is required (request body for %s)", path)
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	body = dropSignupStartDataCenter(cmd, body)

	baseURL := resolveSignupBaseURL(cmd)
	timeout, _ := cmd.Flags().GetDuration("timeout")

	if GetDryRun(cmd) {
		dryRun := map[string]any{
			"dry_run": true,
			"method":  "POST",
			"url":     baseURL + path,
			"headers": map[string]string{
				"Content-Type": "application/json",
			},
			"body": json.RawMessage(body),
		}
		return output.FprintJSON(cmd.OutOrStdout(), dryRun)
	}

	result, err := client.PostAnonymous(cmd.Context(), baseURL, path, body, timeout)
	if err != nil {
		return handleWriteError(cmd, "POST", err)
	}

	return printWriteResult(cmd, "POST", result, GetJQFlag(cmd))
}

// dropSignupStartDataCenter removes data_center from a signup start body. The
// start endpoint rejects it as an unknown field, yet agents send it there
// because the region is part of signing up; it belongs on verify. Dropping it
// here, with a warning that says where it goes, saves a failed request.
func dropSignupStartDataCenter(cmd *cobra.Command, body json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body
	}
	dc, ok := fields["data_center"]
	if !ok {
		return body
	}
	delete(fields, "data_center")
	stripped, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	// Repeat the agent's value only when verify will accept it, so a null or a
	// wrong region isn't passed along as advice.
	pass := `"us" or "eu"`
	var region string
	if json.Unmarshal(dc, &region) == nil && (strings.EqualFold(region, "us") || strings.EqualFold(region, "eu")) {
		pass = fmt.Sprintf("%q", strings.ToLower(region))
	}
	printWarning(cmd, "FIELD_MOVED_TO_VERIFY", fmt.Sprintf(
		"removed data_center from this request: signup start takes only the email. Pass \"data_center\": %s to 'cio auth signup verify' instead", pass))
	return stripped
}

// loadStoredServiceAccountToken reads the saved sa_live_ token from
// the selected config file. It deliberately ignores CIO_TOKEN and the --token
// flag — `cio auth login` is about persisting credentials, so we only
// branch into the handoff flow when we already wrote a config file.
func loadStoredServiceAccountToken() string {
	creds, err := client.ReadCredentials()
	if err != nil {
		return ""
	}
	if !client.IsServiceAccountToken(creds.ServiceAccountToken) {
		return ""
	}
	return creds.ServiceAccountToken
}

var errSavedLoginRejected = errors.New("your saved login has expired or was revoked")

// runLoginCLILink exchanges a stored sa_live_ for a short-lived JWT and
// prints a one-click URL the user can open to sign into the Customer.io
// web UI. The CLI's stored credentials are unchanged — this flow only
// bootstraps a browser session, it does not refresh the saved token.
// If the saved login's own host rejects saToken, it returns
// errSavedLoginRejected without printing an error, so the caller can start a
// new sign-in.
func runLoginCLILink(cmd *cobra.Command, saToken string) error {
	// Honor the host the stored credentials were issued against before falling
	// back to the region default. Otherwise a token minted on a non-production
	// host gets exchanged against us.fly.customer.io and is rejected with a 401
	// — the same resolution order used by every other command.
	baseURL := resolveLoginBaseURL(cmd)
	if baseURL == "" {
		baseURL = client.BaseURLForRegion("us")
	}
	timeout, _ := cmd.Flags().GetDuration("timeout")

	resp, err := client.MintLoginCLILink(cmd.Context(), baseURL, saToken, timeout)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized && isSavedLoginHost(baseURL) {
		return errSavedLoginRejected
	}

	if err != nil {
		return handleAPIError(err)
	}

	uiURL := resolveCLILoginURL(baseURL) + "?token=" + url.QueryEscape(resp.HandoffToken)

	fmt.Fprintf(cmd.ErrOrStderr(), "You're already signed in. Open this URL in your browser to access Customer.io:\n\n    %s\n\n", uiURL)
	fmt.Fprintf(cmd.ErrOrStderr(), "This link is valid for %d seconds.\n", resp.ExpiresIn)

	return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
		"status":     "ok",
		"message":    "Open the URL in your browser to sign into Customer.io.",
		"url":        uiURL,
		"expires_in": resp.ExpiresIn,
	})
}

// isSavedLoginHost reports whether baseURL is the host the saved login belongs
// to. Another host, as from --api-url, refuses a login that still works.
func isSavedLoginHost(baseURL string) bool {
	creds, err := client.ReadCredentials()
	if err != nil {
		return false
	}
	saved := creds.APIURL
	if saved == "" {
		saved = client.BaseURLForRegion(creds.Region)
	}
	return strings.TrimRight(baseURL, "/") == strings.TrimRight(saved, "/")
}

// resolveCLILoginURL returns the hosted CLI login page URL for a given API base
// URL. CIO_UI_URL overrides the origin entirely (non-production or test flows).
// Otherwise the /cli page is served by the shared, region-less frontend that
// fronts the API host, so we derive the UI origin by dropping the region label:
//
//	https://us.fly.customer.io -> https://fly.customer.io/cli
//	https://eu.fly.customer.io -> https://fly.customer.io/cli
func resolveCLILoginURL(apiBaseURL string) string {
	if envURL := os.Getenv("CIO_UI_URL"); envURL != "" {
		return strings.TrimRight(envURL, "/") + "/cli"
	}
	if origin := uiOriginFromAPIBase(apiBaseURL); origin != "" {
		return origin + "/cli"
	}
	return "https://fly.customer.io/cli"
}

// uiOriginFromAPIBase derives the region-less UI origin from an API base URL by
// stripping a leading "us." or "eu." region label from the host. Returns "" for
// an unparseable or empty URL so the caller can fall back to the default.
func uiOriginFromAPIBase(apiBaseURL string) string {
	u, err := url.Parse(strings.TrimRight(apiBaseURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	host := u.Host
	if i := strings.IndexByte(host, '.'); i > 0 {
		switch strings.ToLower(host[:i]) {
		case "us", "eu":
			host = host[i+1:]
		}
	}
	return u.Scheme + "://" + host
}

// resolveLoginBaseURL determines the API base URL the login flow should talk to,
// in the same priority order as client.ResolveBaseURL: --api-url > CIO_API_URL >
// the active profile's stored APIURL > the region default. Returns "" only when
// nothing is known (e.g. a first-time login with no stored credentials).
func resolveLoginBaseURL(cmd *cobra.Command) string {
	if u := resolveLoginAPIURL(cmd); u != "" {
		return u
	}
	if creds, err := client.ReadCredentials(); err == nil {
		if creds.APIURL != "" {
			return creds.APIURL
		}
		if creds.Region != "" {
			return client.BaseURLForRegion(creds.Region)
		}
	}
	return ""
}

// resolveLoginAPIURL picks --api-url > CIO_API_URL > the default token
// exchange path inside DiscoverRegion.
func resolveLoginAPIURL(cmd *cobra.Command) string {
	apiURL, _ := cmd.Flags().GetString("api-url")
	if apiURL != "" {
		return apiURL
	}
	if envURL := os.Getenv("CIO_API_URL"); envURL != "" {
		return envURL
	}
	return ""
}

// canPromptForToken reports whether plain login can prompt for a pasted token,
// which needs a terminal. Agent shells give stdin as /dev/null or as a pipe or
// socket that never closes, and piped tokens go through --with-token. A reader
// that isn't a file, as in tests, is read as is. A Git Bash or Cygwin pty
// counts as a terminal, and its prompt reads the pasted line.
func canPromptForToken(input io.Reader) bool {
	f, ok := input.(*os.File)
	return !ok || isTerminalInput(f.Fd()) || isCygwinTerminalInput(f.Fd())
}

func readInteractiveToken(input io.Reader, stderr io.Writer) (string, error) {
	var (
		fd    uintptr
		hasFD bool
	)
	if f, ok := input.(*os.File); ok {
		fd = f.Fd()
		hasFD = true
	}
	return readInteractiveTokenWithTTY(input, stderr, fd, hasFD)
}

func readInteractiveTokenWithTTY(input io.Reader, stderr io.Writer, fd uintptr, hasFD bool) (string, error) {
	fmt.Fprint(stderr, "Paste token: ")

	if hasFD && isTerminalInput(fd) {
		tokenBytes, err := readPasswordInput(fd)
		fmt.Fprintln(stderr)
		if err != nil {
			return "", fmt.Errorf("failed to read token: %w", err)
		}

		return strings.TrimSpace(string(tokenBytes)), nil
	}

	scanner := bufio.NewScanner(input)
	if scanner.Scan() {
		return strings.TrimSpace(scanner.Text()), nil
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("failed to read token: %w", err)
	}
	return "", nil
}

// resolveSignupBaseURL picks --api-url > CIO_API_URL > the default US base URL.
// These endpoints don't require a stored region since they run pre-account.
func resolveSignupBaseURL(cmd *cobra.Command) string {
	apiURL, _ := cmd.Flags().GetString("api-url")
	if apiURL != "" {
		return apiURL
	}
	if envURL := os.Getenv("CIO_API_URL"); envURL != "" {
		return envURL
	}
	return client.BaseURLForRegion("us")
}

// ---------------------------------------------------------------------------
// init
// ---------------------------------------------------------------------------

func init() {
	authLoginCmd.Flags().Bool("with-token", false, "Read token from standard input")
	authLoginCmd.Flags().Bool("from-clipboard", false, "Read token from the system clipboard")
	authLoginCmd.Flags().Bool("wait", false, "With --from-clipboard: poll until a token appears on the clipboard")
	authLoginCmd.MarkFlagsMutuallyExclusive("with-token", "from-clipboard")

	authSignupCmd.AddCommand(authSignupStartCmd)
	authSignupCmd.AddCommand(authSignupVerifyCmd)
	authSignupCmd.AddCommand(authSignupJoinCmd)

	authCmd.AddCommand(authLoginCmd)
	authCmd.AddCommand(authLogoutCmd)
	authCmd.AddCommand(authStatusCmd)
	authCmd.AddCommand(authTokenCmd)
	authCmd.AddCommand(authSignupCmd)
	rootCmd.AddCommand(authCmd)
}
