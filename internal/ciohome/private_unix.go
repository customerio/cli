//go:build !windows

package ciohome

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// tempRootName is the CLI's folder in the shared temp directory. The uid
// keeps one user's folder from colliding with another's.
func tempRootName() string {
	return fmt.Sprintf("cio-%d", os.Getuid())
}

// checkPrivate refuses a fallback root another user owns or can write to.
func checkPrivate(root string, info fs.FileInfo) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is owned by uid %d, not the current user", root, st.Uid)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s can be written by other users (mode %o)", root, info.Mode().Perm())
	}
	return nil
}
