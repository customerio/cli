package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/customerio/cli/internal/client"
)

// apiServer creates a test server that handles OAuth + any API route.
func apiServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// OAuth token exchange
		if r.URL.Path == "/v1/service_accounts/oauth/token" {
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.PostFormValue("client_secret") != "sa_live_test123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
			return
		}

		// Require JWT
		if r.Header.Get("Authorization") != "Bearer jwt-test-session" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}

		// Echo back what was received for verification
		response := map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"query":       r.URL.Query(),
			"request_uri": r.RequestURI,
		}
		data, _ := json.Marshal(response)
		_, _ = w.Write(data)
	}))
}

func setupAPITest(t *testing.T) (*httptest.Server, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_TOKEN", "sa_live_test123")
	t.Setenv("CIO_ACCESS_TOKEN", "")
	server := apiServer(t)
	return server, func() { server.Close() }
}

// schemaSpec is a minimal Journeys OpenAPI fixture for schema tests. It must
// include a campaigns resource so the schema assertions (campaigns.list -> GET)
// resolve without reaching the live API.
func schemaSpec() string {
	return `{
		"openapi": "3.1.0",
		"info": {"title": "Test", "version": "1.0.0"},
		"paths": {
			"/v1/environments/{environment_id}/campaigns": {
				"get": {
					"summary": "List campaigns",
					"parameters": [
						{"name": "environment_id", "in": "path", "required": true, "schema": {"type": "string"}}
					]
				}
			}
		}
	}`
}

// schemaCDPSpec is the CDP companion fixture; LoadRegistry loads both the
// Journeys and CDP specs, so both endpoints must respond.
func schemaCDPSpec() string {
	return `{
		"openapi": "3.1.0",
		"info": {"title": "CDP", "version": "1.0.0"},
		"paths": {
			"/cdp/api/workspaces/{workspace_id}/sources": {
				"get": {
					"summary": "List sources",
					"parameters": [
						{"name": "workspace_id", "in": "path", "required": true, "schema": {"type": "string"}}
					]
				}
			}
		}
	}`
}

// setupSchemaTest points the route registry at a local spec server with an
// isolated, empty cache (temp HOME) so `cio schema` tests never reach the live
// API. Returns a cleanup func; call it with defer.
func setupSchemaTest(t *testing.T) func() {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "")
	t.Setenv("CIO_ACCESS_TOKEN", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/openapi.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(schemaSpec()))
		case "/cdp/api/openapi.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(schemaCDPSpec()))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Setenv("CIO_API_URL", server.URL)
	return server.Close
}

func TestAPI_GetCampaigns(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["method"] != "GET" {
		t.Errorf("expected GET, got %v", result["method"])
	}
	if result["path"] != "/v1/environments/456/campaigns" {
		t.Errorf("expected /v1/environments/456/campaigns, got %v", result["path"])
	}
}

func TestAPI_GetCampaignByID(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns/{campaign_id}",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456", "campaign_id": "789"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["path"] != "/v1/environments/456/campaigns/789" {
		t.Errorf("expected resolved path, got %v", result["path"])
	}
}

func TestAPI_DryRun(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "123"}`,
		"--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["dry_run"] != true {
		t.Error("expected dry_run=true")
	}
	if result["method"] != "GET" {
		t.Errorf("expected GET, got %v", result["method"])
	}
}

func TestAPI_RepeatedParamsMerge(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", "environment_id=123",
		"--params", "action_id=87",
		"--params", `{"size":500}`,
		"--params", "end_ts=5",
		"--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result struct {
		URL    string            `json:"url"`
		Params map[string]string `json:"params"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result.URL != server.URL+"/v1/environments/123/campaigns" {
		t.Errorf("expected resolved URL, got %v", result.URL)
	}
	want := map[string]string{"action_id": "87", "size": "500", "end_ts": "5"}
	if len(result.Params) != len(want) {
		t.Fatalf("expected params %v, got %v", want, result.Params)
	}
	for k, v := range want {
		if result.Params[k] != v {
			t.Errorf("param %q: want %q, got %q", k, v, result.Params[k])
		}
	}
}

func TestAPI_RepeatedParamsDuplicateKey(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", "environment_id=123&id=1",
		"--params", "id=2",
		"--dry-run")
	if err == nil {
		t.Fatal("expected error for a key repeated across --params flags")
	}
	if !strings.Contains(err.Error(), "appears more than once") {
		t.Errorf("expected duplicate-key error, got: %v", err)
	}
}

func TestAPI_MissingPathParam(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL)
	if err == nil {
		t.Fatal("expected error for missing environment_id")
	}
}

func TestAPI_PathParamsAllowStringSegments(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/test_users/{test_user_id}",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838", "test_user_id": "profile_abc-123"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["path"] != "/v1/environments/217838/test_users/profile_abc-123" {
		t.Errorf("expected resolved string path segment, got %v", result["path"])
	}
}

func TestAPI_CustomerIDAllowsCIOID(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	params := `{"environment_id": "217838", "customer_id": "eea50d000102"}`
	wantPath := "/v1/environments/217838/customers/eea50d000102"

	tests := []struct {
		name      string
		args      []string
		wantKey   string
		wantValue string
	}{
		{
			name: "get",
			args: []string{"api", "/v1/environments/{environment_id}/customers/{customer_id}",
				"--api-url", server.URL,
				"--params", params},
			wantKey:   "path",
			wantValue: wantPath,
		},
		{
			name: "put",
			args: []string{"api", "/v1/environments/{environment_id}/customers/{customer_id}",
				"--api-url", server.URL,
				"--params", params,
				"-X", "PUT",
				"--json", `{"customer":{"email":"test@example.com"}}`},
			wantKey:   "path",
			wantValue: wantPath,
		},
		{
			name: "dry-run",
			args: []string{"api", "/v1/environments/{environment_id}/customers/{customer_id}",
				"--api-url", server.URL,
				"--params", params,
				"--dry-run"},
			wantKey:   "url",
			wantValue: server.URL + wantPath,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, _, err := executeCommand(tt.args...)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var result map[string]any
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
			}
			if result[tt.wantKey] != tt.wantValue {
				t.Errorf("expected %s=%s, got %v", tt.wantKey, tt.wantValue, result[tt.wantKey])
			}
		})
	}
}

func TestAPI_CustomerIDAllowsEmailIdentifier(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/customers/{customer_id}",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838", "customer_id": "user@example.com"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["path"] != "/v1/environments/217838/customers/user@example.com" {
		t.Errorf("expected email identifier in path, got %v", result["path"])
	}
	if result["request_uri"] != "/v1/environments/217838/customers/user@example.com" {
		t.Errorf("expected email identifier to remain in request path, got request_uri=%v", result["request_uri"])
	}
}

func TestAPI_PathParamRejectsReservedPathCharacters(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	tests := []struct {
		name   string
		params string
	}{
		{
			name:   "slash",
			params: `{"environment_id": "217838", "test_user_id": "eea50d000102/../deliveries"}`,
		},
		{
			name:   "pre-encoded",
			params: `{"environment_id": "217838", "test_user_id": "user%40example.com"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := executeCommand("api", "/v1/environments/{environment_id}/test_users/{test_user_id}",
				"--api-url", server.URL,
				"--params", tt.params)
			if err == nil {
				t.Fatal("expected error for reserved path character")
			}
			if !strings.Contains(err.Error(), "reserved path character") {
				t.Errorf("expected reserved path character error, got: %v", err)
			}
		})
	}
}

func TestAPI_PathParamRejectsDotSegments(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	for _, value := range []string{".", ".."} {
		t.Run(value, func(t *testing.T) {
			_, _, err := executeCommand("api", "/v1/environments/{environment_id}/test_users/{test_user_id}",
				"--api-url", server.URL,
				"--params", `{"environment_id": "217838", "test_user_id": "`+value+`"}`)
			if err == nil {
				t.Fatal("expected error for dot path segment")
			}
			if !strings.Contains(err.Error(), "dot path segment") {
				t.Errorf("expected dot path segment error, got: %v", err)
			}
		})
	}
}

func TestAPI_QueryStringInPath(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns?include_archived=true&name=credit%20builder",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if path := result["path"].(string); path != "/v1/environments/217838/campaigns" {
		t.Errorf("want the query string kept out of the path, got %q", path)
	}
	query := result["query"].(map[string]any)
	if v := query["include_archived"].([]any)[0].(string); v != "true" {
		t.Errorf("want include_archived=true, got %q", v)
	}
	if v := query["name"].([]any)[0].(string); v != "credit builder" {
		t.Errorf("want decoded name, got %q", v)
	}
}

func TestAPI_QueryStringInPathAndParamsSameKey(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns?limit=5",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838", "limit": "10"}`)
	if err == nil {
		t.Fatal("expected error for a key given in the path and in --params")
	}
	if !strings.Contains(err.Error(), "appears more than once") {
		t.Errorf("expected duplicate key error, got: %v", err)
	}
}

func TestAPI_QueryStringInPathValidatedLikeParams(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/customers?email=a+tag@b.com",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838"}`)
	if err == nil {
		t.Fatal("expected error for a bare '+' in the path's query string")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguous '+' error, got: %v", err)
	}
}

func TestAPI_QueryStringInPathMustBePairs(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	for _, tc := range []struct{ path, want string }{
		{"/v1/environments/{environment_id}/campaigns?include_archived", "key=value pairs"},
		{`/v1/environments/{environment_id}/campaigns?{"name":"a=b"}`, "key=value pairs"},
		{"/v1/environments/{environment_id}/campaigns?name=rock&roll", "%26"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			_, _, err := executeCommand("api", tc.path,
				"--api-url", server.URL,
				"--params", `{"environment_id": "217838"}`)
			if err == nil {
				t.Fatal("expected error for a query string that is not key=value pairs")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("expected %q in the error, got: %v", tc.want, err)
			}
		})
	}
}

func TestAPI_QueryStringInPathFillsPlaceholder(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/customers/{customer_id}?customer_id=profile_123&limit=10",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if uri := result["request_uri"].(string); uri != "/v1/environments/217838/customers/profile_123?limit=10" {
		t.Errorf("want the placeholder filled and only limit in the query, got %q", uri)
	}

	_, _, err = executeCommand("api", "/v1/environments/{environment_id}/customers/{customer_id}?customer_id=a%2Fb",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838"}`)
	if err == nil || !strings.Contains(err.Error(), "reserved path character") {
		t.Fatalf("expected the path checks to reject an escaped / bound from the query string, got: %v", err)
	}
}

func TestAPI_PlaceholderInPathQueryRejected(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns?name={customer_id}",
		"--api-url", server.URL,
		"--params", `{"environment_id": "217838", "customer_id": "x&force=true"}`)
	if err == nil {
		t.Fatal("expected error for a placeholder in the path's query string")
	}
	if !strings.Contains(err.Error(), "only filled in the path") {
		t.Errorf("expected the placeholder error, got: %v", err)
	}
}

func TestAPI_RejectsFragmentInPathTemplate(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	for _, path := range []string{
		"/v1/environments/{environment_id}/campaigns#section",
		"/v1/environments/{environment_id}/campaigns?name=first#section",
	} {
		t.Run(path, func(t *testing.T) {
			_, _, err := executeCommand("api", path,
				"--api-url", server.URL,
				"--params", `{"environment_id": "217838"}`)
			if err == nil {
				t.Fatal("expected error for a fragment in the path")
			}
			if !strings.Contains(err.Error(), "fragment") {
				t.Errorf("expected fragment error, got: %v", err)
			}
		})
	}
}

func TestAPI_PathTraversal(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "123/../../etc"}`)
	if err == nil {
		t.Fatal("expected error for path traversal")
	}
}

func TestAPI_RejectsControlCharInQueryValue(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id":"456","q":"foo\u0000bar"}`)
	if err == nil {
		t.Fatal("expected error for control character in query value")
	}
	if !strings.Contains(err.Error(), "control character") {
		t.Errorf("expected 'control character' in error, got: %v", err)
	}
}

func TestAPI_RejectsNewlineInQueryValue(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id":"456","name":"foo\nbar"}`)
	if err == nil {
		t.Fatal("expected error for newline in query value")
	}
	if !strings.Contains(err.Error(), "control character") {
		t.Errorf("expected 'control character' in error, got: %v", err)
	}
}

func TestAPI_RejectsOverlongQueryValue(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	long := strings.Repeat("a", 2000)
	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id":"456","q":"`+long+`"}`)
	if err == nil {
		t.Fatal("expected error for overlong query value")
	}
	if !strings.Contains(err.Error(), "maximum length") {
		t.Errorf("expected 'maximum length' in error, got: %v", err)
	}
}

func TestAPI_AllowsUnicodeInQueryValue(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id":"456","name":"café"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	query := result["query"].(map[string]any)
	name := query["name"].([]any)[0].(string)
	if name != "café" {
		t.Errorf("want name=café, got %q", name)
	}
}

func TestAPI_QueryParams(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456", "page": "2", "limit": "10"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	// page and limit should be query params since they're not path params
	query := result["query"].(map[string]any)
	if query["page"] == nil || query["limit"] == nil {
		t.Errorf("expected page and limit as query params, got %v", query)
	}
}

func TestAPI_QueryStringParams(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `environment_id=456&name=credit%20builder%20-%20purchase%20made`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if path := result["path"].(string); path != "/v1/environments/456/campaigns" {
		t.Errorf("want path param substituted, got %q", path)
	}
	query := result["query"].(map[string]any)
	if name := query["name"].([]any)[0].(string); name != "credit builder - purchase made" {
		t.Errorf("want decoded name, got %q", name)
	}
}

func TestAPI_QueryStringParamsPathParamStillValidated(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/test_users/{test_user_id}",
		"--api-url", server.URL,
		"--params", `environment_id=217838&test_user_id=eea50d000102%2F..%2Fdeliveries`)
	if err == nil {
		t.Fatal("expected error for reserved path character")
	}
	if !strings.Contains(err.Error(), "reserved path character") {
		t.Errorf("expected reserved path character error, got: %v", err)
	}
}

func TestAPI_PostWithBody(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", `{"campaign": {"name": "Test"}}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["method"] != "POST" {
		t.Errorf("expected POST (auto-detected from --json), got %v", result["method"])
	}
}

func TestAPI_JQFailureAfterWriteStillSucceeds(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", `{"object_type": {"name": "Users"}}`,
		"--jq", ".object_type[] | .id")
	if err != nil {
		t.Fatalf("a completed write must not fail on --jq: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("expected the full response on stdout: %v", err)
	}
	if result["method"] != "POST" {
		t.Errorf("expected the POST response, got %v", result["method"])
	}
	if !strings.Contains(stderr, `"code":"JQ_UNREADABLE_AFTER_WRITE"`) || !strings.Contains(stderr, "request succeeded") {
		t.Errorf("expected a warning that the write succeeded, got %q", stderr)
	}
	if strings.Contains(stderr, `"error":true`) {
		t.Errorf("warning must not read as an error envelope, got %q", stderr)
	}
}

func TestAPI_JQAllNullsAfterWriteWarns(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	// The create response nests its fields, so a flat projection reads only nulls.
	stdout, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", `{"object_type": {"name": "Users"}}`,
		"--jq", "{id, name, slug}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(stdout) != `{"id":null,"name":null,"slug":null}` {
		t.Errorf("expected the jq output on stdout, got %q", stdout)
	}
	if !strings.Contains(stderr, `"code":"JQ_UNREADABLE_AFTER_WRITE"`) || !strings.Contains(stderr, "method, path, query, request_uri") {
		t.Errorf("expected a warning naming the response's keys, got %q", stderr)
	}
}

func TestAPI_JQMatchingWriteIsUnchanged(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", `{"object_type": {"name": "Users"}}`,
		"--jq", "{method, path}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(stdout) != `{"method":"POST","path":"/v1/environments/456/object_types"}` {
		t.Errorf("expected the projection, got %q", stdout)
	}
	if stderr != "" {
		t.Errorf("expected no warning, got %q", stderr)
	}
}

func TestAPI_JQCompactFlagAccepted(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--jq", "{method, path}", "-c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(stdout) != `{"method":"GET","path":"/v1/environments/456/campaigns"}` {
		t.Errorf("expected compact projection, got %q", stdout)
	}
}

func TestAPI_JQPathMissingFromReadWarns(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--jq", "[.campaign.actions[]?]")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(stdout) != "[]" {
		t.Errorf("expected the jq output on stdout, got %q", stdout)
	}
	if !strings.Contains(stderr, `"code":"JQ_PATH_NOT_IN_RESPONSE"`) || !strings.Contains(stderr, ".campaign") || !strings.Contains(stderr, "method, path, query, request_uri") {
		t.Errorf("expected a warning naming the missing path and the response's keys, got %q", stderr)
	}
}

func TestAPI_JQPathPresentInReadIsQuiet(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--jq", ".method")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stderr != "" {
		t.Errorf("expected no warning, got %q", stderr)
	}
}

func TestAPI_JQFailureAfterReadStillFails(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--jq", ".campaigns[] | .id")
	if err == nil {
		t.Fatal("expected a --jq failure on a GET to fail the command")
	}
}

func TestAPI_ExplicitMethod(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns/{campaign_id}",
		"--api-url", server.URL,
		"-X", "PUT",
		"--params", `{"environment_id": "456", "campaign_id": "789"}`,
		"--json", `{"campaign": {"name": "Updated"}}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["method"] != "PUT" {
		t.Errorf("expected PUT, got %v", result["method"])
	}
}

func TestAPI_DeleteMethod(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns/{campaign_id}",
		"--api-url", server.URL,
		"-X", "DELETE",
		"--params", `{"environment_id": "456", "campaign_id": "789"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["method"] != "DELETE" {
		t.Errorf("expected DELETE, got %v", result["method"])
	}
}

func TestAPI_PostDryRunWithBody(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", `{"campaign": {"name": "Test"}}`,
		"--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["dry_run"] != true {
		t.Error("expected dry_run=true")
	}
	if result["body"] == nil {
		t.Error("expected body in dry-run output")
	}
}

func TestAPI_AutoPrefixSlash(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	stdout, _, err := executeCommand("api", "v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["path"] != "/v1/environments/456/campaigns" {
		t.Errorf("expected auto-prefixed path, got %v", result["path"])
	}
}

func TestAPI_IgnoresStoredAccountIDWithAccessToken(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("CIO_ACCESS_TOKEN", "some-jwt-token")

	if err := client.WriteCredentials(&client.Credentials{
		ServiceAccountToken: "sa_live_test123",
		AccountID:           "123",
		Region:              "us",
	}); err != nil {
		t.Fatalf("failed to write credentials: %v", err)
	}

	// With CIO_ACCESS_TOKEN set, stored account_id should NOT be auto-filled.
	_, _, err := executeCommand("api", "/v1/accounts/{account_id}")
	if err == nil {
		t.Fatal("expected error for missing account_id when CIO_ACCESS_TOKEN is set")
	}
}

func TestSchema_ListResources(t *testing.T) {
	defer setupSchemaTest(t)()
	stdout, _, err := executeCommand("schema")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result []map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if len(result) == 0 {
		t.Fatal("expected non-empty resource list")
	}
	// Should have resource, endpoints, count fields.
	first := result[0]
	if first["resource"] == nil || first["endpoints"] == nil || first["count"] == nil {
		t.Errorf("expected resource/endpoints/count fields, got %v", first)
	}
}

func TestSchema_ResourceMethods(t *testing.T) {
	defer setupSchemaTest(t)()
	stdout, _, err := executeCommand("schema", "campaigns")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result []map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if len(result) == 0 {
		t.Fatal("expected non-empty endpoint list for campaigns")
	}
}

func TestSchema_ResourceMethod(t *testing.T) {
	defer setupSchemaTest(t)()
	stdout, _, err := executeCommand("schema", "campaigns.list")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["resource"] != "campaigns" {
		t.Errorf("expected resource=campaigns, got %v", result["resource"])
	}
	if result["method"] != "list" {
		t.Errorf("expected method=list, got %v", result["method"])
	}
	if result["http_method"] != "GET" {
		t.Errorf("expected http_method=GET, got %v", result["http_method"])
	}
	if result["example"] == nil {
		t.Error("expected example field in schema output")
	}
}

func TestSchema_UnknownMethod(t *testing.T) {
	defer setupSchemaTest(t)()
	_, _, err := executeCommand("schema", "campaigns.nonexistent")
	if err == nil {
		t.Fatal("expected error for unknown method")
	}
}

func TestSchema_UnknownResource(t *testing.T) {
	defer setupSchemaTest(t)()
	_, _, err := executeCommand("schema", "nonexistent")
	if err == nil {
		t.Fatal("expected error for unknown resource")
	}
}

func TestAPI_JSONFromFile(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	dir := t.TempDir()
	f := filepath.Join(dir, "body.json")
	_ = os.WriteFile(f, []byte(`{"campaign": {"name": "Test"}}`), 0644)

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "@"+f)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["method"] != "POST" {
		t.Errorf("method = %v, want POST", result["method"])
	}
}

func TestAPI_JSONFromFile_DryRun(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	dir := t.TempDir()
	f := filepath.Join(dir, "body.json")
	_ = os.WriteFile(f, []byte(`{"campaign": {"name": "Test"}}`), 0644)

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "@"+f, "--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if result["method"] != "POST" {
		t.Errorf("method = %v, want POST", result["method"])
	}
	if result["body"] == nil {
		t.Error("expected body in dry run output")
	}
}

func TestAPI_JSONFromFile_NotFound(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "@/nonexistent/file.json")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !strings.Contains(err.Error(), "@/nonexistent/file.json") {
		t.Errorf("expected error to mention file path, got: %s", err.Error())
	}
}

func TestAPI_JSONFromFile_InvalidJSON(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	dir := t.TempDir()
	f := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(f, []byte(`{not json`), 0644)

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "@"+f)
	if err == nil {
		t.Fatal("expected error for invalid JSON in file")
	}
	if !strings.Contains(err.Error(), "from file") {
		t.Errorf("expected error to mention 'from file', got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "bad.json") {
		t.Errorf("expected error to mention filename, got: %s", err.Error())
	}
}

func TestAPI_JSONFromStdin_DryRun(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	body := `{"campaign":{"name":"Test"}}`
	rootCmd.SetIn(strings.NewReader(body))
	t.Cleanup(func() { rootCmd.SetIn(nil) })

	stdout, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "-", "--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if result["dry_run"] != true {
		t.Error("expected dry_run=true")
	}
	got, err := json.Marshal(result["body"])
	if err != nil {
		t.Fatalf("re-marshal body: %v", err)
	}
	if string(got) != body {
		t.Errorf("body = %s, want %s", got, body)
	}
}

func TestAPI_JSONFromStdin_Empty(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	rootCmd.SetIn(strings.NewReader(""))
	t.Cleanup(func() { rootCmd.SetIn(nil) })

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "-")
	if err == nil {
		t.Fatal("expected error for empty stdin")
	}
	if !strings.Contains(err.Error(), "must not be empty") {
		t.Errorf("expected 'must not be empty' error, got: %v", err)
	}
}

func TestAPI_JSONFromFile_EmptyFilename(t *testing.T) {
	server, cleanup := setupAPITest(t)
	defer cleanup()

	_, _, err := executeCommand("api", "/v1/environments/{environment_id}/campaigns",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", "@")
	if err == nil {
		t.Fatal("expected error for empty filename")
	}
	if !strings.Contains(err.Error(), "missing filename") {
		t.Errorf("expected 'missing filename' error, got: %s", err.Error())
	}
}

// TestSchema_SendsAccessTokenOnSpecFetch guards the plan-gating path: when the
// caller authenticates with a pre-exchanged JWT (CIO_ACCESS_TOKEN) and no
// service-account token — as the in-product agent does — the OpenAPI spec fetch
// must still send it as Bearer auth, so the server can return the plan-filtered
// spec (e.g. a Builder workspace without campaigns) instead of the full one.
func TestSchema_SendsAccessTokenOnSpecFetch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "")
	t.Setenv("CIO_ACCESS_TOKEN", "jwt-agent-token")

	var mu sync.Mutex
	var journeysAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/openapi.json":
			mu.Lock()
			journeysAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(schemaSpec()))
		case "/cdp/api/openapi.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(schemaCDPSpec()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("CIO_API_URL", server.URL)

	if _, _, err := executeCommand("schema"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	got := journeysAuth
	mu.Unlock()
	if got != "Bearer jwt-agent-token" {
		t.Fatalf("spec fetch must send CIO_ACCESS_TOKEN as Bearer auth so the server can plan-filter the spec; got %q", got)
	}
}

func TestAPI_WriteOutcomeUnknownWarning(t *testing.T) {
	cases := []struct {
		method      string
		status      int
		readOnly    bool
		wantWarning bool
	}{
		{"POST", http.StatusBadGateway, false, true},
		{"POST", http.StatusUnprocessableEntity, false, false},
		{"POST", http.StatusBadGateway, true, false},
		{"PUT", http.StatusBadGateway, true, true},
		{"GET", http.StatusBadGateway, false, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s %d read-only=%v", tc.method, tc.status, tc.readOnly), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CIO_ACCESS_TOKEN", "jwt-test-session")
			t.Setenv("CIO_MAX_RETRIES", "0")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.readOnly {
					w.Header().Set("X-CIO-Read-Only", "true")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"errors":[{"detail":"boom"}]}`))
			}))
			defer server.Close()

			_, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
				"--api-url", server.URL,
				"-X", tc.method,
				"--params", `{"environment_id": "456"}`)
			if err == nil {
				t.Fatal("expected the command to fail")
			}
			if got := strings.Contains(stderr, `"code":"WRITE_OUTCOME_UNKNOWN"`); got != tc.wantWarning {
				t.Errorf("warning present = %v, want %v; stderr %q", got, tc.wantWarning, stderr)
			}
		})
	}
}

func TestAPI_WriteTimeoutWarnsOutcomeUnknown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_ACCESS_TOKEN", "jwt-test-session")
	t.Setenv("CIO_MAX_RETRIES", "0")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer server.Close()
	defer func() { _ = rootCmd.PersistentFlags().Set("timeout", client.DefaultTimeout.String()) }()

	_, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
		"--api-url", server.URL,
		"--timeout", "50ms",
		"--params", `{"environment_id": "456"}`,
		"--json", `{"object_type": {"name": "Users"}}`)
	if err == nil {
		t.Fatal("expected the command to time out")
	}
	if !strings.Contains(stderr, `"code":"WRITE_OUTCOME_UNKNOWN"`) {
		t.Errorf("expected an outcome-unknown warning, got %q", stderr)
	}
}

func TestAPI_TokenExchangeFailureIsNotOutcomeUnknown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "sa_live_test123")
	t.Setenv("CIO_ACCESS_TOKEN", "")
	t.Setenv("CIO_MAX_RETRIES", "0")
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/service_accounts/oauth/token" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writes++
	}))
	defer server.Close()

	_, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
		"--api-url", server.URL,
		"--params", `{"environment_id": "456"}`,
		"--json", `{"object_type": {"name": "Users"}}`)
	if err == nil {
		t.Fatal("expected the token exchange to fail")
	}
	if writes != 0 {
		t.Fatalf("expected no write to be sent, got %d", writes)
	}
	if strings.Contains(stderr, "WRITE_OUTCOME_UNKNOWN") {
		t.Errorf("a write that was never sent must not warn, got %q", stderr)
	}
}

// An expired or revoked login fails once, as an auth error that names the
// login command, and a re-run does not ask the token endpoint again.
func TestAPI_RejectedLoginSaysToSignInAgain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "sa_live_expired")
	t.Setenv("CIO_ACCESS_TOKEN", "")
	var exchanges, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/service_accounts/oauth/token" {
			exchanges.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"invalid_client"}`)
			return
		}
		requests.Add(1)
	}))
	defer server.Close()

	for range 3 {
		_, _, err := executeCommand("api", "/v1/accounts/current", "--api-url", server.URL, "--no-preflight")
		var rejected *client.CredentialRejectedError
		if !errors.As(err, &rejected) {
			t.Fatalf("err = %v, want CredentialRejectedError", err)
		}
		if !strings.Contains(err.Error(), "cio auth login") {
			t.Errorf("err = %q, want it to name 'cio auth login'", err)
		}
	}
	if got := exchanges.Load(); got != 1 {
		t.Errorf("token exchanges across 3 runs = %d, want 1", got)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("API requests = %d, want 0", got)
	}
}

func TestAPI_JQWarningOnlyClaimsASaveForWrites(t *testing.T) {
	cases := []struct{ method, readOnlyHeader, want string }{
		{"POST", "true", ""},
		{"POST", "", "the POST request succeeded and any change it makes is saved"},
		{"POST", "false", "the POST request succeeded and any change it makes is saved"},
		{"PUT", "true", "the PUT request succeeded and its change is saved"},
		{"PATCH", "true", "the PATCH request succeeded and its change is saved"},
		{"DELETE", "true", "the DELETE request succeeded and its change is saved"},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s header=%q", tc.method, tc.readOnlyHeader), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CIO_ACCESS_TOKEN", "jwt-test-session")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.readOnlyHeader != "" {
					w.Header().Set("X-CIO-Read-Only", tc.readOnlyHeader)
				}
				_, _ = w.Write([]byte(`{"templates":{}}`))
			}))
			defer server.Close()

			_, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/templates/by_id",
				"--api-url", server.URL,
				"--no-preflight",
				"-X", tc.method,
				"--params", `{"environment_id": "456"}`,
				"--json", `{"ids": [1]}`,
				"--jq", "{id, name}")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.want == "" {
				if stderr != "" {
					t.Errorf("a read must not be reported as a write, got %q", stderr)
				}
				return
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("expected a warning containing %q, got %q", tc.want, stderr)
			}
		})
	}
}

func TestAPI_JQUnreadProjectionAfterWriteWarns(t *testing.T) {
	cases := map[string]struct{ jq, want string }{
		"no values":      {`select(.method == "GET")`, "returned no values"},
		"missing fields": {"{method, id}", "fields the response does not have (id)"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server, cleanup := setupAPITest(t)
			defer cleanup()

			_, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
				"--api-url", server.URL,
				"--params", `{"environment_id": "456"}`,
				"--json", `{"object_type": {"name": "Users"}}`,
				"--jq", tc.jq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(stderr, `"code":"JQ_UNREADABLE_AFTER_WRITE"`) || !strings.Contains(stderr, tc.want) {
				t.Errorf("expected a warning containing %q, got %q", tc.want, stderr)
			}
		})
	}
}

func TestAPI_JQOnEmptyWriteResponseWarns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_ACCESS_TOKEN", "jwt-test-session")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	stdout, stderr, err := executeCommand("api", "/v1/environments/{environment_id}/object_types",
		"--api-url", server.URL,
		"-X", "PUT",
		"--params", `{"environment_id": "456"}`,
		"--json", `{"object_type": {"name": "Users"}}`,
		"--jq", ".id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(stdout) != "null" {
		t.Errorf("expected the jq output on stdout, got %q", stdout)
	}
	if !strings.Contains(stderr, "the response has no body") {
		t.Errorf("expected a warning that the response has no body, got %q", stderr)
	}
}

func TestAPITokenEnvironmentDoesNotWriteConfig(t *testing.T) {
	for _, token := range []string{"sa_live_test123", "sa_sandbox_test123"} {
		t.Run(token, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("CIO_TOKEN", token)
			t.Setenv("CIO_ACCESS_TOKEN", "")
			t.Setenv("CIO_PROFILE", "")
			server := oauthServer(t, token)
			defer server.Close()
			if err := client.WriteCredentials(&client.Credentials{ServiceAccountToken: token, AccountID: "1"}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(home, ".cio", "config.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			_, stderr, err := executeCommand("api", "/v1/accounts/current", "--api-url", server.URL, "--no-preflight")
			if err != nil {
				t.Fatalf("api: %v: %s", err, stderr)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatal("CIO_TOKEN session modified stored credentials")
			}
		})
	}
}
