//go:build unix

package cmd

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestImportsUpload_RefusesFIFOWithoutOpeningIt(t *testing.T) {
	setupImportTest(t)
	api := newSignServer(t, s3SignResponse)
	fifo := filepath.Join(t.TempDir(), "people.csv")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	type result struct {
		stderr string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		_, stderr, err := runImportUpload(t, "--environment-id", "456", "--file", "@"+fifo, "--api-url", api.URL)
		done <- result{stderr, err}
	}()

	select {
	case got := <-done:
		if got.err == nil || !strings.Contains(got.stderr, "VALIDATION_ERROR") || !strings.Contains(got.stderr, "is not a regular file") {
			t.Errorf("err = %v, stderr = %s; want a validation error that the file is not a regular file", got.err, got.stderr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command blocked on a FIFO with no writer")
	}
	if len(api.requests) != 0 {
		t.Errorf("a FIFO reached the API: %v", api.requests)
	}
}
