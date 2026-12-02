//go:build !windows

package ciohome

import (
	"io/fs"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeInfo) Name() string       { return "cio" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return true }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

// A test can't chown a folder to another user, so this checks the owner test
// on a stat result directly.
func TestCheckPrivateRefusesAnotherUsersRoot(t *testing.T) {
	me := uint32(os.Getuid())
	if err := checkPrivate("/tmp/cio", fakeInfo{mode: fs.ModeDir | 0o700, uid: me}); err != nil {
		t.Fatalf("own 0700 root: %v", err)
	}
	err := checkPrivate("/tmp/cio", fakeInfo{mode: fs.ModeDir | 0o700, uid: me + 1})
	if err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("another user's root: err = %v; want an ownership error", err)
	}
	if err := checkPrivate("/tmp/cio", fakeInfo{mode: fs.ModeDir | 0o770, uid: me}); err == nil {
		t.Fatal("a group-writable root should be refused")
	}
}
