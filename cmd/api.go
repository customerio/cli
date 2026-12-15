package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/customerio/cli/internal/client"
	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/routes"
	"github.com/customerio/cli/internal/runreport"
	"github.com/customerio/cli/internal/validate"
	"github.com/spf13/cobra"
)

var pathParamRegex = regexp.MustCompile(`\{(\w+)\}`)

var apiCmd = &cobra.Command{
	Use:   "api <path>",
	Short: "Make an authenticated Customer.io API request",
	Long: `Make an authenticated HTTP request to Customer.io APIs.

The path argument is an API endpoint, e.g. /v1/environments/{environment_id}/campaigns.
Placeholders like {environment_id} are substituted from --params. A query string in
the path (?limit=10, with the path quoted for the shell) is read like --params. Pass an ID
taken from data through a placeholder: pasted into the path, a ? in the ID would start
the query. The HTTP method
defaults to GET (or POST if --json or --file is provided); override with -X/--method.

Endpoints that take a file accept it through --file, which sends the request as
multipart/form-data. --json then supplies the request's other form fields instead
of a JSON body. Large uploads can outrun the default 30s budget; raise it with
--timeout.

All standard flags work: --jq, --dry-run, --page-all, --page, --limit.

Use 'cio schema' to discover endpoints and their parameters.

Examples:
  cio api /v1/environments/{environment_id}/campaigns --params '{"environment_id": "456"}'
  cio api /v1/environments/{environment_id}/campaigns/{campaign_id} --params '{"environment_id": "456", "campaign_id": "789"}'
  cio api '/v1/environments/{environment_id}/campaigns?limit=10&page=2' --params '{"environment_id": "456"}'
  cio api /v1/environments/{environment_id}/campaigns -X POST --params '{"environment_id": "456"}' --json '{"campaign": {"name": "Test"}}'
  cio api /v1/accounts/{account_id} --params '{"account_id": "123"}'
  cio api /v1/environments/{environment_id}/segments --params '{"environment_id": "456"}' --dry-run
  cio api /v1/environments/{environment_id}/knowledge_source_library/upload --params '{"environment_id": "456"}' --file @runbook.md --json '{"name": "Ops runbook"}' --timeout 120s`,
	Args: cobra.ExactArgs(1),
	RunE: runAPI,
}

func init() {
	apiCmd.Flags().StringP("method", "X", "", "HTTP method (default: GET, or POST if --json or --file is provided)")
	apiCmd.Flags().StringArray("file", nil, "Send the request as multipart/form-data with a file part: --file @path, or --file field=@path to name the part (repeatable). --json then supplies the request's other form fields")
	apiCmd.Flags().Bool("no-preflight", false, "Send the request even if the path is absent from the API spec; it cannot make a missing endpoint exist")
	rootCmd.AddCommand(apiCmd)
}

func runAPI(cmd *cobra.Command, args []string) error {
	c := clientFromCmd(cmd)
	if c == nil {
		return errNoClient(cmd)
	}

	pathTemplate := args[0]
	if !strings.HasPrefix(pathTemplate, "/") {
		pathTemplate = "/" + pathTemplate
	}
	if strings.Contains(pathTemplate, "#") {
		err := fmt.Errorf("path must not contain a fragment (#)")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}
	// A query string written into the path is the same as passing it with --params.
	pathTemplate, inlineQuery, _ := strings.Cut(pathTemplate, "?")
	// A {placeholder} is only filled in the path; after the ? it would go out as the literal text.
	if pathParamRegex.MatchString(inlineQuery) {
		err := fmt.Errorf("the query string in the path has a {placeholder}, which is only filled in the path: write the value itself, or pass it with --params")
		runreport.Reason("invalid_params")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}
	if err := validate.ValidateInlineQuery(inlineQuery); err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	// Determine HTTP method.
	methodFlag, _ := cmd.Flags().GetString("method")
	jsonBody, err := GetJSONBody(cmd)
	if err != nil {
		return err
	}

	fileParts, err := GetFileParts(cmd)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	httpMethod := resolveMethod(methodFlag, jsonBody != nil || len(fileParts) > 0)
	runreport.Method(httpMethod)

	// Parse --params: separate path params from query params.
	paramsRaw, _ := cmd.Flags().GetStringArray("params")
	pathParams, queryParams, err := parseAPIParams(pathTemplate, append(paramsRaw, inlineQuery))
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	// Auto-fill account_id from stored credentials if not explicitly provided.
	// Skip when CIO_ACCESS_TOKEN is set — the JWT may belong to a different
	// service account / account than what was saved during login.
	if _, hasAccountID := extractPathParamNames(pathTemplate)["account_id"]; hasAccountID {
		if pathParams["account_id"] == "" && client.ResolveAccessToken() == "" {
			if creds, err := client.ReadCredentials(); err == nil && creds.AccountID != "" {
				if err := validate.ValidateResourceID(creds.AccountID); err != nil {
					valErr := fmt.Errorf("stored account_id %q is invalid; please re-run 'cio auth login' or provide account_id via --params: %w", creds.AccountID, err)
					output.PrintError(output.CodeValidationError, valErr.Error(), nil)
					return valErr
				}
				pathParams["account_id"] = creds.AccountID
			}
		}
	}

	// Resolve path template: {id} → actual value.
	resolvedPath, err := resolvePathTemplate(pathTemplate, pathParams)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	jq := GetJQFlag(cmd)

	// Ahead of the dry run: reporting "valid" for a combination the real run
	// rejects is worse than no check.
	if _, _, pageAllFlag := GetPaginationFlags(cmd); pageAllFlag && len(fileParts) > 0 {
		err := fmt.Errorf("--page-all cannot be combined with --file")
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	if err := preflightPath(cmd, c, httpMethod, resolvedPath); err != nil {
		return err
	}

	// Dry run.
	if GetDryRun(cmd) {
		apiURL, _ := cmd.Flags().GetString("api-url")
		if apiURL == "" {
			apiURL = c.BaseURL()
		}
		contentType := "application/json"
		if len(fileParts) > 0 {
			contentType = "multipart/form-data"
		}
		dryRun := map[string]any{
			"dry_run": true,
			"method":  httpMethod,
			"url":     apiURL + resolvedPath,
			"headers": map[string]string{
				"Authorization": "Bearer [REDACTED]",
				"Content-Type":  contentType,
			},
			"validation": map[string]any{
				"valid":  true,
				"errors": []string{},
			},
		}
		if len(queryParams) > 0 {
			dryRun["params"] = queryParams
		}
		if len(fileParts) > 0 {
			// Names and sizes only — a dry run must not spill file contents.
			dryRun["files"] = filePartsSummary(fileParts)
			fields, err := formFieldsFromJSON(jsonBody)
			if err != nil {
				output.PrintError(output.CodeValidationError, err.Error(), nil)
				return err
			}
			if len(fields) > 0 {
				dryRun["fields"] = fields
			}
		} else if jsonBody != nil {
			dryRun["body"] = json.RawMessage(jsonBody)
		}
		return output.FprintJSON(cmd.OutOrStdout(), dryRun)
	}

	// Merge query params with pagination flags.
	page, limit, pageAll := GetPaginationFlags(cmd)
	if queryParams == nil {
		queryParams = make(map[string]string)
	}
	if page > 0 {
		queryParams["page"] = fmt.Sprintf("%d", page)
	}
	if limit > 0 {
		queryParams["limit"] = fmt.Sprintf("%d", limit)
	}

	if pageAll {
		return doPageAll(cmd, c, resolvedPath, queryParams, page, limit)
	}

	body, err := requestBody(jsonBody, fileParts)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), nil)
		return err
	}

	result, err := c.DoWithBody(cmd.Context(), httpMethod, resolvedPath, queryParams, body)
	if err != nil {
		if !client.IsReadOnlyMethod(httpMethod) {
			return handleWriteError(cmd, httpMethod, err)
		}
		return handleAPIError(err)
	}

	if !client.IsReadOnlyMethod(httpMethod) {
		return printWriteResult(cmd, httpMethod, result, jq)
	}
	warnMissingJQPaths(cmd, result, jq)
	return output.FprintProcess(cmd.OutOrStdout(), result, jq, GetRawFlag(cmd))
}

func requestBody(jsonBody json.RawMessage, fileParts []client.FilePart) (*client.Body, error) {
	if len(fileParts) == 0 {
		if jsonBody == nil {
			return nil, nil
		}
		return &client.Body{ContentType: "application/json", Bytes: jsonBody}, nil
	}
	fields, err := formFieldsFromJSON(jsonBody)
	if err != nil {
		return nil, err
	}
	return client.NewMultipartBody(fileParts, fields)
}

// preflightSpecFetchBudget bounds everything the path check does over the
// network when it finds the cache cold: the token exchange, if the caller's
// credential needs one, and the one spec download. The spec is ~2.7MB and
// normally arrives well inside this; a branch that does not finish in time is
// a sign of a slow or stalled host, and the check gives up rather than hold
// the caller's request behind it.
const preflightSpecFetchBudget = 5 * time.Second

// preflightRevalidateAfter is the cache age past which a refusal revalidates first.
const preflightRevalidateAfter = 10 * time.Minute

// preflightPath rejects a path the API spec does not describe, before the
// request is sent.
//
// An unknown path on the API host does not answer 404: the web app's catch-all
// serves it a 200 and an HTML page. A mistyped or invented path therefore comes
// back looking like an ambiguous empty result rather than a mistake, which
// invites trying more variants of it. Failing here instead names the problem
// and points at `cio schema`, and costs no request.
//
// It is a gate, not a lookup: an error means the request must not be sent, and
// nil means let it through. Callers get nil both when the path matches a route
// and when the check cannot be trusted to judge it — no spec available, or a
// path outside the trees the spec documents. The API stays the authority on
// what exists; this only catches paths already known to be absent.
func preflightPath(cmd *cobra.Command, c *client.Client, httpMethod, resolvedPath string) error {
	if skip, _ := cmd.Flags().GetBool("no-preflight"); skip {
		return nil
	}

	// Read what the cache already holds first: no lock, no network, ~25ms.
	idx, err := routes.LoadPathIndexFromCache(specCacheOptions(c))
	if err != nil {
		// Cold cache. Fetch the spec once so the check can exist at all — a
		// session that never runs `cio schema` would otherwise never be
		// checked.
		if idx = fetchPathIndex(cmd, c, false); idx == nil {
			return nil
		}
	} else if !pathAllowed(idx, httpMethod, resolvedPath) &&
		time.Since(idx.FetchedAt()) >= preflightRevalidateAfter {
		// The spec may predate the route, so revalidate before refusing.
		if fresh := fetchPathIndex(cmd, c, true); fresh != nil {
			idx = fresh
		} else if cached, err := routes.LoadPathIndexFromCache(specCacheOptions(c)); err == nil {
			// A failed refresh may still have written one of the specs.
			idx = cached
		}
	}

	if template, matched := idx.Lookup(httpMethod, resolvedPath); matched {
		runreport.MatchedRoute(template)
		return nil
	}
	if !idx.Covers(resolvedPath) {
		return nil
	}

	template, how, misroute := knownMisroute(idx, httpMethod, resolvedPath)
	if template != "" {
		err := fmt.Errorf(
			"%s %s is not an endpoint in the API spec, so the request was not sent; %s",
			httpMethod, resolvedPath, how)
		runreport.RejectRoute("not_in_spec")
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"method":            httpMethod,
			"path":              resolvedPath,
			"closest_endpoints": []string{"GET " + template},
		})
		return err
	}

	// The shape exists but not for this verb — a different mistake, and one
	// the caller fixes by changing -X rather than the path. Not for a known
	// misroute: its other verb is a write, not the read that was meant.
	if allowed := idx.MethodsFor(resolvedPath); len(allowed) > 0 && !misroute {
		runreport.RejectRoute("wrong_method")
		// Name the fix, not just the verb: the method is usually implicit here
		// (GET unless a body was passed), so the caller needs to be told to
		// set it rather than left to infer that from the list.
		fix := fmt.Sprintf("the path accepts %s", strings.Join(allowed, ", "))
		if len(allowed) == 1 {
			fix = fmt.Sprintf("retry with -X %s", allowed[0])
		}
		err := fmt.Errorf(
			"%s is not allowed on %s (%s); request not sent",
			httpMethod, resolvedPath, fix)
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
			"method":          httpMethod,
			"path":            resolvedPath,
			"allowed_methods": allowed,
			"skip_check_flag": "--no-preflight",
		})
		return err
	}

	const maxClosest = 5
	suggestions := idx.Suggest(resolvedPath, maxClosest)
	hint := "run 'cio schema' to list resources"
	// Suggest ranks by shared leading segments, so an unknown resource still
	// gets a neighbour from under the same scope — a different resource.
	if requested := routes.ResourceFor(resolvedPath); requested != "" {
		for _, s := range suggestions {
			if s.Resource == requested {
				hint = fmt.Sprintf("run 'cio schema %s' to list that resource's endpoints", requested)
				break
			}
		}
	}
	// Suggest only offers siblings of a nested miss, while a nested read
	// usually belongs at the resource's own route or in its parent read. A
	// write gets none: the rooted write would act on the whole resource.
	var rooted, parent *routes.Suggestion
	if httpMethod == "GET" {
		rooted, parent = idx.NestedAlternatives(resolvedPath)
	}
	var alternatives []routes.Suggestion
	var tries []string
	if rooted != nil {
		alternatives = append(alternatives, *rooted)
		tries = append(tries, rooted.String())
	}
	if parent != nil {
		alternatives = append(alternatives, *parent)
		requestedSegs := strings.Split(strings.Trim(resolvedPath, "/"), "/")
		child := requestedSegs[len(strings.Split(strings.Trim(parent.Path, "/"), "/"))]
		tries = append(tries, fmt.Sprintf("the parent %s, which may already include %s", parent, child))
	}
	if len(tries) > 0 {
		hint = "try " + strings.Join(tries, " or ") + "; " + hint
	}
	// The spec omits a few real endpoints, and for those `cio schema` cannot
	// list what it does not describe — so the way past a wrong rejection has to
	// be in the message, not only in the details below.
	hint += ". --no-preflight resends without this check, but it cannot make a missing endpoint exist: " +
		"an unknown path returns the app's HTML page rather than JSON, so reserve it for an endpoint you know the spec omits"

	closest := make([]string, 0, maxClosest)
	for _, s := range append(alternatives, suggestions...) {
		if len(closest) == maxClosest {
			break
		}
		if slices.Contains(closest, s.String()) {
			continue
		}
		closest = append(closest, s.String())
	}

	err = fmt.Errorf(
		"%s %s is not an endpoint in the API spec, so the request was not sent; %s",
		httpMethod, resolvedPath, hint)
	runreport.RejectRoute("not_in_spec")
	output.PrintError(output.CodeValidationError, err.Error(), map[string]any{
		"method":            httpMethod,
		"path":              resolvedPath,
		"closest_endpoints": closest,
		"skip_check_flag":   "--no-preflight",
	})
	return err
}

// misroutes are nested reads that callers keep guessing whose data lives at an
// unrelated route, so neither Suggest nor NestedAlternatives can find it, and
// the generic "the parent may already include it" points the wrong way.
// GET .../segments/:id/members also exists as a PUT, which would otherwise draw
// "retry with -X PUT": a write that replaces the segment's members.
var misroutes = []struct {
	parent   string
	children []string
	// route is the real read under the same scope; {id} is the id from the path.
	route string
	// how says how to call route, given its template and the decoded id.
	how func(template, id string) string
}{
	{
		parent:   "customers",
		children: []string{"activities", "activity", "events", "messages", "deliveries", "logs"},
		route:    "logs",
		how: func(template, id string) string {
			return fmt.Sprintf(`a profile's events and messages are in the activity logs: GET %s with `+
				`--params %s for an external id or %s for a cio id, and "type" (such as "event") to narrow it`,
				template, shellQuote(jsonText(map[string]string{"customer_id": id})),
				shellQuote(jsonText(map[string]string{"internal_id": id})))
		},
	},
	{
		parent:   "customers",
		children: []string{"relationships", "objects"},
		route:    "relationships/objects/related_to/{id}",
		how: func(template, _ string) string {
			return fmt.Sprintf("a profile's related objects are GET %s, which takes the profile's cio id", template)
		},
	},
	{
		parent:   "segments",
		children: []string{"members", "customers", "people", "profiles"},
		route:    "customers",
		how: func(template, id string) string {
			var segmentID any = id
			if n, err := strconv.Atoi(id); err == nil {
				segmentID = n
			}
			filter := jsonText(map[string]any{"and": []any{map[string]any{"segment": map[string]any{"id": segmentID}}}})
			return fmt.Sprintf(`a segment's members are the profiles list filtered by the segment: GET %s with `+
				`--params '{"filters": "<base64>"}', where <base64> encodes %s; `+
				`run 'cio schema customers.list' for the filter parameter`, template, filter)
		},
	},
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// knownMisroute matches a GET against misroutes. matched reports a known
// misroute; template and how name the real route and how to call it, and are
// empty when the caller's spec lacks that route: the spec is filtered by plan,
// and a route the caller cannot use is no answer.
func knownMisroute(idx *routes.PathIndex, httpMethod, resolvedPath string) (template, how string, matched bool) {
	if httpMethod != "GET" {
		return "", "", false
	}
	segs := strings.Split(strings.Trim(resolvedPath, "/"), "/")
	n := len(segs)
	if n < 3 {
		return "", "", false
	}
	parent, id, child := segs[n-3], segs[n-2], segs[n-1]
	for _, m := range misroutes {
		if m.parent != parent || !slices.Contains(m.children, child) {
			continue
		}
		candidate := "/" + strings.Join(segs[:n-3], "/") + "/" + strings.ReplaceAll(m.route, "{id}", id)
		template, ok := idx.Lookup("GET", candidate)
		if !ok || !endsWithRoute(template, m.route) {
			return "", "", true
		}
		if decoded, err := url.PathUnescape(id); err == nil {
			id = decoded
		}
		return template, m.how(template, id), true
	}
	return "", "", false
}

// endsWithRoute reports whether template ends in route's literal segments.
// Lookup matches by shape, so under a deeper prefix a placeholder can stand
// in for the literal "logs" ("…/object_attributes/{type_id}/{attribute}").
func endsWithRoute(template, route string) bool {
	tmplSegs := strings.Split(strings.Trim(template, "/"), "/")
	routeSegs := strings.Split(route, "/")
	if len(tmplSegs) < len(routeSegs) {
		return false
	}
	tail := tmplSegs[len(tmplSegs)-len(routeSegs):]
	for i, seg := range routeSegs {
		if seg != "{id}" && tail[i] != seg {
			return false
		}
	}
	return true
}

// pathAllowed reports whether the route exists or lies outside the spec's scopes.
func pathAllowed(idx *routes.PathIndex, httpMethod, resolvedPath string) bool {
	if _, matched := idx.Lookup(httpMethod, resolvedPath); matched {
		return true
	}
	return !idx.Covers(resolvedPath)
}

// fetchPathIndex fetches and indexes the spec, or returns nil; force revalidates the cache.
//
// The fetch is bounded: the cache lock is tried, not waited for (another
// process downloading means we step aside), the download runs under a short
// deadline, no prose reaches stderr, and any of those failing means nil. The
// identity's token is used so what lands in the cache is the same plan-filtered
// spec `cio schema` would fetch, never an anonymous one that would mislead it
// later. One budget covers the whole fetch (the token exchange as well as the
// download), so a stalled token endpoint cannot hold the request any longer
// than a stalled spec host can.
func fetchPathIndex(cmd *cobra.Command, c *client.Client, force bool) *routes.PathIndex {
	ctx, cancel := context.WithTimeout(cmd.Context(), preflightSpecFetchBudget)
	defer cancel()
	opts := specLoadOptions(ctx, c)
	if c.ServiceAccountToken() != "" && opts.AccessToken == "" {
		// The token could not be exchanged, or not within the budget.
		// `cio schema` falls back to an anonymous fetch here; this check
		// must not: an anonymous spec is the wrong thing to judge a
		// plan-filtered identity against, and it would land in a partition
		// the identity's reads never look in.
		return nil
	}
	opts.ForceRefresh = force
	idx, err := routes.EnsurePathIndex(ctx, opts)
	if err != nil {
		return nil
	}
	return idx
}

// resolveMethod determines the HTTP method from the flag or defaults.
func resolveMethod(flag string, hasBody bool) string {
	if flag != "" {
		return strings.ToUpper(flag)
	}
	if hasBody {
		return "POST"
	}
	return "GET"
}

// extractPathParamNames returns the set of {placeholder} names from a path template.
func extractPathParamNames(pathTemplate string) map[string]bool {
	names := make(map[string]bool)
	for _, match := range pathParamRegex.FindAllStringSubmatch(pathTemplate, -1) {
		names[match[1]] = true
	}
	return names
}

// parseAPIParams separates path template params from query params.
// Path params are those matching {placeholder} in the path template.
// Each --params value is validated and merged through validate.MergeParams (JSON object or
// query-string sugar; keys must match [a-zA-Z0-9_]+ with an optional []
// suffix, values must not contain control characters, see
// MaxParamValueLength). Path params are validated as safe URL path segments;
// the API remains the source of truth for endpoint-specific ID semantics.
func parseAPIParams(pathTemplate string, paramsRaw []string) (pathParams, queryParams map[string]string, err error) {
	pathParams = make(map[string]string)
	queryParams = make(map[string]string)

	if len(paramsRaw) == 0 {
		return pathParams, queryParams, nil
	}

	params, err := validate.MergeParams(paramsRaw)
	if err != nil {
		return nil, nil, err
	}

	pathParamNames := extractPathParamNames(pathTemplate)
	for k, v := range params {
		if pathParamNames[k] {
			if err := validate.ValidatePathSegmentID(v); err != nil {
				return nil, nil, fmt.Errorf("path parameter %q: %w", k, err)
			}
			pathParams[k] = v
		} else {
			queryParams[k] = v
		}
	}

	return pathParams, queryParams, nil
}

// resolvePathTemplate substitutes {param} placeholders with actual values.
func resolvePathTemplate(pathTemplate string, pathParams map[string]string) (string, error) {
	path := pathTemplate
	for name, value := range pathParams {
		placeholder := "{" + name + "}"
		if !strings.Contains(path, placeholder) {
			return "", fmt.Errorf("unknown path parameter: %s", name)
		}
		path = strings.ReplaceAll(path, placeholder, url.PathEscape(value))
	}

	// Check for unresolved placeholders.
	if matches := pathParamRegex.FindAllStringSubmatch(path, -1); len(matches) > 0 {
		runreport.Reason("missing_path_param")
		var missing []string
		for _, m := range matches {
			missing = append(missing, m[1])
		}
		return "", fmt.Errorf("missing required path parameters: %s (pass via --params)", strings.Join(missing, ", "))
	}

	return path, nil
}

// listEndpoints returns a summary of all available API endpoints grouped by resource.
// Used by the schema command.
func listEndpoints(reg *routes.Registry) []map[string]any {
	var result []map[string]any
	for _, resource := range reg.Resources() {
		rs := reg.ByResource[resource]
		methods := make([]map[string]string, 0, len(rs))
		for _, r := range rs {
			methods = append(methods, map[string]string{
				"method":      r.Method,
				"http_method": r.HTTPMethod,
				"path":        r.Path,
				"summary":     r.Summary,
			})
		}
		result = append(result, map[string]any{
			"resource":  resource,
			"endpoints": methods,
			"count":     len(methods),
		})
	}
	return result
}
