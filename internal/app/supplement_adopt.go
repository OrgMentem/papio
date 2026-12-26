// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

var (
	// ErrSupplementLimit reports a job that already holds as many
	// browser-captured supplements, or as many bytes of them, as one job may.
	ErrSupplementLimit = errors.New("supplement limit reached")
	// ErrSupplementDuplicate reports bytes the job already holds: the publisher
	// served the paper itself, or one file under two links.
	ErrSupplementDuplicate = errors.New("supplement already held")
)

// supplementLandingWait bounds the wait for a file the browser reported before
// its final rename was visible here.
const supplementLandingWait = 2 * time.Second

// SupplementAllowance returns how many more supplements, and how many more
// bytes of them, one job may take from the browser. Supplements a person added
// count too.
func (s *Service) SupplementAllowance(ctx context.Context, jobID string) (count, bytes int64, err error) {
	components, err := s.Jobs.Components(ctx, jobID)
	if err != nil {
		return 0, 0, err
	}
	count, bytes = config.MaxSupplementsPerJob, config.MaxSupplementBytesPerJob
	for _, component := range components {
		if component.Role != job.ComponentSupplement {
			continue
		}
		held, err := s.Jobs.GetArtifact(ctx, component.SHA256)
		if err != nil {
			return 0, 0, err
		}
		count--
		if held != nil {
			bytes -= held.SizeBytes
		}
	}
	return max(count, 0), max(bytes, 0), nil
}

// AdoptBrowserSupplement files one PDF the browser steered into the job's
// components landing directory as a `supplement` component. It applies the
// checks AdoptComponent applies plus the per-job ceilings, and like it asserts
// no identity and moves no job state. The landing copy is removed whatever the
// outcome: the job's own artifact is already stored.
func (s *Service) AdoptBrowserSupplement(ctx context.Context, jobID, filename string) error {
	if !plainFileName(filename) {
		return fmt.Errorf("%w: %q is not a file name", ErrComponentPath, filename)
	}
	row, err := s.componentJob(ctx, jobID, job.ComponentSupplement)
	if err != nil {
		return err
	}
	landed, info, err := s.awaitLandedSupplement(ctx, jobID, filename)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(landed) }()
	count, bytes, err := s.SupplementAllowance(ctx, jobID)
	if err != nil {
		return err
	}
	limit := min(bytes, s.Config.Fetch.MaxBytes)
	if count == 0 || info.Size() > limit {
		return fmt.Errorf("%w: job %s may take %d more supplements and %d more bytes", ErrSupplementLimit, jobID, count, limit)
	}
	sha, err := fileSHA256(landed)
	if err != nil {
		return err
	}
	components, err := s.Jobs.Components(ctx, jobID)
	if err != nil {
		return err
	}
	for _, component := range components {
		if component.SHA256 == sha {
			return fmt.Errorf("%w as %s", ErrSupplementDuplicate, component.Role)
		}
	}
	return s.adoptComponentFile(ctx, row, landed, job.ComponentSupplement, limit)
}

// awaitLandedSupplement finds the reported file inside the job's components
// directory under any adoption root, with the same confinement as main
// adoption, waiting briefly for the browser's rename.
func (s *Service) awaitLandedSupplement(ctx context.Context, jobID, filename string) (string, fs.FileInfo, error) {
	deadline := time.Now().Add(supplementLandingWait)
	for {
		path, info, err := s.landedSupplement(jobID, filename)
		if err == nil || !errors.Is(err, fs.ErrNotExist) || time.Now().After(deadline) {
			return path, info, err
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *Service) landedSupplement(jobID, filename string) (string, fs.FileInfo, error) {
	roots, err := s.resolveAdoptionRoots(jobID)
	if err != nil {
		return "", nil, err
	}
	var last error
	for _, root := range roots {
		// The directory itself must be a real one: resolving a symlink here
		// would move the confinement root somewhere the browser never wrote.
		dir := filepath.Join(root, protocol.SupplementComponentsDir)
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			last = err
			continue
		}
		if !dirInfo.IsDir() {
			last = fmt.Errorf("%w: the components landing path is not a directory", ErrComponentPath)
			continue
		}
		path, info, err := confineStagedFile(dir, filename, ErrComponentPath)
		if err == nil {
			return path, info, nil
		}
		last = err
	}
	return "", nil, last
}
