package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// preflightSpec is a Journeys OpenAPI fixture with enough of the campaigns
// resource to exercise the pre-send path check: a collection with two verbs and
// a single-campaign read, plus an alphabetically earlier second resource the
// suggestion ranking would otherwise reach for.
func preflightSpec() string {
	return `{
		"openapi": "3.1.0",
		"info": {"title": "Test", "version": "1.0.0"},
		"paths": {
			"/v1/environments/{environment_id}/all_metrics": {
				"get": {"summary": "List metrics"}
			},
			"/v1/environments/{environment_id}/campaigns": {
				"get": {"summary": "List campaigns"},
				"post": {"summary": "Create campaign"}
			},
			"/v1/environments/{environment_id}/campaigns/{campaign_id}": {
				"get": {"summary": "Get campaign"}
			},
			"/v1/environments/{environment_id}/campaigns/{campaign_id}/duplicate": {
				"post": {"summary": "Duplicate campaign"}
			},
			"/v1/environments/{environment_id}/actions/{action_id}": {
				"get": {"summary": "Get action"},
				"delete": {"summary": "Delete action"}
			}
		}
	}`
}

// preflightServer serves the spec and echoes anything else, recording every
// path it was asked for — API paths so a test can assert a request never left
// the CLI, spec paths so a test can assert the check itself fetches nothing.
type preflightServer struct {
	*httptest.Server
	mu          sync.Mutex
	spec        string
	tokenStatus int
	apiPaths    []string
	specPaths   []string
}

// setSpec changes the published Journeys spec, as a deploy would.
func (p *preflightServer) setSpec(spec string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spec = spec
}

func (p *preflightServer) requested() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.apiPaths...)
}

func (p *preflightServer) specFetches() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.specPaths...)
}

func (p *preflightServer) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.apiPaths = nil
	p.specPaths = nil
}

// newPreflightServer starts the server without priming the spec cache, for
// tests that care about a cold cache.
func newPreflightServer(t *testing.T) *preflightServer {
	return newPreflightServerWithAPI(t, nil)
}

func newPreflightServerWithAPI(t *testing.T, api http.HandlerFunc) *preflightServer {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "sa_live_test123")
	t.Setenv("CIO_ACCESS_TOKEN", "")

	p := &preflightServer{spec: preflightSpec()}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/service_accounts/oauth/token":
			p.mu.Lock()
			status := p.tokenStatus
			p.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
			return
		case "/v1/openapi.json", "/cdp/api/openapi.json":
			p.mu.Lock()
			p.specPaths = append(p.specPaths, r.URL.Path)
			body := p.spec
			p.mu.Unlock()
			if r.URL.Path == "/cdp/api/openapi.json" {
				body = `{"openapi":"3.1.0","info":{"title":"CDP","version":"1.0.0"},"paths":{}}`
			}
			etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body)))
			w.Header().Set("Etag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return
		}

		p.mu.Lock()
		p.apiPaths = append(p.apiPaths, r.URL.Path)
		p.mu.Unlock()
		if api != nil {
			api(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(p.Close)
	return p
}

// setupPreflightTest primes the spec cache the way a session does — the check
// reads the cache and never downloads — then forgets the setup traffic.
func setupPreflightTest(t *testing.T) *preflightServer {
	t.Helper()
	p := newPreflightServer(t)
	if _, _, err := executeCommand("schema", "--api-url", p.URL); err != nil {
		t.Fatalf("priming the spec cache via schema: %v", err)
	}
	p.forget()
	return p
}

func TestAPIPreflight_BlocksUnknownSubPathWithoutSending(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL)
	if err == nil {
		t.Fatal("expected an invented sub-path to be rejected before sending")
	}
	if !strings.Contains(err.Error(), "is not an endpoint in the API spec") {
		t.Errorf("error should name the cause, got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "request was not sent") {
		t.Errorf("error should say the request was not sent, got: %s", err.Error())
	}
	// The prescription matters as much as the diagnosis: a caller that only
	// learns "that failed" tries a variant instead of reading the schema.
	if !strings.Contains(err.Error(), "cio schema campaigns") {
		t.Errorf("error should point at the resource's schema, got: %s", err.Error())
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}

// A nested guess is usually a resource that lives at its own route, or one the
// parent read already returns, so the error has to name both: the siblings
// Suggest ranks first never include them.
func TestAPIPreflight_NamesTheRealRouteForANestedGuess(t *testing.T) {
	server := setupPreflightTest(t)

	var err error
	stderr := captureStderr(t, func() {
		_, _, err = executeCommand("api", "/v1/environments/456/campaigns/48/actions/12",
			"--api-url", server.URL)
	})
	if err == nil {
		t.Fatal("expected a nested guess to be rejected before sending")
	}
	for _, want := range []string{
		"try GET /v1/environments/{environment_id}/actions/{action_id}",
		"the parent GET /v1/environments/{environment_id}/campaigns/{campaign_id}, which may already include actions",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should contain %q, got: %s", want, err.Error())
		}
	}

	var payload struct {
		Details struct {
			Closest []string `json:"closest_endpoints"`
		} `json:"details"`
	}
	if jsonErr := json.Unmarshal([]byte(stderr), &payload); jsonErr != nil {
		t.Fatalf("stderr should be a JSON error: %v\n%s", jsonErr, stderr)
	}
	closest := payload.Details.Closest
	if len(closest) < 2 ||
		closest[0] != "GET /v1/environments/{environment_id}/actions/{action_id}" ||
		closest[1] != "GET /v1/environments/{environment_id}/campaigns/{campaign_id}" {
		t.Errorf("closest_endpoints should lead with the real route and the parent, got %v", closest)
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}

// A nested write acts on a relation; pointing it at the rooted route would
// act on the whole resource instead.
func TestAPIPreflight_NeverOffersARootedWriteForANestedWrite(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions/12",
		"-X", "DELETE", "--api-url", server.URL)
	if err == nil {
		t.Fatal("expected a nested write guess to be rejected before sending")
	}
	if strings.Contains(err.Error(), "try ") {
		t.Errorf("a write must not be steered to another route, got: %s", err.Error())
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}

// Some nested reads hold data that lives at an unrelated route, where the
// generic "the parent may already include it" points the wrong way, and a GET
// of segment members would otherwise be told to retry as a membership write.
func TestAPIPreflight_NamesTheRealRouteForAKnownMisroute(t *testing.T) {
	server := newPreflightServer(t)
	server.setSpec(`{
		"openapi": "3.1.0",
		"info": {"title": "Test", "version": "1.0.0"},
		"paths": {
			"/v1/environments/{environment_id}/customers": {"get": {"summary": "List customers"}},
			"/v1/environments/{environment_id}/customers/{customer_id}": {"get": {"summary": "Get customer"}},
			"/v1/environments/{environment_id}/logs": {"get": {"summary": "List activity logs"}},
			"/v1/environments/{environment_id}/relationships/objects/related_to/{cio_id}": {"get": {"summary": "Related objects"}},
			"/v1/environments/{environment_id}/segments/{segment_id}": {"get": {"summary": "Get segment"}},
			"/v1/environments/{environment_id}/segments/{segment_id}/members": {"put": {"summary": "Update static segment membership"}}
		}
	}`)
	if _, _, err := executeCommand("schema", "--api-url", server.URL); err != nil {
		t.Fatalf("priming the spec cache via schema: %v", err)
	}
	server.forget()

	for path, want := range map[string]string{
		"/v1/environments/456/customers/abc/activities":      `GET /v1/environments/{environment_id}/logs with --params '{"customer_id":"abc"}'`,
		"/v1/environments/456/customers/abc/messages":        `GET /v1/environments/{environment_id}/logs with --params '{"customer_id":"abc"}'`,
		"/v1/environments/456/customers/caf%C3%A9%22/events": `--params '{"customer_id":"café\""}'`,
		"/v1/environments/456/customers/O%27Connor/events":   `--params '{"customer_id":"O'\''Connor"}'`,
		"/v1/environments/456/customers/abc/relationships":   "GET /v1/environments/{environment_id}/relationships/objects/related_to/{cio_id}",
		"/v1/environments/456/segments/61/members":           `GET /v1/environments/{environment_id}/customers with --params '{"filters": "<base64>"}', where <base64> encodes {"and":[{"segment":{"id":61}}]}`,
		"/v1/environments/456/segments/61/customers":         `GET /v1/environments/{environment_id}/customers with --params`,
	} {
		_, _, err := executeCommand("api", path, "--api-url", server.URL)
		if err == nil {
			t.Errorf("%s: expected a rejection before sending", path)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error should contain %q, got: %s", path, want, err.Error())
		}
		if strings.Contains(err.Error(), "-X PUT") {
			t.Errorf("%s: a read must not be steered to a write, got: %s", path, err.Error())
		}
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}

// The spec is filtered by plan, so a misroute's real route may be absent for
// this caller; naming it would send them to another refusal.
func TestAPIPreflight_KnownMisrouteNeedsTheRealRouteInTheSpec(t *testing.T) {
	server := newPreflightServer(t)
	server.setSpec(`{
		"openapi": "3.1.0",
		"info": {"title": "Test", "version": "1.0.0"},
		"paths": {
			"/v1/environments/{environment_id}/customers/{customer_id}": {"get": {"summary": "Get customer"}},
			"/v1/environments/{environment_id}/object_attributes/{type_id}/{attribute}": {"get": {"summary": "Get object attribute"}},
			"/v1/environments/{environment_id}/segments/{segment_id}/members": {"put": {"summary": "Update static segment membership"}}
		}
	}`)
	if _, _, err := executeCommand("schema", "--api-url", server.URL); err != nil {
		t.Fatalf("priming the spec cache via schema: %v", err)
	}

	for _, path := range []string{
		"/v1/environments/456/customers/abc/activities",
		"/v1/environments/456/segments/61/members",
		// A placeholder in a deeper template must not pass for the real route.
		"/v1/environments/456/object_attributes/1/customers/abc/events",
	} {
		_, _, err := executeCommand("api", path, "--api-url", server.URL)
		if err == nil {
			t.Fatalf("%s: expected a rejection before sending", path)
		}
		if strings.Contains(err.Error(), "activity logs") || strings.Contains(err.Error(), "customers with") {
			t.Errorf("%s: error should not name a route the spec lacks, got: %s", path, err.Error())
		}
		// Without the real read, the members PUT must still not be offered.
		if strings.Contains(err.Error(), "-X PUT") {
			t.Errorf("%s: a read must not be steered to a write, got: %s", path, err.Error())
		}
	}
}

func TestAPIPreflight_AllowsKnownPaths(t *testing.T) {
	server := setupPreflightTest(t)

	for _, path := range []string{
		"/v1/environments/456/campaigns",
		"/v1/environments/456/campaigns/48",
	} {
		if _, _, err := executeCommand("api", path, "--api-url", server.URL); err != nil {
			t.Fatalf("expected %s to be allowed, got: %v", path, err)
		}
	}

	if got := server.requested(); len(got) != 2 {
		t.Errorf("expected both requests to reach the API, got %v", got)
	}
}

// The template form must pass the check too: --params fills it in before the
// path is judged.
func TestAPIPreflight_AllowsTemplateFormWithParams(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := server.requested(); len(got) != 1 || got[0] != "/v1/environments/456/campaigns" {
		t.Errorf("expected the resolved path to be requested, got %v", got)
	}
}

func TestAPIPreflight_ReportsAllowedMethodsForWrongVerb(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns",
		"--api-url", server.URL,
		"-X", "DELETE")
	if err == nil {
		t.Fatal("expected DELETE on a GET/POST collection to be rejected")
	}
	if !strings.Contains(err.Error(), "DELETE is not allowed") {
		t.Errorf("error should name the rejected verb, got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "GET, POST") {
		t.Errorf("error should list the accepted verbs, got: %s", err.Error())
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}

// The method is usually implicit — GET unless a body is passed — so a route
// that exists for one other verb must name the flag that fixes the call.
func TestAPIPreflight_NamesTheMethodFlagForASingleAllowedVerb(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/duplicate",
		"--api-url", server.URL)
	if err == nil {
		t.Fatal("expected an implicit GET on a POST-only route to be rejected")
	}
	if !strings.Contains(err.Error(), "retry with -X POST") {
		t.Errorf("error should name the flag that fixes it, got: %s", err.Error())
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}

	// And with the method set, the same path goes through.
	if _, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/duplicate",
		"--api-url", server.URL, "-X", "post"); err != nil {
		t.Fatalf("expected -X post (case-insensitive) to be allowed, got: %v", err)
	}
	if got := server.requested(); len(got) != 1 {
		t.Errorf("expected the POST to reach the API, got %v", got)
	}
}

func TestAPIPreflight_NoPreflightFlagSendsAnyway(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL,
		"--no-preflight")
	if err != nil {
		t.Fatalf("--no-preflight should bypass the check, got: %v", err)
	}
	if got := server.requested(); len(got) != 1 || got[0] != "/v1/environments/456/campaigns/48/actions" {
		t.Errorf("expected the request to be sent unchecked, got %v", got)
	}
}

// A dry run must not report a path as valid when the spec does not describe it.
func TestAPIPreflight_DryRunRejectsUnknownPath(t *testing.T) {
	server := setupPreflightTest(t)

	stdout, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL,
		"--dry-run")
	if err == nil {
		t.Fatal("expected a dry run to reject an unknown path")
	}
	if strings.Contains(stdout, `"valid": true`) {
		t.Errorf("dry run must not claim an unknown path is valid, got: %s", stdout)
	}
}

// Paths too shallow to sit inside a documented scope cannot be judged absent.
// "/v1/login" is the case that matters: it is a real endpoint the spec omits,
// so a check that policed everything under "/v1" would block a working call.
func TestAPIPreflight_AllowsPathsOutsideSpecScopes(t *testing.T) {
	for _, path := range []string{"/health", "/v1/login", "/v2/environments/456/campaigns"} {
		t.Run(path, func(t *testing.T) {
			server := setupPreflightTest(t)

			if _, _, err := executeCommand("api", path, "--api-url", server.URL); err != nil {
				t.Fatalf("%s must not be blocked, got: %v", path, err)
			}
			if got := server.requested(); len(got) != 1 || got[0] != path {
				t.Errorf("expected %s to be requested, got %v", path, got)
			}
		})
	}
}

// A resource invented alongside real ones is inside a documented scope, so it
// is judged — this is the other half of the observed failure mode.
func TestAPIPreflight_BlocksInventedSiblingResource(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/attribute_names",
		"--api-url", server.URL)
	if err == nil {
		t.Fatal("expected an invented sibling resource to be rejected")
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}

// A recently fetched cache is judged as it stands, refusal included.
func TestAPIPreflight_NeverFetchesTheSpecItself(t *testing.T) {
	server := setupPreflightTest(t)

	// Rejects from the primed cache, with no spec request of its own.
	if _, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL); err == nil {
		t.Fatal("expected the cached spec to reject an invented sub-path")
	}
	if got := server.specFetches(); len(got) != 0 {
		t.Errorf("the check must not download specs, got %v", got)
	}
}

// A cold cache is filled, once, so the check can judge — and the call it was
// asked about is judged against what was just fetched.
func TestAPIPreflight_ColdCacheFetchesOnceThenJudges(t *testing.T) {
	server := newPreflightServer(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL)
	if err == nil {
		t.Fatal("expected the freshly fetched spec to reject the invented path")
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
	if got := server.specFetches(); len(got) != 2 {
		t.Errorf("expected exactly one download of each spec, got %v", got)
	}

	// Warm now: the next check reads the cache and fetches nothing.
	server.forget()
	if _, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL); err == nil {
		t.Fatal("expected the cached spec to reject the invented path")
	}
	if got := server.specFetches(); len(got) != 0 {
		t.Errorf("a warm cache must not fetch, got %v", got)
	}
}

// When the spec cannot be loaded the check has nothing to judge against, and
// must not stand between the caller and an endpoint that does exist.
func TestAPIPreflight_FailsOpenWhenSpecUnavailable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "sa_live_test123")
	t.Setenv("CIO_ACCESS_TOKEN", "")

	var mu sync.Mutex
	var apiPaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/service_accounts/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
		case "/v1/openapi.json", "/cdp/api/openapi.json":
			http.Error(w, "spec unavailable", http.StatusInternalServerError)
		default:
			mu.Lock()
			apiPaths = append(apiPaths, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer server.Close()

	if _, _, err := executeCommand("api", "/v1/environments/456/campaigns", "--api-url", server.URL); err != nil {
		t.Fatalf("expected the call to proceed without a spec, got: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), apiPaths...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "/v1/environments/456/campaigns" {
		t.Errorf("expected the request to be sent, got %v", got)
	}
}

// The nearest route under the same scope is some other resource entirely.
func TestAPIPreflight_DoesNotNameAnUnrelatedResource(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/topics", "--api-url", server.URL)
	if err == nil {
		t.Fatal("expected an unknown resource to be rejected before sending")
	}
	if strings.Contains(err.Error(), "cio schema all_metrics") {
		t.Errorf("error must not point at a resource the path never named, got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "run 'cio schema' to list resources") {
		t.Errorf("error should fall back to listing resources, got: %s", err.Error())
	}
}

// Without this, a rejected guess is just resent with the check off.
func TestAPIPreflight_CautionsAgainstForcingAGuessedPath(t *testing.T) {
	server := setupPreflightTest(t)

	_, _, err := executeCommand("api", "/v1/environments/456/campaigns/48/actions",
		"--api-url", server.URL)
	if err == nil {
		t.Fatal("expected an invented sub-path to be rejected before sending")
	}
	if !strings.Contains(err.Error(), "cannot make a missing endpoint exist") {
		t.Errorf("error should say --no-preflight does not create the endpoint, got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "HTML page rather than JSON") {
		t.Errorf("error should name what forcing it returns, got: %s", err.Error())
	}
}

// ageSpecCache backdates every cached spec's fetch time.
func ageSpecCache(t *testing.T, by time.Duration) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".cio", "cache", "specs", "*", "meta.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no spec cache metadata found (err %v)", err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		var meta struct {
			Specs map[string]map[string]any `json:"specs"`
		}
		if err := json.Unmarshal(data, &meta); err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}
		for _, spec := range meta.Specs {
			spec["fetched_at"] = time.Now().Add(-by).UTC().Format(time.RFC3339Nano)
		}
		data, err = json.Marshal(meta)
		if err != nil {
			t.Fatalf("encoding %s: %v", path, err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
	}
}

// An old cache missing a newly deployed route is revalidated and the request sent.
func TestAPIPreflight_OldCacheRevalidatesBeforeRefusingANewRoute(t *testing.T) {
	server := setupPreflightTest(t)
	server.setSpec(strings.Replace(preflightSpec(), `"paths": {`, `"paths": {
			"/v1/environments/{environment_id}/campaigns/route": {
				"post": {"summary": "Dry-run a route"}
			},`, 1))
	ageSpecCache(t, time.Hour)

	if _, _, err := executeCommand("api", "/v1/environments/456/campaigns/route",
		"-X", "POST", "--json", `{}`, "--api-url", server.URL); err != nil {
		t.Fatalf("a route in the server's current spec should be sent, got: %v", err)
	}
	if got := server.requested(); len(got) != 1 || got[0] != "/v1/environments/456/campaigns/route" {
		t.Errorf("expected the request to be sent once, got %v", got)
	}
	if got := server.specFetches(); len(got) == 0 {
		t.Error("expected the old cache to be revalidated before judging")
	}
}

// A 304 still refuses, and resets the cache's age so the next refusal fetches nothing.
func TestAPIPreflight_RevalidationOfAnUnchangedSpecResetsItsAge(t *testing.T) {
	server := setupPreflightTest(t)
	ageSpecCache(t, time.Hour)

	invented := "/v1/environments/456/campaigns/48/actions"
	if _, _, err := executeCommand("api", invented, "--api-url", server.URL); err == nil {
		t.Fatal("expected the invented path to be refused after revalidation")
	}
	if got := server.specFetches(); len(got) == 0 {
		t.Error("expected the old cache to be revalidated before refusing")
	}

	server.forget()
	if _, _, err := executeCommand("api", invented, "--api-url", server.URL); err == nil {
		t.Fatal("expected the invented path to be refused again")
	}
	if got := server.specFetches(); len(got) != 0 {
		t.Errorf("a just-revalidated cache must not be fetched again, got %v", got)
	}
	if got := server.requested(); len(got) != 0 {
		t.Errorf("no API request should have been made, got %v", got)
	}
}
