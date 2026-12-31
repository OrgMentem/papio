// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
)

// adoptionReplyGrace bounds how long one Sync waits for a PDF's validation. The
// native host relays inbound frames one at a time, so a Sync that waited for a
// slow PDF would hold every other paper's frames behind it, the reply to the
// frame it was serving included. Most PDFs settle well inside this, and their
// result still leaves on the same Sync.
const adoptionReplyGrace = time.Second

// adoptionRun is one adoption of a reported download. It owns the
// pendingDownloads entry that names it: a run whose entry has been replaced by a
// later report must leave that entry, and its delivery context, alone.
type adoptionRun struct {
	// sessionID reported the download and is owed its ack. It is empty for a
	// retry that no report is waiting on.
	sessionID string
	// attempt is the job attempt the run is fenced to.
	attempt int64
}

// adoptionAck is an ack owed for one attempt of a job. The browser closes the
// job's tab on it, so it must not reach a tab that a later attempt opened.
type adoptionAck struct {
	jobID   string
	attempt int64
}

// startAdoption lands and validates one browser download on its own goroutine,
// then calls settle under b.mu with the result. It returns when settle has run
// or wait ends, and reports whether settle has run.
//
// Adoptions of one job run in the order they were started: a completion that
// arrives while the directory scan is validating the same file is weighed after
// that scan's result, not refused because the job is validating. The run
// belongs to the bridge, not to the request, so a browser that disconnects
// does not discard a validation; CloseAcquisitionBackend ends it. It is fenced to
// the job attempt it started under: after a retry it settles with
// job.ErrMaterializationStale.
//
// The caller must hold b.mu. It is released while this waits, and held again on
// return.
func (b *Bridge) startAdoption(
	wait context.Context,
	jobID string,
	download pendingBrowserDownload,
	provenance *app.BrowserDeliveryContext,
	settle func(ctx context.Context, candidateID int64, err error),
) bool {
	attempt, attemptErr := b.jobs.MaterializationAttemptRevision(b.adoptionCtx, jobID)
	var candidateID int64
	err := attemptErr
	return b.startFileRun(wait, jobID, func(ctx context.Context) {
		if err == nil {
			candidateID, err = b.landAndIngest(app.WithExpectedAttempt(ctx, attempt), jobID, download, provenance)
		}
	}, func(ctx context.Context) {
		if current, readErr := b.jobs.MaterializationAttemptRevision(ctx, jobID); attemptErr == nil && readErr == nil && current != attempt {
			candidateID, err = 0, job.ErrMaterializationStale
		}
		settle(ctx, candidateID, err)
	})
}

// startFileRun is the one way a Sync works on a file. It runs work on its own
// goroutine without b.mu, then settle under b.mu, and returns when settle has
// run or wait ends, reporting whether settle has run. Runs with the same key,
// the job ID when there is one, go one at a time in the order they were
// started. A run belongs to the bridge: its context ends only at shutdown,
// which waits for settle. After shutdown began, nothing runs.
//
// The caller must hold b.mu. It is released while this waits, and held again on
// return.
func (b *Bridge) startFileRun(wait context.Context, key string, work, settle func(context.Context)) bool {
	if b.agentClosed {
		return false
	}
	previous := b.adoptions[key]
	done := make(chan struct{})
	b.adoptions[key] = done
	b.adoptionRuns.Add(1)
	go func() {
		defer b.adoptionRuns.Done()
		if previous != nil {
			<-previous
		}
		work(b.adoptionCtx)
		b.mu.Lock()
		defer b.mu.Unlock()
		settle(b.adoptionCtx)
		if b.adoptions[key] == done {
			delete(b.adoptions, key)
		}
		close(done)
	}()
	b.mu.Unlock()
	select {
	case <-done:
	case <-wait.Done():
	}
	b.mu.Lock()
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (b *Bridge) landAndIngest(ctx context.Context, jobID string, download pendingBrowserDownload, provenance *app.BrowserDeliveryContext) (int64, error) {
	if download.Spool != nil {
		if err := b.landSpooledDownload(ctx, jobID, download); err != nil {
			return 0, err
		}
	}
	return b.ingestBrowserDownload(ctx, jobID, download, provenance)
}

// joinAdoption reports whether this exact download is already being adopted for
// an earlier report, whose ack then answers this one too. A repeated frame
// therefore queues no work. Download IDs are per browser profile, so only the
// same session, with its one spool and profile, repeats itself; and a report made
// after a retry belongs to the new attempt. The caller holds b.mu.
func (b *Bridge) joinAdoption(key browserDownloadKey, download pendingBrowserDownload) bool {
	pending, ok := b.pendingDownloads[key]
	if !ok || !pending.Adopting || pending.run == nil || pending.run.sessionID != download.run.sessionID ||
		pending.run.attempt != download.run.attempt || pending.Filename != download.Filename || pending.SizeBytes != download.SizeBytes ||
		((pending.Producer != nil || download.Producer != nil) && !artifactProducersMatch(pending.Producer, download.Producer)) {
		return false
	}
	return true
}

// keepReplacement hides a later report's entry and delivery context from an older
// run that is settling, so that run can neither change them nor apply them to its
// own candidate, and returns the step that puts them back. The caller holds b.mu.
func (b *Bridge) keepReplacement(key browserDownloadKey, run *adoptionRun) func() {
	current, ok := b.pendingDownloads[key]
	if !ok || current.run == run {
		return func() {}
	}
	delivery, hasDelivery := b.deliveryContexts[key]
	delete(b.pendingDownloads, key)
	delete(b.deliveryContexts, key)
	return func() {
		b.pendingDownloads[key] = current
		if hasDelivery {
			b.deliveryContexts[key] = delivery
		}
	}
}

// oweAck queues a settled run's ack. The caller holds b.mu.
func (b *Bridge) oweAck(run *adoptionRun, jobID string) {
	ack := adoptionAck{jobID: jobID, attempt: run.attempt}
	if b.knownSession(run.sessionID) && !slices.Contains(b.adoptionAcks[run.sessionID], ack) {
		b.adoptionAcks[run.sessionID] = append(b.adoptionAcks[run.sessionID], ack)
	}
}

// settlingJobs names the jobs this poll must not offer: their file is being
// adopted, or the holder has yet to receive the ack that closes their tab. An
// offer sent ahead of that ack would have its new tab closed by it. The caller
// holds b.mu.
func (b *Bridge) settlingJobs() map[string]bool {
	settling := make(map[string]bool, len(b.adoptions))
	for id := range b.adoptions {
		settling[id] = true
	}
	for id := range b.answersOwed() {
		settling[id] = true
	}
	return settling
}

// answersOwed names the jobs whose ack or answer the holder has yet to
// receive. The caller holds b.mu.
func (b *Bridge) answersOwed() map[string]bool {
	owed := map[string]bool{}
	if holder := b.arbitration.holderSession(); holder != nil {
		for _, ack := range b.adoptionAcks[holder.ID] {
			owed[ack.jobID] = true
		}
		for _, reply := range b.fileReplies[holder.ID] {
			if reply.jobID != "" {
				owed[reply.jobID] = true
			}
		}
	}
	return owed
}

// settleDownloadComplete records what became of a reported download and queues
// its ack, which tells the browser that the adoption was attempted. The caller
// holds b.mu.
func (b *Bridge) settleDownloadComplete(ctx context.Context, key browserDownloadKey, download pendingBrowserDownload, candidateID int64, err error) {
	defer b.keepReplacement(key, download.run)()
	download.Receipt = nil
	download.Adopting = false
	if current, ok := b.pendingDownloads[key]; ok {
		current.Adopting = false
		b.pendingDownloads[key] = current
	}
	switch {
	case errors.Is(err, job.ErrMaterializationStale):
		// The job was retried. This report has no say in the new attempt, and
		// its ack would close that attempt's tab.
		delete(b.pendingDownloads, key)
		delete(b.deliveryContexts, key)
		log.Printf("papio: browser download for %s belongs to an earlier attempt", key.JobID)
		return
	case errors.Is(err, errDeliveryProvenanceUnconfirmed) || b.downloadAlreadyPromoted(ctx, key, download.Filename, err):
		// A completion for bytes the sweep already promoted (and whose
		// landing directory is already collected) is not a deferral.
		if evErr := b.finishUnconfirmedDelivery(ctx, key, download.Filename); evErr != nil {
			log.Printf("papio: recording unconfirmed browser delivery provenance: %v", evErr)
		}
	case errors.Is(err, errArtifactSuperseded):
		// Another materialization already won this attempt. Retrying would
		// re-deliver bytes that must never be attached, so the pending
		// download is dropped instead of deferred.
		delete(b.pendingDownloads, key)
		delete(b.deliveryContexts, key)
	case errors.Is(err, job.ErrAdoptNotAwaiting), errors.Is(err, job.ErrCandidateNotEligible):
		// The picked job stopped awaiting this download before the bytes
		// arrived (the human action was resolved or dismissed elsewhere).
		// That is permanent, not environmental: deferring it would make
		// the directory sweep retry an adoption the eligibility fence
		// must refuse every time. Drop the pending frames and record the
		// refusal so the reason is visible rather than silent.
		if evErr := b.recordAdoptionDeferred(ctx, key.JobID, download.Filename, err); evErr != nil {
			log.Printf("papio: recording refused browser adoption: %v", evErr)
		}
		delete(b.pendingDownloads, key)
		delete(b.deliveryContexts, key)
	case err != nil:
		// Environmental failure (file not there yet, Chrome rename race,
		// user saved elsewhere) must not sever the bridge.
		if evErr := b.recordAdoptionDeferred(ctx, key.JobID, download.Filename, err); evErr != nil {
			log.Printf("papio: recording deferred browser adoption: %v", evErr)
		}
	default:
		download.CandidateID = candidateID
		b.pendingDownloads[key] = download
		if err := b.recordAdoptionConclusiveLatch(ctx, key.JobID); err != nil {
			log.Printf("papio: recording adoption safety latch: %v", err)
		}
		if pending, ok := b.deliveryContexts[key]; ok {
			applied, applyErr := b.jobs.ApplyBrowserDeliveryContextToCandidate(
				ctx, key.JobID, candidateID,
				pending.Payload.Route, pending.Payload.SessionEvidence, pageHostURL(pending.Payload.PageHost),
			)
			switch {
			case applyErr != nil:
				log.Printf("papio: applying browser delivery context after adoption: %v", applyErr)
			case applied:
				delete(b.deliveryContexts, key)
				delete(b.pendingDownloads, key)
			}
		}
	}
	b.oweAck(download.run, key.JobID)
}

// settleDeliveryContext finishes the adoption retry that a late delivery
// context started. The caller holds b.mu.
func (b *Bridge) settleDeliveryContext(ctx context.Context, key browserDownloadKey, download pendingBrowserDownload, candidateID int64, err error) error {
	defer b.keepReplacement(key, download.run)()
	filename := download.Filename
	if errors.Is(err, job.ErrMaterializationStale) {
		delete(b.pendingDownloads, key)
		delete(b.deliveryContexts, key)
		return nil
	}
	if current, ok := b.pendingDownloads[key]; ok {
		current.Adopting = false
		b.pendingDownloads[key] = current
	}
	if errors.Is(err, errDeliveryProvenanceUnconfirmed) || b.downloadAlreadyPromoted(ctx, key, filename, err) {
		return b.finishUnconfirmedDelivery(ctx, key, filename)
	}
	if err != nil {
		_ = b.recordAdoptionDeferred(ctx, key.JobID, filename, err)
		if errors.Is(err, job.ErrAdoptNotAwaiting) || errors.Is(err, job.ErrCandidateNotEligible) {
			// Permanent, not environmental — see the same case in
			// settleDownloadComplete. Retrying can only be refused again.
			delete(b.deliveryContexts, key)
			delete(b.pendingDownloads, key)
		}
		return nil
	}
	latest, ok := b.deliveryContexts[key]
	if !ok {
		delete(b.pendingDownloads, key)
		return nil
	}
	applied, err := b.jobs.ApplyBrowserDeliveryContextToCandidate(
		ctx, key.JobID, candidateID,
		latest.Payload.Route, latest.Payload.SessionEvidence, pageHostURL(latest.Payload.PageHost),
	)
	if err != nil || !applied {
		return err
	}
	delete(b.deliveryContexts, key)
	delete(b.pendingDownloads, key)
	return nil
}

// drainAdoptionAcks returns the acks of this session's settled downloads. The
// caller holds b.mu.
func (b *Bridge) drainAdoptionAcks(ctx context.Context, sessionID string) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for _, owed := range b.adoptionAcks[sessionID] {
		attempt, err := b.jobs.MaterializationAttemptRevision(ctx, owed.jobID)
		if err != nil {
			return nil, err
		}
		if attempt != owed.attempt {
			continue // retried since; the ack would close the new attempt's tab
		}
		ack, err := b.frame(protocol.MsgAck, owed.jobID, protocol.EmptyPayload{})
		if err != nil {
			return nil, err
		}
		out = append(out, ack)
	}
	delete(b.adoptionAcks, sessionID)
	return out, nil
}
