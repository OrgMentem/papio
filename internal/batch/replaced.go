// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"time"
)

// Manifests are replaced by rename while another process may be reading them:
// `campaign status` polls while the daemon submits. Windows refuses either side
// for the instant the two overlap, so each waits it out.

// OpenReplaced opens a file that is replaced by rename.
func OpenReplaced(path string) (file *os.File, err error) {
	err = waitForSharing(func() error {
		file, err = os.Open(path)
		return err
	})
	return file, err
}

// ReplaceFile renames temporary over path, which a reader may hold open.
func ReplaceFile(temporary, path string) error {
	return waitForSharing(func() error { return os.Rename(temporary, path) })
}

// waitForSharing retries op for up to half a second while Windows reports that
// another handle is in the way: ERROR_ACCESS_DENIED (5) for a rename or a file
// being replaced, ERROR_SHARING_VIOLATION (32) for an open.
func waitForSharing(op func() error) error {
	for attempt := 0; ; attempt++ {
		err := op()
		if attempt == 100 || runtime.GOOS != "windows" || !errors.Is(err, syscall.Errno(5)) && !errors.Is(err, syscall.Errno(32)) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
