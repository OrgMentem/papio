// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"papio/internal/job"
	"papio/internal/zotio"
)

// maxImportAttempts bounds how many times the import-retry pass re-drives one
// ready job's auto-import before giving up. A ready job is a validated artifact
// regardless of import outcome; this only governs the best-effort Zotero import
// that runs after acquisition, so a persistently failing import eventually
// surfaces as import_failed instead of re-driving Zotio forever.
const maxImportAttempts = 5

// importRetryDelays spaces the retries after each failed import attempt: the
// Nth failure waits importRetryDelays[N-1] before the next attempt. The
// commonest failure is a closed Zotero desktop, which refuses every connector
// save until the operator starts it; an unspaced one-minute pass spent all
// maxImportAttempts in four minutes, so the paper stayed unfiled after Zotero
// opened. The last delay spans an operator's night.
var importRetryDelays = []time.Duration{time.Minute, 10 * time.Minute, time.Hour, 12 * time.Hour}

// interruptedApplyRetryDelay spaces the retries of a job whose earlier apply
// was interrupted (a daemon killed mid-apply). Zotio refuses to repeat the
// mutation until the claim lease expires and the outcome settles, so a faster
// retry only records the same refusal.
const interruptedApplyRetryDelay = 5 * time.Minute

// importErrorIsInterruptedApply reports whether an error outcome only says an
// earlier apply of the same plan is still unsettled: the claim is held
// (reservation_conflict) or its outcome is unconfirmed
// (zotio_apply_unconfirmed). Neither is a failed attempt, so neither spends the
// attempt budget; otherwise one daemon restart inside an apply exhausted most
// of maxImportAttempts before the claim lease could expire.
func importErrorIsInterruptedApply(detail map[string]any) bool {
	class, _ := detail["error_class"].(string)
	return class == zotio.ErrorClassReservationConflict || class == zotio.ErrorClassZotioApplyUnconfirmed
}

// Bound the scan independently of the import budget. Each pass resumes after
// the last inspected job. Opt-outs and archived jobs never occupy a slot.
const readyImportScanLimit = 200

// maxImportsPerPass bounds how many imports one maintenance pass performs.
//
// Two reasons, and the second is the one that bites. Each import drives Zotero's
// desktop connector, which leaks a progress window per invocation (see
// bootstrap.autoImportMinInterval), so an unbounded pass can wedge the
// operator's library application. And every maintenance runner shares ONE
// goroutine on a one-minute ticker (daemon.MaintenanceRunners.RunDue), so a long
// import pass starves its siblings — action reminders, handoff repair, offered
// recovery. That starvation predates the pacing: at readyImportScanLimit and the
// ~3.5s an apply measured on the operator's machine, a saturated pass already ran
// ~12 minutes inside a 60-second cadence. This bound is what makes the pass fit
// its cadence instead of merely being shorter than it was.
//
// Draining is not the goal of any single pass; the queue is durable and the next
// tick continues it. Three keeps a saturated pass near half its cadence even with
// the pacing floor applied between applies.
const maxImportsPerPass = 3

// citationStoreError means import preparation failed before the importer ran.
// It is not a metadata-source outage and does not spend an import attempt.
type citationStoreError struct{ err error }

func (e *citationStoreError) Error() string {
	return fmt.Sprintf("reading or storing citation metadata: %v", e.err)
}

func (e *citationStoreError) Unwrap() error { return e.err }

func importErrorIsDeferred(detail map[string]any) bool {
	// A failed mirror refresh cannot authorize a mutation. Keep its normal
	// failure backoff, but do not strand a paper after a prolonged outage.
	return importErrorIsInterruptedApply(detail) || detail["error_class"] == "citation_store_unavailable" ||
		detail["error_class"] == zotio.ErrorClassMirrorSyncFailed
}

// citationRetryAt bounds repeated preparation failures with the import backoff
// ladder. A provider's later budget reset still takes precedence.
func citationRetryAt(events []map[string]any, reason string, now, sourceRetry time.Time) time.Time {
	consecutive := 0
	for _, event := range events {
		if event["kind"] != "zotio.auto_import" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if detail["reason"] == reason {
			consecutive = min(consecutive+1, len(importRetryDelays)-1)
		} else {
			consecutive = 0
		}
	}
	return laterTime(now.Add(importRetryDelays[consecutive]), sourceRetry)
}

// EnsureCitationMetadata fills a ready job's citation identity from its DOI
// before an import is attempted, and is why an import can recover from a gap
// that used to be permanent.
//
// zotio's bundle validation requires a citation title and authors. A ready job
// that has neither fails it every time with "no citation record for this paper",
// and ready is TERMINAL: the scheduler never processes the job again, so the
// only code that fills those fields (enrichDOIWork, during resolve) can never
// run for it. The job then exhausts maxImportAttempts and importNeedsRetry
// stops selecting it, so it holds a validated PDF that papio will never file,
// with no operator-reachable way to fix it.
//
// Measured on the operator's machine 2026-08-22: 21 of 72 ready jobs had no
// citation title, 16 of them already at exactly 5 failed attempts, while papio's
// own configured discovery backend returned a title and authors for their DOIs
// on demand. The metadata was always available; nothing ever asked again.
//
// This runs on the shared import seam rather than inside the retry pass because
// the operator-driven backfill reaches the importer without passing through it,
// and the already-capped jobs are reachable ONLY through the backfill.
//
// A failed or refused lookup defers the import. A successful lookup with no
// citation still reaches normal bundle validation, which can report the gap.
func (s *Service) EnsureCitationMetadata(ctx context.Context, jobID string) error {
	if s == nil || s.Discovery == nil || s.Jobs == nil {
		return nil
	}
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return &citationStoreError{err: err}
	}
	if row == nil || strings.TrimSpace(row.Work.Title) != "" || strings.TrimSpace(row.Work.DOI) == "" {
		return nil
	}
	if _, err := s.enrichDOICitation(ctx, row); err != nil {
		log.Printf("papio: citation enrichment for job %s failed: %v", jobID, err)
		var unavailable *zotio.CitationMetadataUnavailableError
		if !errors.As(err, &unavailable) {
			return &citationStoreError{err: err}
		}
		return err
	}
	if strings.TrimSpace(row.Work.Title) == "" {
		log.Printf("papio: no citation metadata available for job %s (doi %s); import will fail bundle validation",
			jobID, row.Work.DOI)
	}
	return nil
}

// ImportRetrier re-drives auto-import for ready jobs whose Zotero import has not
// succeeded. It exists because ready is a terminal state: the scheduler never
// revisits a ready job, so a transient Zotio outage during the inline import
// after validation would otherwise strand a validated PDF unimported forever
// (durability review #3). Each PlanAndApply is idempotent — the exports-ledger
// idempotency key plus zotio reservation reconciliation make a replay a no_op
// once the item exists — so re-driving is dedup-safe.
type ImportRetrier struct{ svc *Service }

// ImportRetrier returns a maintenance runner that retries pending imports. It
// satisfies daemon.MaintenanceRunner without importing that package.
func (s *Service) ImportRetrier() *ImportRetrier { return &ImportRetrier{svc: s} }

// RunDue performs one bounded, best-effort import-retry pass. Its error is
// best-effort maintenance and never terminates acquisition workers.
func (r *ImportRetrier) RunDue(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return r.svc.retryPendingImports(ctx)
}

func (s *Service) retryPendingImports(ctx context.Context) error {
	if s == nil || s.Config.Zotio.AutoImportPaused || s.AutoImporter == nil || s.Pause.Paused(ctx) {
		return nil
	}
	s.importPassMu.Lock()
	defer s.importPassMu.Unlock()
	ids, err := zotio.ReadyAutoImportIDs(ctx, s.Jobs.S, s.importScanAfter, readyImportScanLimit)
	if err != nil {
		return err
	}
	applied := 0
	// waiting counts the papers that wait for Zotero desktop after this pass,
	// and waitingSince is the oldest of their waiting events; together they
	// name the one notification for this closed-Zotero episode.
	waiting := 0
	var waitingSince time.Time
	countWaiting := func(events []map[string]any) {
		if at, ok := importWaitingSince(events); ok {
			waiting++
			if waitingSince.IsZero() || at.Before(waitingSince) {
				waitingSince = at
			}
		}
	}
	for _, id := range ids {
		if ctx.Err() != nil || s.Pause.Paused(ctx) {
			return nil
		}
		if applied >= maxImportsPerPass && s.desktop.current() != desktopClosed {
			break
		}
		s.importScanAfter = id
		events, err := s.Jobs.Events(ctx, id)
		if err != nil {
			continue // best-effort per job; the next pass retries this one
		}
		if applied >= maxImportsPerPass {
			// Past the per-pass bound the scan only counts the papers that
			// wait for a closed Zotero desktop; it changes nothing more.
			countWaiting(events)
			continue
		}
		if !importNeedsRetry(events) {
			// A delivered paper whose lifecycle never advanced stays in ready
			// forever, because every reader of that state agrees there is
			// nothing to do: this pass sees a successful outcome and skips it,
			// and doctor's undelivered_zotero_imports excludes it for the same
			// reason. Measured on the operator's store, 26 papers had sat that
			// way for 34-40 days with the PDF attached in Zotero. The stale
			// state is not cosmetic - a later browser download was refused
			// adoption with "job is not awaiting a human handoff (state
			// ready)", so the row also blocks work that arrives after it.
			s.reconcileDeliveredReady(ctx, id, events)
			continue
		}
		if !importRetryDue(events, s.Now()) {
			countWaiting(events)
			continue
		}
		row, err := s.Jobs.Get(ctx, id)
		if err != nil {
			continue
		}
		switch s.autoImportReady(ctx, row) {
		case importAttempted:
			applied++
		case importWaiting:
			if events, err := s.Jobs.Events(ctx, row.ID); err == nil {
				countWaiting(events)
			}
		}
	}
	s.queueWaitingImports(ctx)
	s.notifyImportsWaiting(ctx, waiting, waitingSince)
	return nil
}

// claimImport admits one import of a job at a time and reports whether this
// caller holds the job. releaseImport ends the claim.
func (s *Service) claimImport(jobID string) bool {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.importInFlight == nil {
		s.importInFlight = make(map[string]struct{})
	}
	if _, running := s.importInFlight[jobID]; running {
		return false
	}
	s.importInFlight[jobID] = struct{}{}
	return true
}

func (s *Service) releaseImport(jobID string) {
	s.importMu.Lock()
	delete(s.importInFlight, jobID)
	s.importMu.Unlock()
}

// importWaitingSince reports when a job's import began waiting for Zotero
// desktop, if its latest durable outcome is a wait.
func importWaitingSince(events []map[string]any) (time.Time, bool) {
	var status, at string
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != "zotio.auto_import" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		status, _ = detail["status"].(string)
		at, _ = event["at"].(string)
	}
	if status != importStatusWaiting {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// reconcileDeliveredReady advances a ready job whose durable auto-import
// outcome already succeeded. Apply does this inline through markImported, so
// this is the repair path for rows that missed it - a dropped transition, or a
// success recorded by a build that predates the lifecycle advance. The keys
// come from the durable event rather than a fresh Zotio call: the delivery is
// already a fact, and re-driving the connector to re-learn it would leak a
// progress window per row (see maxImportsPerPass).
//
// A conflict means another actor moved the row first, which is the desired end
// state either way.
func (s *Service) reconcileDeliveredReady(ctx context.Context, id string, events []map[string]any) {
	status, parentKey, attachmentKey := settledImport(events)
	if !durableDelivery(status, parentKey, attachmentKey) || !s.claimImport(id) {
		return
	}
	defer s.releaseImport(id)
	if ok, err := zotio.AutoImportEligible(ctx, s.Jobs.S, id); err != nil || !ok {
		return
	}
	detail := map[string]any{
		"status": status,
		"reason": "import_reconciled",
	}
	if parentKey != "" {
		detail["parent_key"] = parentKey
	}
	if attachmentKey != "" {
		detail["attachment_key"] = attachmentKey
	}
	if err := s.Jobs.Transition(ctx, id, job.StateReady, job.StateImported, detail); err != nil {
		if !errors.Is(err, job.ErrConflict) {
			log.Printf("papio: reconciling delivered import for job %s: %v", id, err)
		}
	}
}

// settledImport returns the latest durable auto-import outcome and its item
// keys. The keys are read from the same event that carries the status, because
// an earlier failed attempt can carry a parent key from a partial write.
func settledImport(events []map[string]any) (status, parentKey, attachmentKey string) {
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != "zotio.auto_import" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		status, _ = detail["status"].(string)
		parentKey, _ = detail["parent_key"].(string)
		attachmentKey, _ = detail["attachment_key"].(string)
	}
	return status, parentKey, attachmentKey
}

// A write needs both keys. For an existing PDF zotio confirms ownership
// instead and can report just its parent. A bare status is not a receipt.
func deliveryConfirmed(status, parentKey, attachmentKey string) bool {
	if strings.TrimSpace(parentKey) == "" {
		return false
	}
	switch status {
	case "applied":
		return strings.TrimSpace(attachmentKey) != "" && attachmentKey != parentKey
	case "no_op", "duplicate":
		return true
	}
	return false
}

// Earlier releases also called a zero-operation result a no-op. If the job
// is still ready, reconcile that parent with Zotero instead of promoting the
// job from the plan's expected parent alone.
func durableDelivery(status, parentKey, attachmentKey string) bool {
	return deliveryConfirmed(status, parentKey, attachmentKey) && (status != "no_op" || attachmentKey != "")
}

// importNeedsRetry reports whether a ready job's latest durable auto-import
// outcome warrants another attempt. A successful outcome (applied, no_op, or
// duplicate) is done. An error outcome retries until maxImportAttempts distinct
// failures accumulate, after which the job is left import_failed. A missing or
// skipped outcome retries: the inline import never recorded a result (a dropped
// event insert) or ran before Zotio was configured. A waiting outcome retries
// and spends no attempt: the import waited for a closed Zotero desktop. Queued
// outcomes also spend no attempt, including waits for citation metadata.
// Interrupted applies and citation store failures happen outside a new import
// attempt, so their error outcomes spend no attempt either.
func importNeedsRetry(events []map[string]any) bool {
	if durableDelivery(settledImport(events)) {
		return false
	}
	errorCount := 0
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != "zotio.auto_import" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if detail["status"] == "error" && !importErrorIsDeferred(detail) {
			errorCount++
		}
	}
	return errorCount < maxImportAttempts
}

// importRetryDue reports whether a job that importNeedsRetry selects has
// waited out the backoff after its latest failed attempt. A job with no failed
// attempt, or whose failure time cannot be read, is due: the attempt cap still
// bounds it.
func importRetryDue(events []map[string]any, now time.Time) bool {
	failures := 0
	var lastFailure string
	var lastInterrupted string
	var metadataRetry string
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != "zotio.auto_import" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		status, _ := detail["status"].(string)
		metadataRetry, _ = detail["retry_at"].(string)
		switch {
		case status == "error" && importErrorIsInterruptedApply(detail):
			lastInterrupted, _ = event["at"].(string)
		case status == "error" && detail["error_class"] == "citation_store_unavailable":
			lastInterrupted = ""
		case status == "error":
			failures++
			lastFailure, _ = event["at"].(string)
		default:
			lastInterrupted = ""
		}
	}
	if at, err := time.Parse(time.RFC3339Nano, metadataRetry); err == nil && now.Before(at) {
		return false
	}
	if lastInterrupted != "" {
		if at, err := time.Parse(time.RFC3339Nano, lastInterrupted); err == nil && now.Before(at.Add(interruptedApplyRetryDelay)) {
			return false
		}
	}
	if failures == 0 {
		return true
	}
	at, err := time.Parse(time.RFC3339Nano, lastFailure)
	if err != nil {
		return true
	}
	delay := importRetryDelays[min(failures, len(importRetryDelays))-1]
	return !now.Before(at.Add(delay))
}
