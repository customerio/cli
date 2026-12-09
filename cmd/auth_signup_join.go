package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
)

// When the email's company already pays for Customer.io, signup verify pauses
// after the code instead of creating an account, so the user can ask to join
// their team's account. The server returns a join_token, for 'cio auth signup
// join', and a signup_token, which 'cio auth signup verify' takes in place of
// the code to create a new account anyway.

var authSignupJoinCmd = &cobra.Command{
	Use:   "join",
	Short: "Ask to join your company's existing Customer.io account",
	Long: `Ask an admin of your company's Customer.io account to let you in.

Run it after 'cio auth signup verify' reports join_available, with the
request_access json it printed:

  cio auth signup join --json '{
    "join_token": "...",
    "account_id": "...",
    "first_name": "Ada",
    "last_name": "Lovelace"
  }'

No account is created and no credentials are saved. When an admin approves,
you get an email to set your password; then run 'cio auth login'.`,
	Args: cobra.NoArgs,
	RunE: runAuthSignupJoin,
}

// joinTokenPattern matches the URL-safe base64 tokens the server mints, so a
// token can't change the path it is sent to.
var joinTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_=-]+$`)

var accountIDPattern = regexp.MustCompile(`^[0-9]+$`)

const (
	joinNextSteps = "Your request was sent to the admins of your company's Customer.io account. No account was created and no credentials were saved. " +
		"When an admin approves, you get an email to set your password. Then run 'cio auth login' to connect the CLI to that account."
	signupTokenLifetime = "30 minutes"
)

type joinOffer struct {
	JoinAvailable bool   `json:"join_available"`
	JoinToken     string `json:"join_token"`
	SignupToken   string `json:"signup_token"`
}

type joinMatch struct {
	Match     string `json:"match"`
	AccountID string `json:"account_id"`
}

// signupChoice is a command the agent can run as is, with its --json body.
type signupChoice struct {
	Command string                     `json:"command"`
	JSON    map[string]json.RawMessage `json:"json"`
}

// withOfferJoin asks verify for the join offer whenever the body checks a
// code, rather than continuing an earlier offer with its signup_token.
func withOfferJoin(body json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body
	}
	for k, v := range fields {
		var signupToken string
		if strings.EqualFold(k, "signup_token") && json.Unmarshal(v, &signupToken) == nil && signupToken != "" {
			return body
		}
	}
	deleteFold(fields, "offer_join")
	fields["offer_join"] = json.RawMessage("true")
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

func parseJoinOffer(result json.RawMessage) (*joinOffer, bool) {
	var offer joinOffer
	if err := json.Unmarshal(result, &offer); err != nil || !offer.JoinAvailable {
		return nil, false
	}
	return &offer, true
}

func lookupJoinMatch(ctx context.Context, baseURL, joinToken string, timeout time.Duration) (*joinMatch, error) {
	raw, err := client.GetAnonymous(ctx, baseURL, "/v1/join_request_tokens/"+url.PathEscape(joinToken)+"/accounts", timeout)
	if err != nil {
		return nil, err
	}
	var match joinMatch
	if err := json.Unmarshal(raw, &match); err != nil {
		return nil, fmt.Errorf("parse join account lookup: %w", err)
	}
	return &match, nil
}

// continueSignupBody is the verify body that creates the account after an
// offer: the original fields, with signup_token in place of the code.
func continueSignupBody(body json.RawMessage, signupToken, reason string) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		fields = map[string]json.RawMessage{}
	}
	deleteFold(fields, "code", "offer_join", "signup_token", "join_continue_reason")
	fields["signup_token"] = mustJSON(signupToken)
	fields["join_continue_reason"] = mustJSON(reason)
	return fields
}

// deleteFold removes keys in any casing, because the server reads JSON keys
// without regard to case.
func deleteFold(fields map[string]json.RawMessage, keys ...string) {
	for k := range fields {
		for _, key := range keys {
			if strings.EqualFold(k, key) {
				delete(fields, k)
			}
		}
	}
}

func mustJSON(v string) json.RawMessage {
	out, _ := json.Marshal(v)
	return out
}

// resolveJoinOffer decides what verify does after an offer. With one team
// account to join it prints the user's two choices and returns nil. Otherwise
// the offer can't help, so it creates the account and returns the response.
func resolveJoinOffer(cmd *cobra.Command, baseURL string, timeout time.Duration, body json.RawMessage, offer *joinOffer) (json.RawMessage, error) {
	match, lookupErr := lookupJoinMatch(cmd.Context(), baseURL, offer.JoinToken, timeout)

	if lookupErr == nil && match.Match == "single" && !accountIDPattern.MatchString(match.AccountID) {
		lookupErr = fmt.Errorf("lookup named no account to join")
	}

	var reason, warning string
	switch {
	case lookupErr != nil:
		reason = "load_error"
		warning = "your company already has a Customer.io account, but the CLI couldn't look it up, so it created a new account for you. To use your team's account instead, ask a colleague to invite you. Lookup error: " + lookupErr.Error()
	case match.Match == "single":
		return nil, printJoinChoices(cmd, body, offer, match.AccountID)
	case match.Match == "multiple":
		reason = "multiple_match"
		warning = "your company has more than one Customer.io account, so the CLI couldn't tell which one to ask to join and created a new account for you. To use one of your team's accounts instead, ask a colleague to invite you."
	default:
		reason = "no_match"
	}

	cont, err := json.Marshal(continueSignupBody(body, offer.SignupToken, reason))
	if err != nil {
		return nil, err
	}
	result, err := client.PostAnonymous(cmd.Context(), baseURL, "/v1/account_signup/code", cont, timeout)
	if err != nil {
		// The offer used up the code, so without the signup_token the user
		// would need a new one. The server spends the token only when it creates
		// the account, so a retry can't make a second one.
		printWarning(cmd, "SIGNUP_NOT_FINISHED", fmt.Sprintf("the code was accepted but creating the account failed. Within %s, retry with %s and this json: %s. A retry can't create a second account: if the first one was created after all, the retry is refused and the user can sign in to Customer.io with their email.", signupTokenLifetime, signupCommand(cmd, "verify"), cont))
		return nil, handleAPIError(err)
	}
	if warning != "" {
		printWarning(cmd, "TEAM_ACCOUNT_NOT_OFFERED", warning)
	}
	return result, nil
}

// signupCommand names a signup subcommand with the API URL and profile this
// run used, from a flag or the environment, so running it again sends to the
// same server and saves to the same profile.
func signupCommand(cmd *cobra.Command, sub string) string {
	parts := []string{"cio auth signup", sub, "--api-url", shellQuote(resolveSignupBaseURL(cmd))}
	profile, _ := cmd.Flags().GetString("profile")
	if profile == "" {
		profile = strings.TrimSpace(os.Getenv("CIO_PROFILE"))
	}
	if profile != "" {
		parts = append(parts, "--profile", shellQuote(profile))
	}
	return strings.Join(parts, " ")
}

// shellSafe matches values that POSIX shells, cmd.exe and PowerShell all pass as
// one argument unchanged, so they print unquoted.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_+=:./-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func printJoinChoices(cmd *cobra.Command, body json.RawMessage, offer *joinOffer, accountID string) error {
	// Read the names as join will, so the printed choice passes its checks.
	var names struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
	}
	_ = json.Unmarshal(body, &names)
	names.FirstName = strings.TrimSpace(names.FirstName)
	names.LastName = strings.TrimSpace(names.LastName)

	join := map[string]json.RawMessage{
		"join_token": mustJSON(offer.JoinToken),
		"account_id": mustJSON(accountID),
	}
	if names.FirstName != "" {
		join["first_name"] = mustJSON(names.FirstName)
	}
	if names.LastName != "" {
		join["last_name"] = mustJSON(names.LastName)
	}
	hasNames := names.FirstName != "" && names.LastName != ""

	message := "The user's company already has a Customer.io account, so no account was created. " +
		"Ask the user whether to request access to their team's account (an admin approves it) or to create a new account of their own, " +
		"then run the matching command with its json. create_new_account expires in " + signupTokenLifetime + "."
	if !hasNames {
		message += " Add the user's first_name and last_name to request_access's json before running it."
	}

	out, err := json.Marshal(map[string]any{
		"join_available": true,
		"message":        message,
		"request_access": signupChoice{Command: signupCommand(cmd, "join"), JSON: join},
		"create_new_account": signupChoice{
			Command: signupCommand(cmd, "verify"),
			JSON:    continueSignupBody(body, offer.SignupToken, "declined_offer"),
		},
	})
	if err != nil {
		return err
	}
	// The pause is not the response a --jq filter was written for, and both
	// choices must reach the agent, so the offer always prints whole.
	if GetJQFlag(cmd) != "" {
		printWarning(cmd, "JQ_NOT_APPLIED", "signup paused for a join offer, so --jq was not applied and the whole offer is printed. No account was created.")
	}
	return output.FprintJSON(cmd.OutOrStdout(), json.RawMessage(out))
}

func runAuthSignupJoin(cmd *cobra.Command, args []string) error {
	body, err := GetJSONBody(cmd)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), map[string]string{"flag": "--json"})
		return err
	}
	if body == nil {
		err := errors.New(`--json is required: {"join_token":"...","account_id":"...","first_name":"...","last_name":"..."}`)
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}
	var req struct {
		JoinToken string `json:"join_token"`
		AccountID string `json:"account_id"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		output.PrintError(output.CodeValidationError, "invalid --json: "+err.Error(), nil)
		return err
	}
	req.FirstName = strings.TrimSpace(req.FirstName)
	req.LastName = strings.TrimSpace(req.LastName)
	var invalid []string
	if !joinTokenPattern.MatchString(req.JoinToken) {
		invalid = append(invalid, "join_token")
	}
	if !accountIDPattern.MatchString(req.AccountID) {
		invalid = append(invalid, "account_id")
	}
	if req.FirstName == "" {
		invalid = append(invalid, "first_name")
	}
	if req.LastName == "" {
		invalid = append(invalid, "last_name")
	}
	if len(invalid) > 0 {
		err := fmt.Errorf("missing or invalid: %s", strings.Join(invalid, ", "))
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"hint": "Use the request_access json that 'cio auth signup verify' printed. Ask the user for their first and last name.",
		})
		return err
	}

	baseURL := resolveSignupBaseURL(cmd)
	timeout, _ := cmd.Flags().GetDuration("timeout")
	joinPath := "/v1/join_request_tokens/" + url.PathEscape(req.JoinToken) + "/join_requests"
	joinBody, err := json.Marshal(map[string]string{
		"account_id": req.AccountID,
		"first_name": req.FirstName,
		"last_name":  req.LastName,
		"source":     "cli",
	})
	if err != nil {
		return err
	}

	if GetDryRun(cmd) {
		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"dry_run": true,
			"method":  "POST",
			"url":     baseURL + joinPath,
			"headers": map[string]string{"Content-Type": "application/json"},
			"body":    json.RawMessage(joinBody),
		})
	}

	result, err := client.PostAnonymous(cmd.Context(), baseURL, joinPath, joinBody, timeout)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			output.PrintError(output.CodeAPIError, "the join offer has expired or was already used", map[string]any{
				"hint": "Run 'cio auth signup start' for a new code, then 'cio auth signup verify' again.",
			})
			return err
		}
		return handleWriteError(cmd, "POST", err)
	}

	var sent struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(result, &sent); err != nil || sent.Status != "sent" {
		err := fmt.Errorf("the server did not confirm the join request: %s", string(result))
		output.PrintError(output.CodeAPIError, err.Error(), map[string]any{
			"hint": "The request may have been recorded. Don't send it again; ask the user to check with an admin of their team's account.",
		})
		return err
	}
	out, err := json.Marshal(map[string]string{"status": sent.Status, "next_steps": joinNextSteps})
	if err != nil {
		return err
	}
	return printWriteResult(cmd, "POST", out, GetJQFlag(cmd))
}
