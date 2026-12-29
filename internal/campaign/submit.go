// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package campaign

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

// Reasons a campaign may not submit its next chunk. None of them is a failure
// of the chunk itself.
var (
	ErrPaused        = errors.New("campaign is paused; resume it before running")
	ErrPolicyChanged = errors.New("campaign ownership configuration changed; restore the original source configuration before submission")
	// ErrModeNarrowed holds unattended submission while the configuration on
	// disk permits less than the one the daemon runs with.
	ErrModeNarrowed = errors.New("the configuration on disk has a narrower access_mode than the running daemon; run `papio daemon stop` and the campaign continues under the new mode")
)

// WindowFullError means unfinished works leave no room for the next chunk.
type WindowFullError struct{ Active int }

func (e *WindowFullError) Error() string {
	return fmt.Sprintf("campaign has %d active works; next chunk would exceed window %d", e.Active, Window)
}

// PolicyMatches refuses a configuration other than the one the campaign was
// staged against, because ownership would be judged from other sources.
func PolicyMatches(cfg config.Config, manifest *Manifest) error {
	if cfg.LibraryFingerprint() != manifest.LibraryFingerprint || cfg.Zotio.Executable != manifest.ZotioExecutable {
		return ErrPolicyChanged
	}
	return nil
}

// SubmitOptions is the fixed batch policy of every chunk of the campaign.
func SubmitOptions(cfg config.Config, manifest *Manifest) batch.SubmitOptions {
	autoImport := false
	created, _ := time.Parse(time.RFC3339Nano, manifest.CreatedAt)
	return batch.SubmitOptions{IdentityScope: manifest.ID, AutoImport: &autoImport, Collection: manifest.Collection, Tags: manifest.Tags, Resolver: manifest.Resolver, Label: manifest.ID, Holdings: strings.TrimSpace(cfg.Zotio.Executable) == "" && len(cfg.Library.Sources) > 0, LibraryFingerprint: manifest.LibraryFingerprint, Now: created}
}

// Progress counts the distinct jobs the submitted chunks hold. Active jobs fill
// the window. Waiting jobs are parked on a person: they release their place in
// the window, so one sign-in or review does not stop a campaign, and they are
// not finished.
type Progress struct {
	Jobs    int
	Active  int
	Waiting int
}

// CountJobs reads the current state of every job the campaign submitted. It
// fails rather than guess when a job cannot be read.
func CountJobs(ctx context.Context, caller batch.Caller, dataDir string, manifest *Manifest) (Progress, error) {
	var ids []string
	seen := map[string]bool{}
	for _, chunk := range manifest.Chunks {
		if chunk.State == ChunkPending {
			continue
		}
		stored, err := batch.Load(dataDir, chunk.BatchID)
		if errors.Is(err, batch.ErrManifestNotFound) && chunk.State == ChunkInflight {
			continue
		}
		if err != nil {
			return Progress{}, err
		}
		if stored.ID != chunk.BatchID || len(stored.Works) != chunk.End-chunk.Start {
			return Progress{}, errors.New("campaign batch does not match its chunk")
		}
		for _, item := range stored.Works {
			if chunk.State == ChunkAcknowledged && item.JobID == "" && item.Status != "skipped_owned" && item.Status != "submission_failed" {
				return Progress{}, errors.New("campaign batch is missing a submission receipt")
			}
			if item.JobID != "" && !seen[item.JobID] {
				seen[item.JobID] = true
				ids = append(ids, item.JobID)
			}
		}
	}
	progress := Progress{Jobs: len(ids)}
	for page := range slices.Chunk(ids, job.StatesLimit) {
		var reply struct {
			States map[string]string `json:"states"`
		}
		if err := caller.Call(ctx, "jobs.states_v1", map[string]any{"job_ids": page}, &reply); err != nil {
			return Progress{}, err
		}
		for _, id := range page {
			switch state, ok := reply.States[id]; {
			case !ok:
				return Progress{}, errors.New("campaign job is missing; refusing to advance")
			case state == job.StateAwaitingHuman || state == job.StateNeedsReview:
				progress.Waiting++
			case !job.Terminal(state):
				progress.Active++
			}
		}
	}
	return progress, nil
}

// Step is the outcome of submitting one chunk.
type Step struct {
	Chunk  int
	Works  int
	Output *batch.SubmitOutput
	// SubmitErr leaves the chunk inflight, to be finished by a later run.
	SubmitErr error
	// PersistErr means jobs may exist that the manifest does not acknowledge.
	PersistErr error
}

// Err joins what went wrong with the chunk.
func (s *Step) Err() error { return errors.Join(s.PersistErr, s.SubmitErr) }

// SubmitNext submits at most one chunk within the active-work window. It
// returns a nil step when every chunk is acknowledged, and an error when it
// submitted nothing. The caller holds the campaign lock from loading the
// manifest until this returns, which is what keeps a pause and a second
// submitter out.
func SubmitNext(ctx context.Context, caller batch.Caller, cfg config.Config, manifest *Manifest) (*Step, error) {
	return submitNext(ctx, caller, cfg, manifest, "manual")
}

func submitNext(ctx context.Context, caller batch.Caller, cfg config.Config, manifest *Manifest, submitter string) (*Step, error) {
	if manifest.Paused {
		return nil, ErrPaused
	}
	if err := PolicyMatches(cfg, manifest); err != nil {
		return nil, err
	}
	// Account for prior and partially acknowledged chunks before advancing.
	progress, err := CountJobs(ctx, caller, cfg.DataDir, manifest)
	if err != nil {
		return nil, err
	}
	index := manifest.NextChunk()
	if index < 0 {
		return nil, nil
	}
	chunk := &manifest.Chunks[index]
	works := chunk.End - chunk.Start
	if chunk.State == ChunkPending && progress.Active+works > Window {
		return nil, &WindowFullError{Active: progress.Active}
	}
	chunk.State = ChunkInflight
	if err := Write(cfg.DataDir, manifest); err != nil {
		return nil, err
	}
	requests := append([]protocol.WorkRequest(nil), manifest.Works[chunk.Start:chunk.End]...)
	step := &Step{Chunk: index, Works: works}
	step.Output, step.SubmitErr = batch.Submit(ctx, caller, cfg.DataDir, requests, SubmitOptions(cfg, manifest))
	var previous AutoAdvance
	if step.SubmitErr == nil {
		chunk.State, chunk.SubmittedBy = ChunkAcknowledged, submitter
		if manifest.AutoAdvance != nil {
			previous = *manifest.AutoAdvance
			manifest.AutoAdvance.ClearFailure()
		}
	}
	if err := Write(cfg.DataDir, manifest); err != nil {
		// What is stored is what a later write must keep: a retry state saved
		// over an acknowledgement that never landed would hide the retry.
		chunk.State, chunk.SubmittedBy = ChunkInflight, ""
		if step.SubmitErr == nil && manifest.AutoAdvance != nil {
			// The scheduler still needs the failure count for its next backoff.
			*manifest.AutoAdvance = previous
		}
		step.PersistErr = fmt.Errorf("campaign %s chunk %d: jobs may already be accepted, but the manifest could not be saved and the chunk stays persisted as inflight; run `papio campaign report %s` to reconcile before retrying: %w", manifest.ID, index, manifest.ID, err)
	}
	return step, nil
}

// NextChunk is the first chunk not yet acknowledged, or -1.
func (m *Manifest) NextChunk() int {
	for i := range m.Chunks {
		if m.Chunks[i].State != ChunkAcknowledged {
			return i
		}
	}
	return -1
}
