package ciohome

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDir(t *testing.T) {
	custom := t.TempDir()
	t.Setenv("CIO_HOME", custom)
	if got, err := Dir(); err != nil || got != custom {
		t.Fatalf("with CIO_HOME, Dir() = %q, %v; want %q", got, err, custom)
	}

	home := t.TempDir()
	t.Setenv("CIO_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got, err := Dir(); err != nil || got != filepath.Join(home, ".cio") {
		t.Fatalf("without CIO_HOME, Dir() = %q, %v; want ~/.cio", got, err)
	}
}

// fallbacks points the two fallback roots at folders the test controls.
func fallbacks(t *testing.T, userCache, temp string) {
	t.Helper()
	oldUser, oldTemp := userCacheDir, tempDir
	t.Cleanup(func() { userCacheDir, tempDir = oldUser, oldTemp })
	userCacheDir = func() (string, error) { return userCache, nil }
	tempDir = func() string { return temp }
}

// readOnlyDir returns a folder the test user can't write.
func readOnlyDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs POSIX permissions enforced for a non-root user")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

func TestCacheDirUsesHomeWhenWritable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CIO_HOME", home)
	fallbacks(t, t.TempDir(), t.TempDir())
	got, err := CacheDir("specs")
	if err != nil || got != filepath.Join(home, "cache", "specs") {
		t.Fatalf("CacheDir = %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(got); len(entries) != 0 {
		t.Fatalf("write check left files behind: %v", entries)
	}
}

func TestCacheDirFallsBackInOrder(t *testing.T) {
	ro := readOnlyDir(t)
	t.Setenv("CIO_HOME", filepath.Join(ro, ".cio"))

	userCache, temp := t.TempDir(), t.TempDir()
	fallbacks(t, userCache, temp)
	if got, err := CacheDir("specs"); err != nil || got != filepath.Join(userCache, "cio", "specs") {
		t.Fatalf("with a read-only home, CacheDir = %q, %v; want the user cache folder", got, err)
	}

	fallbacks(t, filepath.Join(ro, "Caches"), temp)
	got, err := CacheDir("specs")
	if err != nil || got != filepath.Join(temp, tempRootName(), "specs") {
		t.Fatalf("with no user cache folder either, CacheDir = %q, %v; want the temp folder", got, err)
	}
	info, err := os.Stat(filepath.Join(temp, tempRootName()))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("temp root mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}
	if entries, _ := os.ReadDir(ro); len(entries) != 0 {
		t.Fatalf("wrote into the read-only home: %v", entries)
	}
}

func TestCacheDirReusesItsOwnTempRoot(t *testing.T) {
	ro := readOnlyDir(t)
	t.Setenv("CIO_HOME", filepath.Join(ro, ".cio"))
	temp := t.TempDir()
	fallbacks(t, filepath.Join(ro, "Caches"), temp)
	if err := os.Mkdir(filepath.Join(temp, tempRootName()), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := CacheDir("skills"); err != nil {
		t.Fatalf("a root this user owns that others can't write should be used, got %v", err)
	}
}

func TestCacheDirRefusesAnUnsafeTempRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, root string)
	}{
		{"writable by others", func(t *testing.T, root string) {
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(root, 0o777); err != nil {
				t.Fatal(err)
			}
		}},
		{"a symlink", func(t *testing.T, root string) {
			if err := os.Symlink(t.TempDir(), root); err != nil {
				t.Fatal(err)
			}
		}},
		{"a file", func(t *testing.T, root string) {
			if err := os.WriteFile(root, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ro := readOnlyDir(t)
			t.Setenv("CIO_HOME", filepath.Join(ro, ".cio"))
			temp := t.TempDir()
			fallbacks(t, filepath.Join(ro, "Caches"), temp)
			root := filepath.Join(temp, tempRootName())
			tc.plant(t, root)

			got, err := CacheDir("skills")
			if !errors.Is(err, ErrCacheUnavailable) {
				t.Fatalf("CacheDir = %q, %v; want ErrCacheUnavailable", got, err)
			}
			if _, err := os.Lstat(filepath.Join(root, "skills")); err == nil {
				t.Errorf("created a cache folder inside the unsafe root")
			}
		})
	}
}

func TestCacheDirReportsUnavailableWhenEverythingIsReadOnly(t *testing.T) {
	ro := readOnlyDir(t)
	t.Setenv("CIO_HOME", filepath.Join(ro, ".cio"))
	fallbacks(t, filepath.Join(ro, "Caches"), filepath.Join(ro, "tmp"))

	_, err := CacheDir("funds")
	if !errors.Is(err, ErrCacheUnavailable) || !strings.Contains(err.Error(), "CIO_HOME") {
		t.Fatalf("err = %v; want ErrCacheUnavailable naming CIO_HOME", err)
	}
	if entries, _ := os.ReadDir(ro); len(entries) != 0 {
		t.Fatalf("wrote into a read-only folder: %v", entries)
	}
}

func TestCanWriteCreatesNothing(t *testing.T) {
	parent := t.TempDir()
	missing := filepath.Join(parent, ".cio", "cache")
	if err := CanWrite(missing); err != nil {
		t.Fatalf("CanWrite = %v; want nil for a missing folder under a writable parent", err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("CanWrite left files behind: %v", entries)
	}
}
