package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// readOnlyHome points HOME at a directory the test user can't write, so
// ~/.cio can't be created, and points the temp directory at a fresh folder so
// the cache fallback stays inside the test. It returns that temp folder.
func readOnlyHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs POSIX permissions enforced for a non-root user")
	}
	tmp := t.TempDir()
	home := t.TempDir()
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "") // so os.UserCacheDir is under the read-only HOME
	t.Setenv("TMPDIR", tmp)
	t.Setenv("CIO_HOME", "")
	t.Setenv("CIO_CONFIG", "")
	return tmp
}

// tempCacheRoot is where the CLI caches under tmp when the home is read-only.
func tempCacheRoot(tmp string) string {
	return filepath.Join(tmp, fmt.Sprintf("cio-%d", os.Getuid()))
}

func TestAPI_ReadOnlyHomeCachesSpecsInTheTempDir(t *testing.T) {
	server := newPreflightServer(t)
	tmp := readOnlyHome(t)

	for i := range 2 {
		_, stderr, err := executeCommand("api", "/v1/environments/456/campaigns", "--api-url", server.URL)
		if err != nil {
			t.Fatalf("request %d: %v\nstderr: %s", i+1, err, stderr)
		}
		if stderr != "" {
			t.Errorf("request %d: expected no warnings, got %q", i+1, stderr)
		}
		want := 0
		if i == 0 {
			want = 2 // a cold cache downloads both specs once
		}
		if got := server.specFetches(); len(got) != want {
			t.Errorf("request %d: downloaded specs %v; want %d downloads", i+1, got, want)
		}
		server.forget()
	}
	if _, err := os.Stat(filepath.Join(tempCacheRoot(tmp), "specs")); err != nil {
		t.Errorf("expected the spec cache in the temp dir: %v", err)
	}
	if entries, _ := os.ReadDir(os.Getenv("HOME")); len(entries) != 0 {
		t.Errorf("wrote into the read-only home: %v", entries)
	}
}

func TestPrime_ReadOnlyHomeWarnsAboutCredentialsOnly(t *testing.T) {
	readOnlyHome(t)
	t.Setenv("CIO_TOKEN", "")

	stdout, _, err := executeCommand("prime")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(stdout, "## Warning: this environment limits the CLI") {
		t.Fatalf("prime should open with the warning, got: %.200s", stdout)
	}
	for _, want := range []string{"- The CLI can't save credentials", "CIO_HOME", "CIO_CONFIG"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("prime warning should mention %q", want)
		}
	}
	if strings.Contains(stdout, "Caching is off") {
		t.Errorf("prime should not warn about caching, which moves to the temp dir")
	}
}

func TestPrime_WritableHomeHasNoWarning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CIO_HOME", "")
	t.Setenv("CIO_CONFIG", "")
	t.Setenv("CIO_TOKEN", "")

	stdout, _, err := executeCommand("prime")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(stdout, "## Warning") {
		t.Errorf("prime warned in a writable home: %.200s", stdout)
	}
	// Checking writability must not create the CLI home.
	if entries, _ := os.ReadDir(os.Getenv("HOME")); len(entries) != 0 {
		t.Errorf("prime wrote into the home: %v", entries)
	}
}

func TestAuthSignupVerify_ReadOnlyHomeCreatesNoAccount(t *testing.T) {
	readOnlyHome(t)
	t.Setenv("CIO_TOKEN", "")
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected", http.StatusTeapot)
	}))
	defer server.Close()

	var err error
	stderr := captureStderr(t, func() {
		_, _, err = executeCommand("auth", "signup", "verify",
			"--api-url", server.URL,
			"--json", `{"email":"agent+demo@example.com","code":"123456","company_name":"Acme","first_name":"Ada","last_name":"Lovelace","data_center":"us"}`)
	})
	if err == nil {
		t.Fatal("expected an error when credentials can't be saved")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("sent %d requests; verify must not create an account it can't save", n)
	}
	for _, want := range []string{"No account was created", "CIO_HOME"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr should contain %q: %s", want, stderr)
		}
	}
}

func TestAuthStatus_ReadOnlyHomeWarnsAboutSavingCredentials(t *testing.T) {
	readOnlyHome(t)
	t.Setenv("CIO_TOKEN", "")

	var stderr string
	captureStderr(t, func() {
		_, stderr, _ = executeCommand("auth", "status")
	})
	if !strings.Contains(stderr, "CONFIG_NOT_WRITABLE") {
		t.Errorf("stderr should carry CONFIG_NOT_WRITABLE: %s", stderr)
	}
}

func TestSend_ReadOnlyHomeThrottlesTheFundsCheckInTheTempDir(t *testing.T) {
	server := setupFundsTest(t, "sa_live_funds")
	tmp := readOnlyHome(t)

	stdout, stderr, err := sendEmail()
	expectSendSucceeded(t, stdout, stderr, err)
	first := len(server.requests())
	if first == 0 {
		t.Fatal("expected the first send to check the wallet")
	}
	if _, err := os.Stat(filepath.Join(tempCacheRoot(tmp), "funds")); err != nil {
		t.Errorf("expected the funds cache in the temp dir: %v", err)
	}

	stdout, stderr, err = sendEmail()
	expectSendSucceeded(t, stdout, stderr, err)
	if got := server.requests(); len(got) != first {
		t.Errorf("expected the hourly throttle to skip the second check, got %v", got[first:])
	}
}
