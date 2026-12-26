// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"papio/internal/job"
)

const (
	retentionBatch   = 50
	forgottenRescrub = 24 * time.Hour
)

// ForgetJob only removes private temporary files after the tombstone commits.
func (s *Service) ForgetJob(ctx context.Context, jobID string, opts job.ForgetOptions) (job.ForgetResult, error) {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return job.ForgetResult{}, err
	}
	if !job.Terminal(row.State) {
		if !opts.Before.IsZero() {
			return job.ForgetResult{}, job.ErrConflict
		}
		if err := s.CancelJob(ctx, jobID, job.TerminalReasonCancelledByUser); err != nil {
			return job.ForgetResult{}, err
		}
	}
	result, err := s.Jobs.ForgetJob(ctx, jobID, opts)
	if err != nil {
		return result, err
	}
	if !job.Terminal(row.State) {
		result.PreviousState = row.State
	}
	if err := s.cleanForgotten(jobID); err != nil {
		log.Printf("papio: cleaning forgotten job %s: %v", jobID, err)
	}
	return result, nil
}

func (s *Service) cleanForgotten(id string) error {
	if !plainFileName(id) {
		return fmt.Errorf("invalid job id %q", id)
	}
	root, err := os.OpenRoot(s.Config.DataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	var errs []error
	for _, dir := range []string{"quarantine", suppliedPDFDirName, componentStagingDirName} {
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.IsDir() {
			errs = append(errs, fmt.Errorf("not a private staging directory: %s", dir))
			continue
		}
		errs = append(errs, root.RemoveAll(filepath.Join(dir, id)))
	}
	return errors.Join(errs...)
}

// RetentionSweeper is the maintenance runner that finishes interrupted
// removals and applies the [retention] policy.
type RetentionSweeper struct {
	svc *Service
	// started is set once the first pass repeated the file cleanup of recent
	// tombstones. Only a restart can have interrupted that cleanup.
	started bool
}

// RetentionSweeper returns the runner. It satisfies daemon.MaintenanceRunner
// without importing that package.
func (s *Service) RetentionSweeper() *RetentionSweeper { return &RetentionSweeper{svc: s} }

// RunDue performs one bounded pass.
func (r *RetentionSweeper) RunDue(ctx context.Context) error {
	if r == nil || r.svc == nil || r.svc.Jobs == nil {
		return nil
	}
	s := r.svc
	var errs []error
	errs = append(errs, r.repair(ctx))

	now := s.Now()
	if days := s.Config.Retention.HistoryDays; days > 0 {
		before := now.AddDate(0, 0, -days)
		due, err := s.Jobs.ExpiredHistory(ctx, before, retentionBatch)
		errs = append(errs, err)
		for _, id := range due {
			if _, err := s.ForgetJob(ctx, id, job.ForgetOptions{Before: before}); err != nil && !errors.Is(err, job.ErrConflict) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *RetentionSweeper) repair(ctx context.Context) error {
	s := r.svc
	recent, err := s.Jobs.RecentlyForgotten(ctx, s.Now().Add(-forgottenRescrub))
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range recent {
		errs = append(errs, s.Jobs.RescrubForgotten(ctx, id))
		if !r.started {
			errs = append(errs, s.cleanForgotten(id))
		}
	}
	r.started = true
	return errors.Join(errs...)
}
