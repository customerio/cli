// Package ciohome resolves where the CLI keeps its files.
//
// The CLI's home is $CIO_HOME, or ~/.cio when CIO_HOME is unset. The config
// file lives there unless CIO_CONFIG names another file, and the caches live
// in its cache folder.
//
// The caches (API specs, skills and the funds-check throttle) can all be
// downloaded or rebuilt, so when the home can't be written, such as a sandbox
// with a read-only home directory, CacheDir falls back to the user cache
// folder and then to a per-user folder in the temp directory. The config file
// and credentials never move out of the home.
package ciohome

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const envHome = "CIO_HOME"

// ErrCacheUnavailable reports that no cache folder could be created or
// written. The funds check skips itself on it; spec and skills downloads,
// which need a cache, return it.
var ErrCacheUnavailable = errors.New("cache unavailable")

// Dir returns the CLI's home directory: $CIO_HOME, or ~/.cio.
func Dir() (string, error) {
	if v := os.Getenv(envHome); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w (set %s to a writable directory)", err, envHome)
	}
	return filepath.Join(home, ".cio"), nil
}

// These are variables so tests can point the fallbacks at folders they
// control.
var (
	userCacheDir = os.UserCacheDir
	tempDir      = os.TempDir
)

// CacheDir returns a writable folder for the cache called name, such as
// "specs", creating it if needed. It tries, in order:
//
//  1. the home's cache folder: $CIO_HOME/cache/<name> or ~/.cio/cache/<name>
//  2. the user cache folder: os.UserCacheDir()/cio/<name>
//  3. a per-user folder in the temp directory: os.TempDir()/cio-<uid>/<name>
//
// The CLI creates each fallback root with mode 0700 and uses one that already
// exists only if it is a real folder (not a symlink) that the current user
// owns and no one else can write to. Another user could otherwise create the
// shared temp folder first and plant specs or skills the CLI would trust.
// When every folder fails, the error wraps ErrCacheUnavailable.
func CacheDir(name string) (string, error) {
	var errs []error
	home, err := Dir()
	if err == nil {
		dir := filepath.Join(home, "cache", name)
		if err = EnsureWritable(dir); err == nil {
			return dir, nil
		}
	}
	errs = append(errs, err)
	for _, root := range fallbackRoots() {
		dir, err := fallbackDir(root, name)
		if err == nil {
			return dir, nil
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("%w (set %s to a writable folder): %w", ErrCacheUnavailable, envHome, errors.Join(errs...))
}

// fallbackRoots lists the folders CacheDir tries after the home, in order.
func fallbackRoots() []string {
	var roots []string
	if dir, err := userCacheDir(); err == nil && dir != "" {
		roots = append(roots, filepath.Join(dir, "cio"))
	}
	if dir := tempDir(); dir != "" {
		roots = append(roots, filepath.Join(dir, tempRootName()))
	}
	return roots
}

// fallbackDir makes root (mode 0700) and root/name, and returns root/name
// once root passes the ownership check and a file can be written there.
func fallbackDir(root, name string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symlink", root)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", root)
	}
	if err := checkPrivate(root, info); err != nil {
		return "", err
	}
	dir := filepath.Join(root, name)
	if err := EnsureWritable(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// EnsureWritable creates dir and proves a file can be written in it. MkdirAll
// alone succeeds on an existing directory the process can't write to.
func EnsureWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return CanWrite(dir)
}

// CanWrite reports whether dir can be written without creating it: it tests
// dir, or its nearest existing parent when dir doesn't exist yet, by writing
// and removing a temporary file. Commands that only report status use it so
// they leave the disk as they found it.
func CanWrite(dir string) error {
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			f, err := os.CreateTemp(dir, ".write-check-*")
			if err != nil {
				return err
			}
			return errors.Join(f.Close(), os.Remove(f.Name()))
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			return err
		}
		dir = parent
	}
}
