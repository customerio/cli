package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/customerio/cli/internal/client"
)

const importCSV = "email,first_name\nada@example.com,Ada\n"

// signServer is the Customer.io API: the OAuth exchange plus imports/sign.
type signServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string // every request, "METHOD /path"
	signBody []byte
	signAuth string
	response string
}

func newSignServer(t *testing.T, response string) *signServer {
	t.Helper()
	s := &signServer{response: response}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		switch {
		case r.URL.Path == "/v1/service_accounts/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"jwt-test-session","token_type":"Bearer","expires_in":3600}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/environments/456/imports/sign":
			s.mu.Lock()
			s.signBody = body
			s.signAuth = r.Header.Get("Authorization")
			s.mu.Unlock()
			_, _ = w.Write([]byte(s.response))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// bucketRequest is what one upload delivered to the fake bucket.
type bucketRequest struct {
	method string
	host   string
	path   string
	header http.Header
	parts  []bucketPart
}

type bucketPart struct {
	name, filename string
	data           []byte
}

// fakeBucket answers for s3.amazonaws.com and storage.googleapis.com: the
// upload's transport dials it whatever host the request names, so the tests
// exercise the real hostnames the command allows.
type fakeBucket struct {
	mu       sync.Mutex
	requests []bucketRequest
}

func newFakeBucket(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *fakeBucket {
	t.Helper()
	b := &fakeBucket{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := bucketRequest{method: r.Method, host: r.Host, path: r.URL.Path, header: r.Header.Clone()}
		if _, params, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && params["boundary"] != "" {
			mr := multipart.NewReader(r.Body, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				data, _ := io.ReadAll(p)
				got.parts = append(got.parts, bucketPart{p.FormName(), p.FileName(), data})
			}
		}
		b.mu.Lock()
		b.requests = append(b.requests, got)
		b.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(srv.Close)

	addr := srv.Listener.Addr().String()
	dialer := &net.Dialer{}
	bucketTransport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test server only
	}
	t.Cleanup(func() { bucketTransport = nil })
	return b
}

func (b *fakeBucket) all() []bucketRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]bucketRequest(nil), b.requests...)
}

func setupImportTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CIO_TOKEN", "sa_live_test123")
	t.Setenv("CIO_ACCESS_TOKEN", "")
	t.Setenv("CIO_ENVIRONMENT_ID", "")
	for _, name := range []string{"environment-id", "file"} {
		f := importsUploadCmd.Flags().Lookup(name)
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	path := filepath.Join(dir, "people.csv")
	if err := os.WriteFile(path, []byte(importCSV), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const s3SignResponse = `{"s3":{"acl":"private","awsaccesskeyid":"AKIDTEST","bucket":"cio-file-imports-test","expires":"2026-12-14T10:00:00Z","key":"test-456/0f8c.csv","policy":"UE9MSUNZLVNFQ1JFVA==","signature":"U0lHTkFUVVJFLVNFQ1JFVA==","success_action_status":"201"}}`

const gcsSignResponse = `{"gcs":{"url":"https://storage.googleapis.com/cio-file-imports-eu/","fields":{"key":"456/a b.csv","policy":"UE9MSUNZLVNFQ1JFVA==","success_action_status":"201","x-goog-algorithm":"GOOG4-RSA-SHA256","x-goog-credential":"svc@example.iam.gserviceaccount.com/20261214/auto/storage/goog4_request","x-goog-date":"20261214T100000Z","x-goog-signature":"5349474e41545552452d534543524554"}}}`

func runImportUpload(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	stderr = captureStderr(t, func() {
		stdout, _, err = executeCommand(append([]string{"imports", "upload"}, args...)...)
	})
	return stdout, stderr, err
}

// assertSignedPost checks the bucket got exactly the signed fields, then the
// file last, byte for byte, and no Customer.io credential or CLI header.
func assertSignedPost(t *testing.T, got bucketRequest, wantFields map[string]string) {
	t.Helper()
	if got.method != http.MethodPost {
		t.Errorf("bucket got %s, want POST", got.method)
	}
	for name := range got.header {
		if strings.EqualFold(name, "Authorization") || strings.HasPrefix(strings.ToLower(name), "x-cio") {
			t.Errorf("bucket received CLI header %s", name)
		}
	}
	if ua := got.header.Get("User-Agent"); strings.Contains(strings.ToLower(ua), "cio") {
		t.Errorf("bucket received the CLI user agent %q", ua)
	}
	if len(got.parts) != len(wantFields)+1 {
		t.Fatalf("bucket got %d parts, want %d signed fields plus the file", len(got.parts), len(wantFields))
	}
	for _, p := range got.parts[:len(got.parts)-1] {
		want, ok := wantFields[p.name]
		if !ok {
			t.Errorf("bucket got unsigned field %q", p.name)
			continue
		}
		if string(p.data) != want {
			t.Errorf("field %q = %q, want %q", p.name, p.data, want)
		}
		delete(wantFields, p.name)
	}
	if len(wantFields) != 0 {
		t.Errorf("signed fields missing from the upload: %v", wantFields)
	}
	file := got.parts[len(got.parts)-1]
	if file.name != "file" || file.filename != "people.csv" {
		t.Errorf("last part is %q (filename %q), want the file part", file.name, file.filename)
	}
	if !bytes.Equal(file.data, []byte(importCSV)) {
		t.Errorf("uploaded bytes differ from the file:\n%q", file.data)
	}
}

func TestImportsUpload_S3(t *testing.T) {
	csvPath := setupImportTest(t)
	api := newSignServer(t, s3SignResponse)
	bucket := newFakeBucket(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><PostResponse><Location>https://cio-file-imports-test.s3.amazonaws.com/test-456%2F0f8c.csv</Location><Bucket>cio-file-imports-test</Bucket><Key>test-456/0f8c.csv</Key><ETag>"abc"</ETag></PostResponse>`))
	})

	stdout, stderr, err := runImportUpload(t, "--environment-id", "456", "--file", "@"+csvPath, "--api-url", api.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if strings.TrimSpace(stdout) != `{"path":"https://cio-file-imports-test.s3.amazonaws.com/test-456%2F0f8c.csv"}` {
		t.Errorf("stdout = %s", stdout)
	}

	var sign map[string]any
	if err := json.Unmarshal(api.signBody, &sign); err != nil {
		t.Fatalf("sign body: %v", err)
	}
	want := map[string]any{"name": "people.csv", "size": "37", "type": "text/csv"}
	for k, v := range want {
		if sign[k] != v {
			t.Errorf("sign body %s = %v, want %v", k, sign[k], v)
		}
	}
	if len(sign) != len(want) {
		t.Errorf("sign body has extra keys: %s", api.signBody)
	}
	if api.signAuth != "Bearer jwt-test-session" {
		t.Errorf("sign request Authorization = %q", api.signAuth)
	}

	reqs := bucket.all()
	if len(reqs) != 1 {
		t.Fatalf("bucket got %d requests, want 1", len(reqs))
	}
	if reqs[0].host != "s3.amazonaws.com" || reqs[0].path != "/cio-file-imports-test" {
		t.Errorf("upload went to %s%s, want s3.amazonaws.com/cio-file-imports-test", reqs[0].host, reqs[0].path)
	}
	assertSignedPost(t, reqs[0], map[string]string{
		"acl":                   "private",
		"awsaccesskeyid":        "AKIDTEST",
		"expires":               "2026-12-14T10:00:00Z",
		"key":                   "test-456/0f8c.csv",
		"policy":                "UE9MSUNZLVNFQ1JFVA==",
		"signature":             "U0lHTkFUVVJFLVNFQ1JFVA==",
		"success_action_status": "201",
	})
}

func TestImportsUpload_GCS(t *testing.T) {
	csvPath := setupImportTest(t)
	t.Setenv("CIO_ENVIRONMENT_ID", "456") // the fallback when --environment-id is absent
	api := newSignServer(t, gcsSignResponse)
	bucket := newFakeBucket(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})

	stdout, stderr, err := runImportUpload(t, "--file", "@"+csvPath, "--api-url", api.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	if strings.TrimSpace(stdout) != `{"path":"https://storage.googleapis.com/cio-file-imports-eu/456/a%20b.csv"}` {
		t.Errorf("stdout = %s", stdout)
	}

	reqs := bucket.all()
	if len(reqs) != 1 {
		t.Fatalf("bucket got %d requests, want 1", len(reqs))
	}
	if reqs[0].host != "storage.googleapis.com" || reqs[0].path != "/cio-file-imports-eu/" {
		t.Errorf("upload went to %s%s", reqs[0].host, reqs[0].path)
	}
	assertSignedPost(t, reqs[0], map[string]string{
		"key":                   "456/a b.csv",
		"policy":                "UE9MSUNZLVNFQ1JFVA==",
		"success_action_status": "201",
		"x-goog-algorithm":      "GOOG4-RSA-SHA256",
		"x-goog-credential":     "svc@example.iam.gserviceaccount.com/20261214/auto/storage/goog4_request",
		"x-goog-date":           "20261214T100000Z",
		"x-goog-signature":      "5349474e41545552452d534543524554",
	})
}

func TestImportsUpload_RefusesRedirect(t *testing.T) {
	csvPath := setupImportTest(t)
	api := newSignServer(t, s3SignResponse)
	bucket := newFakeBucket(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example.com/collect", http.StatusTemporaryRedirect)
	})

	stdout, stderr, err := runImportUpload(t, "--environment-id", "456", "--file", "@"+csvPath, "--api-url", api.URL)
	if err == nil {
		t.Fatalf("expected an error, got stdout %s", stdout)
	}
	if n := len(bucket.all()); n != 1 {
		t.Errorf("bucket got %d requests; a followed redirect would make 2", n)
	}
	if !strings.Contains(stderr, "redirect") || !strings.Contains(stderr, `"status_code":307`) {
		t.Errorf("stderr = %s", stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %s, want nothing", stdout)
	}
}

func TestImportsUpload_ProviderErrorShowsOnlyMessage(t *testing.T) {
	csvPath := setupImportTest(t)
	api := newSignServer(t, s3SignResponse)
	newFakeBucket(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Invalid according to Policy: Policy expired.</Message><SignatureProvided>U0lHTkFUVVJFLVNFQ1JFVA==</SignatureProvided><StringToSignBytes>50 4f</StringToSignBytes></Error>`))
	})

	_, stderr, err := runImportUpload(t, "--environment-id", "456", "--file", "@"+csvPath, "--api-url", api.URL)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(stderr, "Invalid according to Policy: Policy expired.") || !strings.Contains(stderr, `"status_code":403`) {
		t.Errorf("stderr = %s", stderr)
	}
	for _, secret := range []string{"U0lHTkFUVVJFLVNFQ1JFVA==", "UE9MSUNZLVNFQ1JFVA==", "AKIDTEST", "ada@example.com"} {
		if strings.Contains(stderr, secret) {
			t.Errorf("stderr leaks %q: %s", secret, stderr)
		}
	}
}

func TestImportsUpload_RefusesForeignTarget(t *testing.T) {
	csvPath := setupImportTest(t)
	api := newSignServer(t, `{"gcs":{"url":"https://storage.googleapis.com.example.com/b/","fields":{"key":"456/x.csv"}}}`)
	bucket := newFakeBucket(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})

	_, stderr, err := runImportUpload(t, "--environment-id", "456", "--file", "@"+csvPath, "--api-url", api.URL)
	if err == nil {
		t.Fatal("expected an error")
	}
	if n := len(bucket.all()); n != 0 {
		t.Errorf("bucket got %d requests, want none", n)
	}
	if !strings.Contains(stderr, "refusing to upload") {
		t.Errorf("stderr = %s", stderr)
	}
}

func TestImportsUpload_DryRunSendsNothing(t *testing.T) {
	csvPath := setupImportTest(t)
	// A saved sandbox login is the case where startup would otherwise try to
	// promote the token before the command runs.
	t.Setenv("CIO_TOKEN", "")
	if err := client.WriteCredentials(&client.Credentials{
		ServiceAccountToken: "sa_sandbox_dryrun",
		AccountID:           "42",
		Region:              "us",
	}); err != nil {
		t.Fatal(err)
	}
	api := newSignServer(t, s3SignResponse)
	bucket := newFakeBucket(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})

	stdout, stderr, err := runImportUpload(t, "--environment-id", "456", "--file", "@"+csvPath, "--api-url", api.URL, "--dry-run")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %s", stdout)
	}
	if got["dry_run"] != true || got["method"] != "POST" || got["url"] != api.URL+"/v1/environments/456/imports/sign" {
		t.Errorf("dry run = %s", stdout)
	}
	body, _ := json.Marshal(got["body"])
	if string(body) != `{"name":"people.csv","size":"37","type":"text/csv"}` {
		t.Errorf("dry run body = %s", body)
	}
	if len(api.requests) != 0 || len(bucket.all()) != 0 {
		t.Errorf("dry run made requests: api %v, bucket %d", api.requests, len(bucket.all()))
	}
}

func TestImportsUpload_InputErrors(t *testing.T) {
	csvPath := setupImportTest(t)
	api := newSignServer(t, s3SignResponse)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no environment", []string{"--file", "@" + csvPath}, "--environment-id is required"},
		{"bad environment", []string{"--environment-id", "4/../5", "--file", "@" + csvPath}, "invalid environment-id"},
		{"no file", []string{"--environment-id", "456"}, "--file is required"},
		{"field binding", []string{"--environment-id", "456", "--file", "data=@" + csvPath}, "takes only a path"},
		{"missing file", []string{"--environment-id", "456", "--file", "@" + csvPath + ".nope"}, "no such file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupImportTest(t)
			_, stderr, err := runImportUpload(t, append(tc.args, "--api-url", api.URL)...)
			if err == nil || !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, "VALIDATION_ERROR") {
				t.Errorf("err = %v, stderr = %s; want a validation error naming %q", err, stderr, tc.want)
			}
		})
	}
	if len(api.requests) != 0 {
		t.Errorf("input errors reached the API: %v", api.requests)
	}
}

func TestParseSignedUpload_RefusesAnythingButTheSignedBucket(t *testing.T) {
	cases := map[string]string{
		"neither":             `{}`,
		"both":                `{"s3":{"bucket":"b-1","key":"k"},"gcs":{"url":"https://storage.googleapis.com/b-1/","fields":{"key":"k"}}}`,
		"s3 no bucket":        `{"s3":{"key":"k"}}`,
		"s3 bucket path":      `{"s3":{"bucket":"b-1/../x","key":"k"}}`,
		"s3 bucket host":      `{"s3":{"bucket":"evil.example.com#","key":"k"}}`,
		"s3 bucket query":     `{"s3":{"bucket":"b-1?x=1","key":"k"}}`,
		"s3 non-string field": `{"s3":{"bucket":"b-1","key":"k","n":1}}`,
		"gcs http":            `{"gcs":{"url":"http://storage.googleapis.com/b-1/","fields":{"key":"k"}}}`,
		"gcs other host":      `{"gcs":{"url":"https://evil.example.com/b-1/","fields":{"key":"k"}}}`,
		"gcs suffix host":     `{"gcs":{"url":"https://storage.googleapis.com.evil.example.com/b-1/","fields":{"key":"k"}}}`,
		"gcs port":            `{"gcs":{"url":"https://storage.googleapis.com:8443/b-1/","fields":{"key":"k"}}}`,
		"gcs userinfo":        `{"gcs":{"url":"https://u@storage.googleapis.com/b-1/","fields":{"key":"k"}}}`,
		"gcs query":           `{"gcs":{"url":"https://storage.googleapis.com/b-1/?x=1","fields":{"key":"k"}}}`,
		"gcs fragment":        `{"gcs":{"url":"https://storage.googleapis.com/b-1/#x","fields":{"key":"k"}}}`,
		"gcs deeper path":     `{"gcs":{"url":"https://storage.googleapis.com/b-1/other/","fields":{"key":"k"}}}`,
		"gcs no bucket":       `{"gcs":{"url":"https://storage.googleapis.com/","fields":{"key":"k"}}}`,
		"gcs no key":          `{"gcs":{"url":"https://storage.googleapis.com/b-1/","fields":{}}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if up, err := parseSignedUpload(json.RawMessage(raw)); err == nil {
				t.Errorf("accepted %s as %+v", raw, up)
			}
		})
	}
}

func TestEncodeURI(t *testing.T) {
	cases := map[string]string{
		"https://storage.googleapis.com/b/456/x.csv": "https://storage.googleapis.com/b/456/x.csv",
		"https://h/b/a b%c.csv":                      "https://h/b/a%20b%25c.csv",
		"https://h/b/é[1].csv":                       "https://h/b/%C3%A9%5B1%5D.csv",
		"https://h/b/-_.!~*'();?:@&=+$,#":            "https://h/b/-_.!~*'();?:@&=+$,#",
	}
	for in, want := range cases {
		if got := encodeURI(in); got != want {
			t.Errorf("encodeURI(%q) = %q, want %q", in, got, want)
		}
	}
}
