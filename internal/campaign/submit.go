// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	return batch.SubmitOptions{IdentityScope: manifest.ID, AutoImport: &autoImport, Collection: manifest.Collection, Resolver: manifest.Resolver, Label: manifest.ID, Holdings: strings.TrimSpace(cfg.Zotio.Executable) == "" && len(cfg.Library.Sources) > 0, LibraryFingerprint: manifest.LibraryFingerprint, Now: created}
}

// jobDetail reads one field of jobs.get. Results decode strictly, so the
// siblings are declared raw and the job row is read leniently in jobState.
type jobDetail struct {
	Job     json.RawMessage `json:"job"`
	Events  json.RawMessage `json:"events"`
	Actions json.RawMessage `json:"actions"`
}

func jobState(ctx context.Context, caller batch.Caller, jobID string) (string, error) {
	var detail jobDetail
	if err := caller.Call(ctx, "jobs.get", map[string]any{"job_id": jobID}, &detail); err != nil {
		return "", err
	}
	var row *struct {
		State string `json:"state"`
	}
	if len(detail.Job) != 0 {
		if err := json.Unmarshal(detail.Job, &row); err != nil {
			return "", err
		}
	}
	if row == nil {
		return "", errors.New("campaign job is missing; refusing to advance")
	}
	return row.State, nil
}

// Progress counts the distinct jobs the submitted chunks hold.
type Progress struct {
	Jobs   int
	Active int
}

// CountJobs reads the current state of every job the campaign submitted. It
// fails rather than guess when a job cannot be read.
func CountJobs(ctx context.Context, caller batch.Caller, dataDir string, manifest *Manifest) (Progress, error) {
	var progress Progress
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
		for _, item := range stored.Works {
			if item.JobID == "" || seen[item.JobID] {
				continue
			}
			seen[item.JobID] = true
			state, err := jobState(ctx, caller, item.JobID)
			if err != nil {
				return Progress{}, err
			}
			progress.Jobs++
			if !job.Terminal(state) {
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
	index := manifest.nextChunk()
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
	if step.SubmitErr == nil {
		chunk.State = ChunkAcknowledged
		manifest.AutoAdvance.ClearFailure()
	}
	if err := Write(cfg.DataDir, manifest); err != nil {
		step.PersistErr = fmt.Errorf("campaign %s chunk %d: jobs may already be accepted, but the manifest could not be saved and the chunk stays persisted as inflight; run `papio campaign report %s` to reconcile before retrying: %w", manifest.ID, index, manifest.ID, err)
	}
	return step, nil
}

// nextChunk is the first chunk not yet acknowledged, or -1.
func (m *Manifest) nextChunk() int {
	for i := range m.Chunks {
		if m.Chunks[i].State != ChunkAcknowledged {
			return i
		}
	}
	return -1
}
