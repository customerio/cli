//go:build windows

package ciohome

import "io/fs"

// tempRootName is the CLI's folder in the temp directory. On Windows,
// os.TempDir is already per user (%LOCALAPPDATA%\Temp), so no uid is needed.
func tempRootName() string {
	return "cio"
}

// checkPrivate accepts the root on Windows. Its fallbacks, the user cache
// folder and %TEMP%, are both inside the user's profile, which other
// non-admin users can't write to, and Go reports no owner to compare.
func checkPrivate(string, fs.FileInfo) error {
	return nil
}
