package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/validate"
	"github.com/spf13/cobra"
)

var billingStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show Flex credits, free grants, forecasts and plan limits",
	Long: `Show what a Flex account has left this billing period, when credits or a free
grant will run out at the current rate, and how close each workspace is to its
plan limits. Read-only, so it runs under --read-only.

Forecasts use the average daily usage so far this period and stop at the
period end, when the free grants renew. When a meter's free grant runs out, its
usage is paid for from credits, so the credits forecast speeds up from that day.
Agent usage is the exception: it can't draw on credits, so it stops instead.

Flex accounts only. The login needs access to the account's billing.

Output:
  period     the billing period's first and last day
  funds      balance_usd, spent_usd this period, daily_spend_usd, and
             runs_out_on (today when the balance is zero, null when credits
             last the period). low, low_threshold_usd and auto_reload say
             whether the balance is at or below the point where Billing
             shows Low balance: the auto-reload threshold while auto-reload
             is on, and $5 otherwise. They're left out by older servers and
             when the auto-reload settings can't be read, and without
             billing access only low is shown
  meters     per meter: usage, free grant left, grant_runs_out_on (today
             once it's used up, null when it lasts the period), and
             rate_usd per unit
  limits     workspaces, and custom object types and data-driven segments
             per workspace (allowed is null when there's no limit). Counts
             cover the workspaces this login can see. A workspace whose
             settings can't be read gets an error on its segments entry,
             with used and allowed null, and the rest still reports.
             stored_profiles is the people and objects stored across the
             account against its storage limit, with zone ok, soft (past
             the limit, new ones still stored) or hard (new ones refused).
             It's left out when the account has no storage limit.
  warnings   FUNDS_LOW (no credits left, or credits run out this period at the
             current rate), BALANCE_LOW (the balance is at or below its
             low-balance threshold; both can appear), GRANT_LOW, LIMIT_NEAR
             or LIMIT_REACHED, each with a message to pass on

Examples:
  cio billing status
  cio billing status --jq .warnings
  cio billing status --jq .funds.runs_out_on -r`,
	Args: cobra.NoArgs,
	RunE: runBillingStatus,
}

func init() {
	billingCmd.AddCommand(billingStatusCmd)
}

// agentUsageMeter only draws on its own grant, never on funds.
const agentUsageMeter = "agent_usage"

type billingAccount struct {
	ID                json.Number             `json:"id"`
	BillingVendor     string                  `json:"billing_vendor"`
	VerificationState string                  `json:"verification_state"`
	GatedFeatures     map[string]gatedFeature `json:"gated_features"`
}

type gatedFeature struct {
	Limit int `json:"limit"`
}

type walletUsage struct {
	Start   string                 `json:"start"`
	End     string                 `json:"end"`
	Balance walletBalance          `json:"balance"`
	Meters  map[string]walletMeter `json:"meters"`
	Storage *walletStorage         `json:"storage"`
}

// walletStorage is absent for an account without storage limits.
type walletStorage struct {
	Stored int    `json:"stored"`
	Limit  *int   `json:"limit"`
	Zone   string `json:"zone"`
}

const storedProfilesLimit = "stored_profiles"

// Storage zones, as the wallet reports them.
const (
	storageZoneSoft = "soft"
	storageZoneHard = "hard"
)

// storageNearShare is the share of the storage limit at which status starts
// to warn, so there's time to add storage before creates are refused.
const storageNearShare = 0.85

type walletBalance struct {
	Used      float64 `json:"used"`
	Remaining float64 `json:"remaining"`
	// Low, LowThreshold and AutoTopUp are absent from servers that predate them. Without billing access only Low is
	// sent.
	Low          *bool    `json:"low"`
	LowThreshold *float64 `json:"low_threshold"`
	AutoTopUp    *bool    `json:"auto_top_up"`
}

type walletMeter struct {
	GrantTotal     int64   `json:"grant_total"`
	GrantUsed      int64   `json:"grant_used"`
	GrantRemaining int64   `json:"grant_remaining"`
	BalanceUsed    int64   `json:"balance_used"`
	BalanceCost    float64 `json:"balance_cost"`
	TotalUsed      int64   `json:"total_used"`
}

type billingStatus struct {
	Period   billingPeriod          `json:"period"`
	Funds    fundsStatus            `json:"funds"`
	Meters   map[string]meterStatus `json:"meters"`
	Limits   []limitStatus          `json:"limits"`
	Warnings []billingWarning       `json:"warnings"`
}

type billingPeriod struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type fundsStatus struct {
	BalanceUSD    float64 `json:"balance_usd"`
	SpentUSD      float64 `json:"spent_usd"`
	DailySpendUSD float64 `json:"daily_spend_usd"`
	RunsOutOn     *string `json:"runs_out_on"`
	// Low, LowThresholdUSD and AutoReload pass on the server's low balance rule, the one the billing page uses.
	Low             *bool    `json:"low,omitempty"`
	LowThresholdUSD *float64 `json:"low_threshold_usd,omitempty"`
	AutoReload      *bool    `json:"auto_reload,omitempty"`
}

type meterStatus struct {
	TotalUsed      int64    `json:"total_used"`
	GrantTotal     int64    `json:"grant_total"`
	GrantUsed      int64    `json:"grant_used"`
	GrantRemaining int64    `json:"grant_remaining"`
	GrantRunsOutOn *string  `json:"grant_runs_out_on"`
	BalanceUsed    int64    `json:"balance_used"`
	BalanceCostUSD float64  `json:"balance_cost_usd"`
	RateUSD        *float64 `json:"rate_usd"`
}

type limitStatus struct {
	Limit       string `json:"limit"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Workspace   string `json:"workspace,omitempty"`
	Used        *int   `json:"used"`
	Allowed     *int   `json:"allowed"`
	Zone        string `json:"zone,omitempty"`
	Error       string `json:"error,omitempty"`
	// limitMessage is the server's own wording for reaching this limit.
	limitMessage string
}

type billingWarning struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Meter       string `json:"meter,omitempty"`
	Limit       string `json:"limit,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
}

type workspaceRef struct {
	ID   json.Number `json:"id"`
	Name string      `json:"name"`
}

func runBillingStatus(cmd *cobra.Command, args []string) error {
	c := clientFromCmd(cmd)
	if c == nil {
		return errNoClient(cmd)
	}

	if GetDryRun(cmd) {
		urls := []string{"/v1/accounts/current"}
		for _, p := range billingStatusAccountPaths {
			urls = append(urls, "/v1/accounts/{account_id}"+p)
		}
		urls = append(urls, "/v1/environments/{environment_id}/settings/workspace")
		for i := range urls {
			urls[i] = c.BaseURL() + urls[i]
		}
		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"dry_run": true,
			"method":  "GET",
			"urls":    urls,
		})
	}

	ctx := cmd.Context()
	get := func(path string, into any) error {
		raw, err := c.Do(ctx, "GET", path, nil, nil)
		if err != nil {
			return handleBillingStatusError(err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			output.PrintError(output.CodeGeneralError, "failed to parse the response from "+path, nil)
			return err
		}
		return nil
	}

	var current struct {
		Account billingAccount `json:"account"`
		// The workspaces this login can see, which for an admin is all of them.
		Environments []workspaceRef `json:"environments"`
	}
	if err := get("/v1/accounts/current", &current); err != nil {
		return err
	}
	account := current.Account
	if account.BillingVendor != flexBillingVendor {
		err := fmt.Errorf("billing status is only available on the Flex plan")
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"hint": "This account isn't on Flex, so it has no balance or free grants. Its plan is under Settings → Billing in Customer.io.",
		})
		return err
	}
	accountID := account.ID.String()
	if err := validate.ValidateResourceID(accountID); err != nil {
		output.PrintError(output.CodeGeneralError, "the account read returned an invalid account id", nil)
		return err
	}
	accountPath := "/v1/accounts/" + url.PathEscape(accountID)

	var usage walletUsage
	if err := get(accountPath+"/billing/wallet/usage", &usage); err != nil {
		return err
	}
	var rates struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := get(accountPath+"/billing/wallet/rates", &rates); err != nil {
		return err
	}
	var accountUsage struct {
		AccountUsage struct {
			EnvironmentUsages []struct {
				EnvironmentID       json.Number `json:"environment_id"`
				ObjectTypesTotal    int         `json:"object_types_total"`
				ObjectTypesAllotted int         `json:"object_types_allotted"`
			} `json:"environment_usages"`
		} `json:"account_usage"`
	}
	if err := get(accountPath+"/usage_v2", &accountUsage); err != nil {
		return err
	}

	objectTypesLimit := account.GatedFeatures["object_types"].Limit
	objectTypes := map[string]limitStatus{}
	for _, u := range accountUsage.AccountUsage.EnvironmentUsages {
		allowed := objectTypesLimit
		if allowed <= 0 {
			allowed = u.ObjectTypesAllotted
		}
		objectTypes[u.EnvironmentID.String()] = limitStatus{Used: intPtr(u.ObjectTypesTotal), Allowed: positiveLimit(allowed)}
	}

	limits := []limitStatus{{
		Limit:   "workspaces",
		Used:    intPtr(len(current.Environments)),
		Allowed: positiveLimit(account.GatedFeatures["workspaces"].Limit),
	}}
	if s := usage.Storage; s != nil {
		limits = append(limits, limitStatus{Limit: storedProfilesLimit, Used: intPtr(s.Stored), Allowed: s.Limit, Zone: s.Zone})
	}
	for _, env := range current.Environments {
		envID := env.ID.String()
		if err := validate.ValidateResourceID(envID); err != nil {
			output.PrintError(output.CodeGeneralError, "the workspace list returned an invalid workspace id", nil)
			return err
		}
		objects, ok := objectTypes[envID]
		if !ok {
			objects = limitStatus{Used: intPtr(0), Allowed: positiveLimit(objectTypesLimit)}
		}
		objects.Limit, objects.WorkspaceID, objects.Workspace = "object_types", envID, env.Name

		segments := limitStatus{Limit: "data_driven_segments", WorkspaceID: envID, Workspace: env.Name}
		path := "/v1/environments/" + url.PathEscape(envID) + "/settings/workspace"
		raw, err := c.Do(ctx, "GET", path, nil, nil)
		var apiErr *client.APIError
		switch {
		case client.IsAccountAccessLocked(err):
			return handleBillingStatusError(err)
		case errors.As(err, &apiErr):
			// One workspace the login can't read shouldn't cost the rest of
			// the report, so its segment limit is left unknown.
			segments.Error = workspaceSettingsError(apiErr.StatusCode)
			printWarning(cmd, "LIMIT_UNREADABLE", fmt.Sprintf("Workspace %q's data-driven segment limit is missing from limits: %s.", env.Name, segments.Error))
		case err != nil:
			return handleBillingStatusError(err)
		default:
			var settings struct {
				Settings struct {
					DataDrivenSegmentsUsed         int    `json:"data_driven_segments_used"`
					DataDrivenSegmentsAllotted     int    `json:"data_driven_segments_allotted"`
					DataDrivenSegmentsLimitMessage string `json:"data_driven_segments_limit_message"`
				} `json:"settings"`
			}
			if err := json.Unmarshal(raw, &settings); err != nil {
				output.PrintError(output.CodeGeneralError, "failed to parse the response from "+path, nil)
				return err
			}
			segments.Used = intPtr(settings.Settings.DataDrivenSegmentsUsed)
			segments.Allowed = positiveLimit(settings.Settings.DataDrivenSegmentsAllotted)
			segments.limitMessage = strings.TrimSpace(settings.Settings.DataDrivenSegmentsLimitMessage)
		}
		limits = append(limits, objects, segments)
	}

	period, funds, meters, warnings, err := forecastWallet(time.Now(), usage, rates.Rates)
	if err != nil {
		output.PrintError(output.CodeGeneralError, err.Error(), nil)
		return err
	}
	if usage.Balance.Remaining <= 0 {
		if hint := unapprovedCreditsHint(account.VerificationState); hint != "" {
			for i := range warnings {
				if warnings[i].Code == "FUNDS_LOW" {
					warnings[i].Message = noCreditsLeft + hint
				}
			}
		}
	}
	status := billingStatus{
		Period:   period,
		Funds:    funds,
		Meters:   meters,
		Limits:   limits,
		Warnings: append(append([]billingWarning{}, warnings...), limitWarnings(limits)...),
	}
	data, _ := json.Marshal(status)
	return output.FprintProcess(cmd.OutOrStdout(), data, GetJQFlag(cmd), GetRawFlag(cmd))
}

// billingStatusAccountPaths are the account reads after /v1/accounts/current,
// in the order the command makes them.
var billingStatusAccountPaths = []string{
	"/billing/wallet/usage",
	"/billing/wallet/rates",
	"/usage_v2",
}

// handleBillingStatusError passes on the wallet's reason for refusing a read,
// such as an account that isn't on the Flex plan, and says plainly when the
// login can't read billing.
func handleBillingStatusError(err error) error {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && !client.IsAccountAccessLocked(err) {
		switch apiErr.StatusCode {
		case http.StatusForbidden:
			msg := "this login can't read this account's billing and usage"
			output.PrintError(output.CodeAuthzError, msg, map[string]any{
				"status_code": apiErr.StatusCode,
				"hint":        "Ask an account admin for access to billing, or sign in as someone who has it.",
			})
			return errors.New(msg)
		case http.StatusBadRequest:
			if _, detail := apiErrorDetail(apiErr.Body); detail != "" {
				output.PrintError(output.CodeValidationError, detail, map[string]any{
					"status_code": apiErr.StatusCode,
				})
				return errors.New(detail)
			}
		}
	}
	return handleAPIError(err)
}

// forecastWallet projects this period's usage forward at its average daily
// rate. Funds drain at the balance's daily spend, and each meter whose grant
// runs out adds the rate its grant was covering from that day on.
func forecastWallet(now time.Time, usage walletUsage, rates map[string]float64) (billingPeriod, fundsStatus, map[string]meterStatus, []billingWarning, error) {
	period := billingPeriod{Start: usage.Start, End: usage.End}
	start, err := time.Parse(time.DateOnly, usage.Start)
	if err != nil {
		return period, fundsStatus{}, nil, nil, fmt.Errorf("the wallet usage read returned an invalid period start %q", usage.Start)
	}
	lastDay, err := time.Parse(time.DateOnly, usage.End)
	if err != nil {
		return period, fundsStatus{}, nil, nil, fmt.Errorf("the wallet usage read returned an invalid period end %q", usage.End)
	}
	now = now.UTC()
	periodEnd := lastDay.Add(24 * time.Hour)
	// A few hours into a period are too few to extrapolate from.
	elapsed := max(now.Sub(start).Hours()/24, 1)
	daysLeft := max(periodEnd.Sub(now).Hours()/24, 0)
	at := func(days float64) time.Time { return now.Add(time.Duration(days * 24 * float64(time.Hour))) }

	type rollover struct{ day, perDay float64 }
	dailySpend := usage.Balance.Used / elapsed
	var later []rollover
	var warnings []billingWarning
	meters := make(map[string]meterStatus, len(usage.Meters))

	names := make([]string, 0, len(usage.Meters))
	for name := range usage.Meters {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		m := usage.Meters[name]
		status := meterStatus{
			TotalUsed:      m.TotalUsed,
			GrantTotal:     m.GrantTotal,
			GrantUsed:      m.GrantUsed,
			GrantRemaining: m.GrantRemaining,
			BalanceUsed:    m.BalanceUsed,
			BalanceCostUSD: roundCents(m.BalanceCost),
		}
		rate, priced := rates[name]
		if priced {
			status.RateUSD = &rate
		}

		grantPerDay := float64(m.GrantUsed) / elapsed
		if m.GrantTotal > 0 && grantPerDay > 0 {
			day := max(float64(m.GrantRemaining)/grantPerDay, 0)
			if day < daysLeft {
				runsOut := at(day)
				status.GrantRunsOutOn = dateOf(runsOut)
				// A used-up grant's usage is already in the funds forecast, so
				// only agent usage, which stops instead, still warns about it.
				if day > 0 || name == agentUsageMeter {
					warnings = append(warnings, grantWarning(name, day == 0, runsOut, lastDay))
				}
				if name != agentUsageMeter && priced {
					if day == 0 {
						dailySpend += grantPerDay * rate
					} else {
						later = append(later, rollover{day, grantPerDay * rate})
					}
				}
			}
		}
		meters[name] = status
	}

	funds := fundsStatus{
		BalanceUSD:      roundCents(usage.Balance.Remaining),
		SpentUSD:        roundCents(usage.Balance.Used),
		DailySpendUSD:   roundCents(dailySpend),
		Low:             usage.Balance.Low,
		LowThresholdUSD: usage.Balance.LowThreshold,
		AutoReload:      usage.Balance.AutoTopUp,
	}
	var fundsWarning *billingWarning
	if usage.Balance.Remaining <= 0 {
		funds.RunsOutOn = dateOf(now)
		fundsWarning = &billingWarning{
			Code:    "FUNDS_LOW",
			Message: noCreditsLeft + " Run 'cio billing buy-credits' to buy credits." + emptyReloadHint(funds),
		}
	} else {
		slices.SortFunc(later, func(a, b rollover) int { return cmp.Compare(a.day, b.day) })
		later = append(later, rollover{day: daysLeft})
		balance, day, rate := usage.Balance.Remaining, 0.0, dailySpend
		for _, next := range later {
			if rate > 0 && day+balance/rate < next.day {
				runsOut := at(day + balance/rate)
				funds.RunsOutOn = dateOf(runsOut)
				fundsWarning = &billingWarning{
					Code: "FUNDS_LOW",
					Message: fmt.Sprintf("Credits run out around %s at the current rate, before the period ends %s. Run 'cio billing buy-credits' to buy credits.",
						runsOut.Format("Jan 2"), lastDay.Format("Jan 2")) + forecastReloadHint(funds),
				}
				break
			}
			balance -= rate * (next.day - day)
			day, rate = next.day, rate+next.perDay
		}
	}
	// The low balance warning stands apart from the forecast: a balance can be low while funds last the period, and
	// running out fast while still above the threshold. An empty wallet already has the no-funds warning.
	var lowWarning *billingWarning
	if funds.Low != nil && *funds.Low && usage.Balance.Remaining > 0 {
		lowWarning = lowBalanceWarning(funds)
	}
	var first []billingWarning
	for _, w := range []*billingWarning{fundsWarning, lowWarning} {
		if w != nil {
			first = append(first, *w)
		}
	}
	return period, funds, meters, append(first, warnings...), nil
}

// lowBalanceWarning is the BALANCE_LOW warning for a balance the server reports at or below its low threshold.
func lowBalanceWarning(funds fundsStatus) *billingWarning {
	msg := "The balance is low."
	if funds.LowThresholdUSD != nil {
		msg = fmt.Sprintf("The balance is at or below the $%.2f low-balance threshold.", *funds.LowThresholdUSD)
	}
	switch {
	case funds.AutoReload == nil:
		// Without billing access the server doesn't say whether auto-reload is on, so don't suggest turning it on.
		msg += " Run 'cio billing buy-credits' to buy credits."
	case *funds.AutoReload:
		// The server flags the balance low only once it's at the threshold, so auto-reload hasn't refilled it yet.
		msg += " Auto-reload is on but hasn't refilled the wallet yet. Check the payment method and the auto-reload monthly cap in Billing, or run 'cio billing buy-credits' to buy credits."
	default:
		msg += " Run 'cio billing buy-credits' to buy credits, and turn on auto-reload in Billing so the wallet refills before it runs out."
	}
	return &billingWarning{Code: "BALANCE_LOW", Message: msg}
}

// noCreditsLeft starts the FUNDS_LOW message for an empty wallet.
const noCreditsLeft = "No credits left. New active profiles beyond the free grant are dropped, and metered sends may fail."

// unapprovedCreditsHint ends the no-funds message for an account the server won't sell credits to, and is empty for
// an approved one. The server refuses to turn on auto-reload for these accounts too.
func unapprovedCreditsHint(verificationState string) string {
	switch verificationState {
	case "approved":
		return ""
	case "rejected":
		return " This account wasn't approved, so it can't buy credits. Contact Customer.io support."
	default:
		return " This account can buy credits once Customer.io approves it."
	}
}

// emptyReloadHint ends the no-funds message with the auto-reload state, when the server reports it. An empty wallet
// with auto-reload on means a refill didn't happen.
func emptyReloadHint(funds fundsStatus) string {
	switch {
	case funds.AutoReload == nil:
		return ""
	case *funds.AutoReload:
		return " Auto-reload is on but hasn't refilled the wallet, so check the payment method and the auto-reload monthly cap in Billing."
	default:
		return " Turn on auto-reload in Billing so the wallet refills before it runs out."
	}
}

// forecastReloadHint ends the run-out forecast with the auto-reload state, when the server reports it. The forecast
// says nothing about whether the balance is low yet, so it never suggests a refill has failed. A low balance gets no
// hint here: BALANCE_LOW, which follows, says why auto-reload hasn't refilled it.
func forecastReloadHint(funds fundsStatus) string {
	switch {
	case funds.AutoReload == nil, funds.Low != nil && *funds.Low:
		return ""
	case *funds.AutoReload:
		return " Auto-reload is on, so it refills the wallet when the balance falls to its threshold."
	default:
		return " Turn on auto-reload in Billing so the wallet refills before it runs out."
	}
}

// meterLabels names meters whose display name isn't their key with spaces.
var meterLabels = map[string]string{
	"ai_credits": "LLM Run Credits",
}

func grantWarning(meter string, usedUp bool, runsOut, lastDay time.Time) billingWarning {
	label, ok := meterLabels[meter]
	if !ok {
		label = strings.ReplaceAll(meter, "_", " ")
	}
	var msg string
	switch {
	case meter == "ai_credits":
		msg = fmt.Sprintf("The free %s grant runs out around %s, before the period ends %s. After that, LLM runs are paid for from credits.",
			label, runsOut.Format("Jan 2"), lastDay.Format("Jan 2"))
	case meter == agentUsageMeter && usedUp:
		msg = fmt.Sprintf("The free %s grant is used up, and %s can't be paid for from credits. Run 'cio billing agent-reset' to buy a reset.", label, label)
	case meter == agentUsageMeter:
		msg = fmt.Sprintf("The free %s grant runs out around %s, before the period ends %s. %s can't be paid for from credits, so it stops then. Run 'cio billing agent-reset' to buy a reset.",
			label, runsOut.Format("Jan 2"), lastDay.Format("Jan 2"), capitalize(label))
	default:
		msg = fmt.Sprintf("The free %s grant runs out around %s, before the period ends %s. After that, %s are paid for from credits.",
			label, runsOut.Format("Jan 2"), lastDay.Format("Jan 2"), label)
	}
	return billingWarning{Code: "GRANT_LOW", Message: msg, Meter: meter}
}

// limitWarnings flags each limit that is reached, or one below. Workspaces
// only warn once reached: every account has at least one, so with a limit of
// two the near warning would never go away.
func limitWarnings(limits []limitStatus) []billingWarning {
	var warnings []billingWarning
	for _, l := range limits {
		if l.Limit == storedProfilesLimit {
			if w := storageWarning(l); w != nil {
				warnings = append(warnings, *w)
			}
			continue
		}
		if l.Allowed == nil || l.Used == nil {
			continue
		}
		used, allowed := *l.Used, *l.Allowed
		var code string
		switch {
		case used >= allowed:
			code = "LIMIT_REACHED"
		case used == allowed-1 && l.Limit != "workspaces":
			code = "LIMIT_NEAR"
		default:
			continue
		}

		msg := l.limitMessage
		if code != "LIMIT_REACHED" || msg == "" {
			switch l.Limit {
			case "workspaces":
				msg = fmt.Sprintf("This account uses %d of its %d workspaces.", used, allowed)
			case "object_types":
				msg = fmt.Sprintf("Workspace %q uses %d of its %d custom object types.", l.Workspace, used, allowed)
			default:
				msg = fmt.Sprintf("Workspace %q uses %d of its %d data-driven segments.", l.Workspace, used, allowed)
			}
		}
		warnings = append(warnings, billingWarning{Code: code, Message: msg, Limit: l.Limit, WorkspaceID: l.WorkspaceID})
	}
	return warnings
}

// storageWarning follows the wallet's zone rather than comparing used with
// allowed: past the limit, new people and objects are still stored until the
// zone is hard. It never states the count at which creates are refused.
func storageWarning(l limitStatus) *billingWarning {
	stored := *l.Used
	var code, msg string
	switch {
	case l.Zone == storageZoneHard:
		code = "LIMIT_REACHED"
		msg = fmt.Sprintf("This account is out of storage: it stores %d people and objects, and new ones are refused. Add storage with the Stored Profiles & Objects add-on, or delete people or objects to make room.", stored)
	case l.Zone == storageZoneSoft && l.Allowed != nil:
		code = "LIMIT_NEAR"
		msg = fmt.Sprintf("This account stores %d people and objects, past its limit of %d. New ones are still stored for now. Add storage with the Stored Profiles & Objects add-on before they're refused.", stored, *l.Allowed)
	case l.Zone == storageZoneSoft:
		code = "LIMIT_NEAR"
		msg = fmt.Sprintf("This account stores %d people and objects, past its storage limit. New ones are still stored for now. Add storage with the Stored Profiles & Objects add-on before they're refused.", stored)
	case l.Allowed != nil && float64(stored) >= storageNearShare*float64(*l.Allowed):
		code = "LIMIT_NEAR"
		msg = fmt.Sprintf("This account stores %d of its %d people and objects. Add storage with the Stored Profiles & Objects add-on before new ones are refused.", stored, *l.Allowed)
	default:
		return nil
	}
	return &billingWarning{Code: code, Message: msg, Limit: storedProfilesLimit}
}

// workspaceSettingsError says why a workspace's settings couldn't be read.
func workspaceSettingsError(status int) string {
	if status == http.StatusForbidden {
		return "this login can't read this workspace's settings"
	}
	return fmt.Sprintf("reading this workspace's settings failed with status %d", status)
}

func intPtr(n int) *int {
	return &n
}

// positiveLimit reads a limit of 0 as no limit.
func positiveLimit(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

func dateOf(t time.Time) *string {
	s := t.UTC().Format(time.DateOnly)
	return &s
}

func roundCents(usd float64) float64 {
	return math.Round(usd*100) / 100
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
