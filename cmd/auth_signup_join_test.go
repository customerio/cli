package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/customerio/cli/internal/client"
)

// joinSignupServer fakes the signup and join-request endpoints. Emails on
// team.example.com get a join offer when the request opts in, and the offer's
// account lookup answers with match.
type joinSignupServer struct {
	*httptest.Server

	// match is what the account lookup returns: "single", "multiple", "" for
	// no match, or "error" for a 500.
	match string
	// failContinue makes a verify call that carries a signup_token fail with a 503.
	failContinue bool

	mu           sync.Mutex
	paths        []string
	codeBodies   []map[string]any
	joinBodies   []map[string]any
	lookupTokens []string
}

const joinOfferJoinToken = "jrt_abc"

func newJoinSignupServer(t *testing.T, match string) *joinSignupServer {
	t.Helper()
	s := &joinSignupServer{match: match}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("signup and join requests must be anonymous, got Authorization on %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/account_signup/code":
			body := decodeBody(t, r.Body)
			s.mu.Lock()
			s.codeBodies = append(s.codeBodies, body)
			s.mu.Unlock()
			if token, _ := body["signup_token"].(string); token != "" && s.failContinue {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"errors":[{"detail":"unavailable"}]}`)
				return
			}
			email, _ := body["email"].(string)
			if offer, _ := body["offer_join"].(bool); offer && strings.HasSuffix(email, "@team.example.com") {
				_, _ = fmt.Fprintf(w, `{"join_available":true,"join_token":%q,"signup_token":"st_xyz"}`, joinOfferJoinToken)
				return
			}
			dc, _ := body["data_center"].(string)
			_, _ = fmt.Fprintf(w, `{"account_id":77,"environment_id":2,"user_id":3,"token":"sa_live_new","data_center":%q}`, dc)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/join_request_tokens/") && strings.HasSuffix(r.URL.Path, "/accounts"):
			s.mu.Lock()
			s.lookupTokens = append(s.lookupTokens, strings.Split(r.URL.Path, "/")[3])
			s.mu.Unlock()
			switch s.match {
			case "single":
				_, _ = io.WriteString(w, `{"domain":"team.example.com","match":"single","account_id":"555"}`)
			case "multiple":
				_, _ = io.WriteString(w, `{"domain":"team.example.com","match":"multiple"}`)
			case "error":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"errors":[{"detail":"boom"}]}`)
			default:
				_, _ = io.WriteString(w, `{"domain":"team.example.com"}`)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/join_request_tokens/") && strings.HasSuffix(r.URL.Path, "/join_requests"):
			s.mu.Lock()
			s.joinBodies = append(s.joinBodies, decodeBody(t, r.Body))
			s.mu.Unlock()
			_, _ = io.WriteString(w, `{"status":"sent"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func decodeBody(t *testing.T, r io.Reader) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r).Decode(&body); err != nil {
		t.Errorf("decode request body: %v", err)
	}
	return body
}

func isolatedHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_TOKEN", "")
}

const teamVerifyBody = `{"email":"ada@team.example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"eu"}`

func TestAuthSignupVerify_AsksForTheJoinOffer(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "")

	if _, _, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL,
		"--json", `{"email":"ada@solo.example.com","code":"123456","data_center":"us"}`); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := server.codeBodies[0]["offer_join"]; got != true {
		t.Errorf("verify must send offer_join=true, got %v", got)
	}
}

func TestAuthSignupVerify_AlwaysAsksForTheOfferWithACode(t *testing.T) {
	for _, body := range []string{
		`{"email":"ada@solo.example.com","code":"123456","data_center":"us","offer_join":false}`,
		`{"email":"ada@solo.example.com","code":"123456","data_center":"us","signup_token":null}`,
		`{"email":"ada@solo.example.com","code":"123456","data_center":"us","signup_token":""}`,
	} {
		t.Run(body, func(t *testing.T) {
			isolatedHome(t)
			server := newJoinSignupServer(t, "")
			if _, _, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--json", body); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := server.codeBodies[0]["offer_join"]; got != true {
				t.Errorf("verify must send offer_join=true, got %v", got)
			}
		})
	}
}

func TestAuthSignupVerify_SingleMatchOffersTheChoice(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "single")

	stdout, _, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--json", teamVerifyBody)
	if err != nil {
		t.Fatalf("a join offer is not a failure: %v", err)
	}

	var got struct {
		JoinAvailable bool   `json:"join_available"`
		Message       string `json:"message"`
		RequestAccess struct {
			Command string         `json:"command"`
			JSON    map[string]any `json:"json"`
		} `json:"request_access"`
		CreateNewAccount struct {
			Command string         `json:"command"`
			JSON    map[string]any `json:"json"`
		} `json:"create_new_account"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if !got.JoinAvailable || got.Message == "" {
		t.Errorf("expected join_available with a message, got %s", stdout)
	}
	// The commands keep --api-url, so running them reaches the same server.
	if want := "cio auth signup join --api-url " + server.URL; got.RequestAccess.Command != want {
		t.Errorf("request_access.command = %q, want %q", got.RequestAccess.Command, want)
	}
	wantJoin := map[string]any{"join_token": joinOfferJoinToken, "account_id": "555", "first_name": "Ada", "last_name": "Lovelace"}
	assertJSONEqual(t, "request_access.json", wantJoin, got.RequestAccess.JSON)

	if got.CreateNewAccount.Command != "cio auth signup verify --api-url "+server.URL {
		t.Errorf("create_new_account.command = %q", got.CreateNewAccount.Command)
	}
	wantContinue := map[string]any{
		"email": "ada@team.example.com", "signup_token": "st_xyz", "join_continue_reason": "declined_offer",
		"company_name": "Acme", "first_name": "Ada", "last_name": "Lovelace", "data_center": "eu",
	}
	assertJSONEqual(t, "create_new_account.json", wantContinue, got.CreateNewAccount.JSON)

	if len(server.codeBodies) != 1 {
		t.Errorf("a single match must not create an account, got %d signup calls", len(server.codeBodies))
	}
	if len(server.lookupTokens) != 1 || server.lookupTokens[0] != joinOfferJoinToken {
		t.Errorf("the lookup must use the join token, got %v", server.lookupTokens)
	}
	if _, err := client.ReadCredentials(); err == nil {
		t.Error("a join offer must not save credentials")
	}
}

func TestAuthSignupVerify_ContinuesWhenTheOfferCantHelp(t *testing.T) {
	cases := []struct {
		name        string
		match       string
		wantReason  string
		wantWarning bool
	}{
		{name: "two accounts tie", match: "multiple", wantReason: "multiple_match", wantWarning: true},
		{name: "the account is no longer offered", match: "", wantReason: "no_match"},
		{name: "the lookup fails", match: "error", wantReason: "load_error", wantWarning: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolatedHome(t)
			server := newJoinSignupServer(t, tc.match)

			stdout, stderr, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--json", teamVerifyBody)
			if err != nil {
				t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
			}
			if len(server.codeBodies) != 2 {
				t.Fatalf("expected the offer and then the continue call, got %d", len(server.codeBodies))
			}
			cont := server.codeBodies[1]
			wantContinue := map[string]any{
				"email": "ada@team.example.com", "signup_token": "st_xyz", "join_continue_reason": tc.wantReason,
				"company_name": "Acme", "first_name": "Ada", "last_name": "Lovelace", "data_center": "eu",
			}
			assertJSONEqual(t, "continue body", wantContinue, cont)

			var result map[string]any
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
			}
			if result["token"] != "sa_live_new" {
				t.Errorf("expected the new account's response, got %s", stdout)
			}
			creds, err := client.ReadCredentials()
			if err != nil {
				t.Fatalf("expected credentials saved: %v", err)
			}
			if creds.ServiceAccountToken != "sa_live_new" || creds.Region != "eu" {
				t.Errorf("saved %+v", creds)
			}
			if got := strings.Contains(stderr, "TEAM_ACCOUNT_NOT_OFFERED"); got != tc.wantWarning {
				t.Errorf("warning shown = %v, want %v\nstderr: %s", got, tc.wantWarning, stderr)
			}
		})
	}
}

func TestAuthSignupVerify_OfferIgnoresJQ(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "single")

	stdout, stderr, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--jq", ".token", "--json", teamVerifyBody)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(stdout, `"request_access"`) || !strings.Contains(stdout, `"create_new_account"`) {
		t.Errorf("the offer must print whole under --jq, got %s", stdout)
	}
	if !strings.Contains(stderr, "JQ_NOT_APPLIED") {
		t.Errorf("expected a JQ_NOT_APPLIED warning, got %s", stderr)
	}
}

// The offer used up the code, so when creating the account fails the user
// still needs the signup_token to retry without a new code.
func TestAuthSignupVerify_FailedContinueShowsHowToRetry(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "")
	server.failContinue = true

	_, stderr, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL, "--json", teamVerifyBody)
	if err == nil {
		t.Fatal("expected an error when creating the account fails")
	}
	var warning string
	for _, line := range strings.Split(stderr, "\n") {
		var w struct{ Code, Message string }
		if json.Unmarshal([]byte(line), &w) == nil && w.Code == "SIGNUP_NOT_FINISHED" {
			warning = w.Message
		}
	}
	for _, want := range []string{"cio auth signup verify --api-url " + server.URL, `"signup_token":"st_xyz"`, `"join_continue_reason":"no_match"`} {
		if !strings.Contains(warning, want) {
			t.Errorf("SIGNUP_NOT_FINISHED warning is missing %s\nstderr: %s", want, stderr)
		}
	}
	if _, err := client.ReadCredentials(); err == nil {
		t.Error("expected no credentials saved")
	}
}

func TestAuthSignupVerify_ContinueWithSignupToken(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "single")

	_, _, err := executeCommand("auth", "signup", "verify", "--api-url", server.URL,
		"--json", `{"email":"ada@team.example.com","signup_token":"st_xyz","join_continue_reason":"declined_offer","data_center":"us"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := server.codeBodies[0]["offer_join"]; ok {
		t.Error("continuing after an offer must not ask for another offer")
	}
	creds, err := client.ReadCredentials()
	if err != nil || creds.ServiceAccountToken != "sa_live_new" {
		t.Fatalf("expected credentials saved, got %+v, %v", creds, err)
	}
}

func TestAuthSignupVerify_DryRunShowsOfferJoin(t *testing.T) {
	isolatedHome(t)

	stdout, _, err := executeCommand("auth", "signup", "verify", "--api-url", "https://example.invalid", "--dry-run", "--json", teamVerifyBody)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var got struct {
		Body map[string]any `json:"body"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if got.Body["offer_join"] != true {
		t.Errorf("dry run must show the body verify sends, got %s", stdout)
	}
}

const joinRequestBody = `{"join_token":"jrt_abc","account_id":"555","first_name":"Ada","last_name":"Lovelace"}`

func TestAuthSignupJoin_SendsTheRequest(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "single")

	stdout, _, err := executeCommand("auth", "signup", "join", "--api-url", server.URL, "--json", joinRequestBody)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// One request: the signup IP limit allows one per second, so join must not
	// look the account up again before sending.
	if want := []string{"POST /v1/join_request_tokens/jrt_abc/join_requests"}; strings.Join(server.paths, ",") != strings.Join(want, ",") {
		t.Fatalf("requests = %v, want %v", server.paths, want)
	}
	want := map[string]any{"account_id": "555", "first_name": "Ada", "last_name": "Lovelace", "source": "cli"}
	assertJSONEqual(t, "join request body", want, server.joinBodies[0])

	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
	}
	if got["status"] != "sent" || got["next_steps"] == "" || got["next_steps"] == nil {
		t.Errorf("expected status and next_steps, got %s", stdout)
	}
	if _, err := client.ReadCredentials(); err == nil {
		t.Error("a join request must not save credentials")
	}
}

func TestAuthSignupJoin_Validation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "missing join_token", body: `{"account_id":"555","first_name":"Ada","last_name":"Lovelace"}`},
		{name: "missing account_id", body: `{"join_token":"jrt_abc","first_name":"Ada","last_name":"Lovelace"}`},
		{name: "missing first_name", body: `{"join_token":"jrt_abc","account_id":"555","last_name":"Lovelace"}`},
		{name: "missing last_name", body: `{"join_token":"jrt_abc","account_id":"555","first_name":"Ada"}`},
		{name: "join_token with a path", body: `{"join_token":"../../v1/accounts","account_id":"555","first_name":"Ada","last_name":"Lovelace"}`},
		{name: "account_id not a number", body: `{"join_token":"jrt_abc","account_id":"1 OR 1","first_name":"Ada","last_name":"Lovelace"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolatedHome(t)
			server := newJoinSignupServer(t, "single")

			_, _, err := executeCommand("auth", "signup", "join", "--api-url", server.URL, "--json", tc.body)
			if err == nil {
				t.Fatal("expected a validation error")
			}
			if len(server.paths) != 0 {
				t.Error("an invalid request must not reach the server")
			}
		})
	}
}

func TestAuthSignupJoin_DryRun(t *testing.T) {
	isolatedHome(t)
	server := newJoinSignupServer(t, "single")

	stdout, _, err := executeCommand("auth", "signup", "join", "--api-url", server.URL, "--dry-run", "--json", joinRequestBody)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(server.paths) != 0 {
		t.Errorf("dry run must send nothing, sent %v", server.paths)
	}
	if !strings.Contains(stdout, `"dry_run": true`) && !strings.Contains(stdout, `"dry_run":true`) {
		t.Errorf("expected a dry-run description, got %s", stdout)
	}
}

func assertJSONEqual(t *testing.T, what string, want, got map[string]any) {
	t.Helper()
	w, _ := json.Marshal(want)
	g, _ := json.Marshal(got)
	if string(w) != string(g) {
		t.Errorf("%s:\n got %s\nwant %s", what, g, w)
	}
}
