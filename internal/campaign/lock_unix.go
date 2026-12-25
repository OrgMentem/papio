// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
//go:build !windows

package campaign

import (
	"errors"
	"os"
	"syscall"
)

// tryLock takes the same advisory lock the campaign commands take, without
// blocking: a blocked flock cannot be cancelled and would hold up a daemon
// that is stopping. locked is false while another process holds it.
func tryLock(path string) (unlock func(), locked bool, err error) {
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, false, err
	}
	file := os.NewFile(uintptr(fd), path)
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, false, errors.New("campaign lock must be a regular file")
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { _ = file.Close() }, true, nil
}
