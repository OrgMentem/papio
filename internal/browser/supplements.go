// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"slices"
	"time"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
)

// Supplement capture (`[acquisition] supplements = "same_page"`). After the
// daemon has taken a job's main file, the extension may ask to download the
// supplement PDFs its adapter's rule named on the article page. The three job
// events below are the whole state: a grant opens the job's components landing
// directory, one result is appended for each download, and settled closes it.
// Nothing here moves a job or opens an action.
const (
	supplementGrantEvent   = "browser.supplement_grant"
	supplementResultEvent  = "browser.supplement_result"
	supplementSettledEvent = "browser.supplements_settled"

	// supplementGrantWindow bounds how long an unsettled grant keeps a finished
	// job's landing directory out of SweepTerminalAdoptions. The extension
	// gives one file three minutes and stops at the first that does not end.
	supplementGrantWindow = 15 * time.Minute
)

// supplementsNegotiated reports whether hello_ack may name the feature.
func (b *Bridge) supplementsNegotiated(peerFeatures []string) bool {
	return b.cfg.SupplementsEnabled("") && slices.Contains(peerFeatures, protocol.SupplementFeature)
}

// supplementState folds one job's supplement events.
type supplementState struct {
	granted  bool
	open     bool
	filed    int
	notFiled int
}

func (b *Bridge) supplementState(ctx context.Context, jobID string) (supplementState, error) {
	var state supplementState
	events, err := b.jobs.JobEventsAfter(ctx, jobID, 0)
	if err != nil {
		return state, err
	}
	for _, event := range events {
		switch event.Kind {
		case supplementGrantEvent:
			state = supplementState{granted: true, open: b.now().Sub(event.At) < supplementGrantWindow}
		case supplementResultEvent:
			if event.Detail["outcome"] == "filed" {
				state.filed++
			} else {
				state.notFiled++
			}
		case supplementSettledEvent:
			state.open = false
		}
	}
	return state, nil
}

// supplementLandingHeld reports whether a finished job's landing directory may
// still receive supplements. An unreadable history is not evidence that it may
// be deleted; the next sweep asks again.
func (b *Bridge) supplementLandingHeld(ctx context.Context, jobID string) bool {
	state, err := b.supplementState(ctx, jobID)
	return err != nil || state.open
}

func (b *Bridge) supplementRequest(ctx context.Context, jobID string, p *protocol.SupplementRequestPayload) ([]json.RawMessage, error) {
	grant, err := b.grantSupplements(ctx, jobID, p)
	if err != nil {
		// Extra files are never worth the session.
		log.Printf("papio: granting supplement capture: %v", err)
		grant = protocol.SupplementGrantPayload{Outcome: protocol.SupplementRefused}
	}
	frame, err := b.frame(protocol.MsgSupplementGrant, jobID, grant)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) grantSupplements(ctx context.Context, jobID string, p *protocol.SupplementRequestPayload) (protocol.SupplementGrantPayload, error) {
	refused := protocol.SupplementGrantPayload{Outcome: protocol.SupplementRefused}
	if b.pause.Paused(ctx) {
		return refused, nil
	}
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil || row == nil || !b.cfg.SupplementsEnabled(row.Policy.AccessMode) {
		return refused, err
	}
	if !artifactSafelyStored(row.State) {
		if job.Terminal(row.State) {
			return refused, nil
		}
		return protocol.SupplementGrantPayload{Outcome: protocol.SupplementMainPending}, nil
	}
	state, err := b.supplementState(ctx, jobID)
	if err != nil || state.granted {
		return refused, err // one pass over the page for each job
	}
	count, bytes, err := b.svc.SupplementAllowance(ctx, jobID)
	if err != nil || count == 0 || bytes == 0 {
		return refused, err
	}
	if err := b.jobs.S.AppendEvent(ctx, jobID, supplementGrantEvent, map[string]any{
		"adapter_id": p.AdapterID, "adapter_version": p.AdapterVersion,
		"found": p.Count, "max_count": count, "max_bytes": bytes,
	}); err != nil {
		return refused, err
	}
	return protocol.SupplementGrantPayload{Outcome: protocol.SupplementGranted, MaxCount: count, MaxBytes: bytes}, nil
}

// supplementComplete records one download's end and, for a saved file, files
// it. Every failure is recorded and answered with nothing: a supplement never
// changes its job, and a routine refusal never ends the browser session.
func (b *Bridge) supplementComplete(ctx context.Context, jobID string, p *protocol.SupplementCompletePayload) error {
	state, err := b.supplementState(ctx, jobID)
	if err != nil || !state.open {
		return err
	}
	outcome := "download_failed"
	if p.Status == protocol.SupplementSaved {
		outcome = supplementOutcome(b.adoptSupplementOutsideSessionLock(ctx, jobID, p.Filename))
	}
	if outcome == "filed" {
		state.filed++
	} else {
		state.notFiled++
	}
	if err := b.jobs.S.AppendEvent(ctx, jobID, supplementResultEvent, map[string]any{"outcome": outcome}); err != nil {
		return err
	}
	if !p.Final {
		return nil
	}
	return b.jobs.S.AppendEvent(ctx, jobID, supplementSettledEvent, map[string]any{
		"filed": state.filed, "not_filed": state.notFiled,
	})
}

// adoptSupplementOutsideSessionLock is adoptOutsideSessionLock for a
// component: validation must not block unrelated browser syncs. The caller
// holds b.mu; it is held again when this returns.
func (b *Bridge) adoptSupplementOutsideSessionLock(ctx context.Context, jobID, filename string) error {
	b.mu.Unlock()
	defer b.mu.Lock()
	return b.svc.AdoptBrowserSupplement(ctx, jobID, filename)
}

// supplementOutcome names an adoption result for the event history. The error
// text carries local paths, so only the class is recorded.
func supplementOutcome(err error) string {
	switch {
	case err == nil:
		return "filed"
	case errors.Is(err, app.ErrSupplementDuplicate):
		return "duplicate"
	case errors.Is(err, app.ErrSupplementLimit):
		return "over_limit"
	case errors.Is(err, app.ErrComponentRejected):
		return "rejected"
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	default:
		log.Printf("papio: filing a captured supplement: %v", err)
		return "error"
	}
}
