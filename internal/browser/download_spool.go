// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"papio/internal/job"
)

// Some browser launchers isolate downloads per process and replace the
// extension's suggested path with Chrome's download GUID. The native host
// declares that private directory once. No scan, URL matching or basename
// fallback: only a holder's download_complete can select a file inside it.
type downloadSpool struct {
	path string
	info os.FileInfo
}

var downloadGUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func privateDownloadSpool(path string) *downloadSpool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil
	}
	return &downloadSpool{path: path, info: info}
}

func (b *Bridge) landSpooledDownload(ctx context.Context, jobID string, d pendingBrowserDownload) error {
	if !downloadGUID.MatchString(d.Filename) || d.SizeBytes < 1 || d.SizeBytes > b.cfg.Fetch.MaxBytes {
		return errNativeSource
	}
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return err
	}
	switch row.State {
	case job.StateQueued, job.StateResolving, job.StateFetching, job.StateAwaitingHuman:
	default:
		// A replay after promotion must not recreate a collected landing.
		return nil
	}
	if limit := row.Policy.FetchMaxBytes; limit > 0 && d.SizeBytes > limit {
		return errNativeSource
	}
	source, err := os.OpenRoot(d.Spool.path)
	if err != nil {
		return errNativeSource
	}
	defer source.Close()
	dir, err := source.Stat(".")
	if err != nil || !os.SameFile(dir, d.Spool.info) || dir.Mode().Perm()&0o077 != 0 {
		return errNativeSource
	}
	before, err := source.Lstat(d.Filename)
	if err != nil || !before.Mode().IsRegular() || before.Size() != d.SizeBytes {
		return errNativeSource
	}
	in, err := source.Open(d.Filename)
	if err != nil {
		return errNativeSource
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !sameAdoptionFile(before, opened) || !nativeSingleLink(in, opened) {
		return errNativeSource
	}
	if err := os.Mkdir(b.cfg.EffectiveAdoptionRoot(), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return errNativeSource
	}
	root, err := openNativeRecoveryRoot(b.cfg)
	if err != nil {
		return err
	}
	defer root.close()
	// Leave the original to its owner. The usual ingestion path still checks
	// the work, provenance and winning attempt before accepting the copy.
	return root.publishFrom(ctx, jobID, d.Filename, d.SizeBytes, in, func() bool {
		current, err := source.Lstat(d.Filename)
		return err == nil && sameAdoptionFile(before, current) && nativeSingleLink(in, current)
	})
}
