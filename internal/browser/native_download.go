// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
)

// A reservation retains local observations, not acquisition authority. Its
// one-shot arm/admission is recorded in existing job events. No baseline can
// be reconstructed after restart. The durable admission, not the reservation,
// is what survives: recoverAdmittedNativeStages republishes a staging file only
// when its size and SHA256 equal that admission.
type nativeDownloadReservation struct {
	record          job.NativeDownloadReservation
	arm             protocol.NativeDownloadArmRequestV1Payload
	sessionID       string
	root            *nativeDownloadRoot
	observation     string
	digest          string
	outcome, reason string
	busy            bool
	rebindRequest   string // fingerprint of the still-current successful transfer
	// staged is admitted staging kept after a failed publish. Admission is
	// one-shot and the browser source is never reopened, so these bytes are
	// the only copy a same-observation retry may republish.
	staged nativeStageResult
}

// A terminal receipt answers duplicate imports but no longer owns a download.
func (r *nativeDownloadReservation) receiptOnly() bool {
	if r.busy || r.root != nil || r.observation == "" {
		return false
	}
	switch r.outcome {
	case "ready", "review", "rejected", "refused", "stale":
		return true
	}
	return false
}

func (b *Bridge) currentGenericDriveAuthority(ctx context.Context, sessionID, jobID, attemptID string, ordinal int64, strategy, revision string) (*job.EffectPermit, bool) {
	holder := b.arbitration.holderSession()
	if strategy != "generic" || holder == nil || holder.ID != sessionID || holder.Outdated || b.now().Sub(holder.LastSyncAt) > sessionStaleAfter || !b.effectPermitAvailable() || !b.providerDriveEpochAvailable() {
		return nil, false
	}
	permit, err := b.jobs.GetEffectPermitByIdentity(ctx, job.EffectPermitIdentity{JobID: jobID, Kind: job.GenericDrive, DriveAttemptID: attemptID, Ordinal: ordinal, Strategy: strategy, Revision: revision})
	if err != nil || permit == nil || permit.Status != job.Held || permit.BrowserHolderGeneration != b.arbitration.generation() || permit.LeaseUntil == nil || !permit.LeaseUntil.After(b.now()) {
		return nil, false
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil || attempt != permit.JobAttemptRevision {
		return nil, false
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return nil, false
	}
	tuple := providerDriveEpochKey(attemptID, ordinal, strategy, revision)
	current, started, applied, superseded, domain := providerDriveEpochState(events, tuple)
	if current != tuple || !started || applied || superseded || domain != permit.SafetyDomainID {
		return nil, false
	}
	if b.controlSuppression(domain, revision, nil) != "" {
		return nil, false
	}
	authorized, err := b.providerDriveEpochAuthorized(ctx, jobID, domain)
	return permit, err == nil && authorized
}

var errNativeIOBusy = errors.New("native download filesystem busy")

func nativeDigest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func nativeBinding(sessionID, jobID string, p *protocol.NativeDownloadArmRequestV1Payload) string {
	copy := *p
	copy.RequestID = ""
	return nativeDigest(struct {
		Session, Job string
		Binding      protocol.NativeDownloadArmRequestV1Payload
	}{sessionID, jobID, copy})
}
func (b *Bridge) nativeAvailable(sessionID string) bool {
	h := b.arbitration.holderSession()
	return !b.agentClosed && h != nil && h.ID == sessionID && !h.Outdated && slices.Contains(h.Features, protocol.NativeClickAdoptionFeature)
}
func (b *Bridge) nativeAuthority(ctx context.Context, sessionID, jobID string, p protocol.ArtifactProducerPayload) (*job.EffectPermit, bool) {
	if !b.nativeAvailable(sessionID) || p.Ordinal == nil || p.EffectKind != "generic_drive" {
		return nil, false
	}
	return b.currentGenericDriveAuthority(ctx, sessionID, jobID, p.DriveAttemptID, *p.Ordinal, p.Strategy, p.Revision)
}

// nativeIOBudget bounds one stage or publish worker. publishNativeFile is the
// publish step; both are variables only so tests can drive a publish that
// completes after its budget expired.
var (
	nativeIOBudget    = 5 * time.Second
	publishNativeFile = (*nativeDownloadRoot).publish
)

// boundedNativeIO is single-flight for the lifetime of the underlying syscall,
// not merely for the caller's wait. A timed-out worker can clean up its result,
// but never admits source bytes. Only previously admitted staging may be
// published by a worker. cleanup owns late handles.
func boundedNativeIO[T any](parent context.Context, gate chan struct{}, budget time.Duration, run func(context.Context) (T, error), cleanup func(T)) (T, error) {
	var zero T
	select {
	case gate <- struct{}{}:
	default:
		return zero, errNativeIOBusy
	}
	return holdNativeIO(parent, gate, budget, run, cleanup)
}

// queuedNativeIO is boundedNativeIO for a request that may overlap another
// one's filesystem step: it waits up to wait for the gate before it reports
// busy. Two papers' imports run at once, and losing the gate for a moment must
// not cost one of them its download.
func queuedNativeIO[T any](parent context.Context, gate chan struct{}, wait, budget time.Duration, run func(context.Context) (T, error), cleanup func(T)) (T, error) {
	var zero T
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case gate <- struct{}{}:
	case <-timer.C:
		return zero, errNativeIOBusy
	case <-parent.Done():
		return zero, errNativeIOBusy
	}
	return holdNativeIO(parent, gate, budget, run, cleanup)
}

// nativeImportWait covers one bounded step of every other live reservation.
func nativeImportWait() time.Duration { return maxOutstandingOffers * nativeIOBudget }

// holdNativeIO runs one step whose caller has taken the gate.
func holdNativeIO[T any](parent context.Context, gate chan struct{}, budget time.Duration, run func(context.Context) (T, error), cleanup func(T)) (T, error) {
	var zero T
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	type result struct {
		value T
		err   error
	}
	done := make(chan result)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer func() { <-gate }()
		value, err := run(ctx)
		select {
		case done <- result{value, err}:
		case <-ctx.Done():
			cleanup(value)
		}
	}()
	select {
	case r := <-done:
		<-finished // the next stage may acquire the same gate immediately
		return r.value, r.err
	case <-ctx.Done():
		return zero, ErrAdoptionScanTimeout
	}
}
func (b *Bridge) nativeGate() chan struct{} {
	if b.nativeIOGate == nil {
		b.nativeIOGate = make(chan struct{}, 1)
	}
	return b.nativeIOGate
}

func (b *Bridge) armNativeDownload(ctx context.Context, sessionID, jobID string, p *protocol.NativeDownloadArmRequestV1Payload) ([]json.RawMessage, error) {
	result := protocol.NativeDownloadArmResultV1Payload{RequestID: p.RequestID, Outcome: "stale", Reason: "authority_lost"}
	reply := func() ([]json.RawMessage, error) {
		f, e := b.frame(protocol.MsgNativeDownloadArmResultV1, jobID, result)
		if e != nil {
			return nil, e
		}
		return []json.RawMessage{f}, nil
	}
	permit, ok := b.nativeAuthority(ctx, sessionID, jobID, p.Producer)
	if !ok {
		return reply()
	}
	// Evict only idle observations. Expired events remain permanent arm latches.
	for id, r := range b.nativeDownloads {
		if !r.busy && (r.record.ExpiresAtMS <= b.now().UnixMilli() || r.record.HolderGeneration != b.arbitration.generation()) {
			root := r.root
			delete(b.nativeDownloads, id)
			if root != nil {
				go root.close()
			}
			if r.staged.root != nil {
				go cleanupNativeStage(r.staged)
			}
		}
	}
	binding := nativeBinding(sessionID, jobID, p)
	if prior := b.nativeDownloads[jobID]; prior != nil {
		if prior.arm.RequestID == p.RequestID && nativeBinding(sessionID, jobID, &prior.arm) == binding && prior.record.BindingSHA256 == binding && prior.root != nil && prior.observation == "" && !prior.busy {
			result.Outcome = "armed"
			result.Reason = ""
			result.ReservationID = prior.record.ReservationID
			result.ExpiresAtMS = prior.record.ExpiresAtMS
		} else {
			result.Outcome = "refused"
			result.Reason = "already_armed"
		}
		return reply()
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		result.Outcome = "unavailable"
		result.Reason = "unavailable"
		return reply()
	}
	for _, ev := range events {
		d, _ := ev["detail"].(map[string]any)
		if ev["kind"] == "browser.native_download_reserved" && stringDetail(d, "permit_id") == permit.ID {
			result.Outcome = "refused"
			result.Reason = "already_armed"
			return reply()
		}
	}
	// Keep duplicate receipts while space remains, but do not let completed
	// work occupy every live slot. Eviction removes only the reply cache;
	// durable reservation/admission events still prohibit replay.
	if len(b.nativeDownloads) >= maxOutstandingOffers {
		for id, r := range b.nativeDownloads {
			if r.receiptOnly() {
				delete(b.nativeDownloads, id)
				break // retain all but the single slot needed by this arm
			}
		}
	}
	if len(b.nativeDownloads) >= maxOutstandingOffers {
		result.Outcome = "unavailable"
		result.Reason = "source_busy"
		return reply()
	}
	gate, cfg := b.nativeGate(), b.cfg
	b.mu.Unlock()
	root, err := queuedNativeIO(ctx, gate, b.adoptionGrace, AdoptionScanDeadline, func(ctx context.Context) (*nativeDownloadRoot, error) { return snapshotNativeDownloadRoot(ctx, cfg) }, func(r *nativeDownloadRoot) { r.close() })
	b.mu.Lock()
	if err != nil {
		result.Outcome = "unavailable"
		result.Reason = "source_rejected"
		if errors.Is(err, ErrAdoptionScanTimeout) || errors.Is(err, errNativeIOBusy) {
			result.Reason = "source_busy"
		}
		return reply()
	}
	current, ok := b.nativeAuthority(ctx, sessionID, jobID, p.Producer)
	if !ok || current.ID != permit.ID {
		go root.close()
		return reply()
	}
	now := b.now()
	expires := now.Add(agentAttemptDuration)
	if permit.LeaseUntil.Before(expires) {
		expires = *permit.LeaseUntil
	}
	record := job.NativeDownloadReservation{ReservationID: job.NewID("native"), PermitID: permit.ID, JobID: jobID, Producer: *artifactProducerIdentity(&p.Producer), JobAttemptRevision: permit.JobAttemptRevision, HolderGeneration: permit.BrowserHolderGeneration, BindingSHA256: binding, ArmedAtMS: now.UnixMilli(), ExpiresAtMS: expires.UnixMilli()}
	if err := b.jobs.ReserveNativeDownload(ctx, record, now); err != nil {
		go root.close()
		result.Outcome = "refused"
		result.Reason = "already_armed"
		return reply()
	}
	if b.nativeDownloads == nil {
		b.nativeDownloads = map[string]*nativeDownloadReservation{}
	}
	b.nativeDownloads[jobID] = &nativeDownloadReservation{record: record, arm: *p, sessionID: sessionID, root: root}
	result.Outcome = "armed"
	result.Reason = ""
	result.ReservationID = record.ReservationID
	result.ExpiresAtMS = record.ExpiresAtMS
	return reply()
}

// Called under b.mu, like arm/import. No filesystem work or unlock occurs: an
// import either consumes its observation first, or sees the transferred binding.
func (b *Bridge) rebindNativeDownload(ctx context.Context, sessionID, jobID string, p *protocol.NativeDownloadRebindRequestV1Payload) ([]json.RawMessage, error) {
	result := protocol.NativeDownloadRebindResultV1Payload{RequestID: p.RequestID, ReservationID: p.ReservationID, Outcome: "stale", Reason: "authority_lost"}
	reply := func() ([]json.RawMessage, error) {
		f, err := b.frame(protocol.MsgNativeDownloadRebindResultV1, jobID, result)
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{f}, nil
	}
	if !b.nativeAvailable(sessionID) {
		return reply()
	}
	peerFeatures := b.arbitration.holderSession().Features
	if b.agentBackend == nil || !slices.Contains(peerFeatures, agentFallbackFeature) || !slices.Contains(peerFeatures, protocol.AgentNavigationFeature) {
		result.Outcome, result.Reason = "unavailable", "unavailable"
		return reply()
	}
	permit, ok := b.nativeAuthority(ctx, sessionID, jobID, p.Producer)
	r := b.nativeDownloads[jobID]
	if !ok || r == nil || r.sessionID != sessionID || r.record.ReservationID != p.ReservationID || r.record.PermitID != permit.ID || r.record.HolderGeneration != b.arbitration.generation() {
		return reply()
	}
	if r.record.ExpiresAtMS <= b.now().UnixMilli() {
		result.Reason = "expired"
		return reply()
	}
	if r.busy || r.observation != "" || r.root == nil {
		result.Outcome, result.Reason = "refused", "already_armed"
		if r.busy {
			result.Reason = "source_busy"
		}
		return reply()
	}
	old := protocol.NativeDownloadArmRequestV1Payload{Producer: p.Producer, BrowserEpoch: p.BrowserEpoch, DocumentID: p.DocumentID}
	next := old
	next.DocumentID = p.NextDocumentID
	oldBinding, nextBinding := nativeBinding(sessionID, jobID, &old), nativeBinding(sessionID, jobID, &next)
	fingerprint := nativeDigest(p)
	if oldBinding == nextBinding || (r.record.BindingSHA256 != oldBinding && (r.record.BindingSHA256 != nextBinding || r.rebindRequest != fingerprint)) {
		return reply()
	}
	previous := r.record
	previous.BindingSHA256 = oldBinding
	if err := b.jobs.RebindNativeDownload(ctx, previous, nextBinding, p.RequestID, b.now()); err != nil {
		switch {
		case errors.Is(err, job.ErrNativeDownloadReserved):
			result.Outcome, result.Reason = "refused", "already_armed"
		case errors.Is(err, job.ErrEffectPermitStale):
		default:
			result.Outcome, result.Reason = "unavailable", "unavailable"
		}
		return reply()
	}
	r.record.BindingSHA256 = nextBinding
	r.rebindRequest = fingerprint
	result.Outcome, result.Reason = "rebound", ""
	return reply()
}

type nativeStageResult struct {
	root *nativeDownloadRoot
	file nativeStagedFile
	// published marks staging whose bytes already sit in the job folder, so a
	// republish only has to ingest them.
	published bool
}

func cleanupNativeStage(r nativeStageResult) {
	if r.root != nil {
		if r.file.name != "" {
			_ = r.root.landing.Remove(r.file.name)
		}
		r.root.close()
	}
}

// importNativeDownload checks the request and consumes its observation at once,
// so later frames meet a reservation that is taken. The filesystem work and the
// validation run outside Sync, and the answer follows them.
func (b *Bridge) importNativeDownload(ctx context.Context, sessionID, jobID string, p *protocol.NativeDownloadImportRequestV1Payload) ([]json.RawMessage, error) {
	result := protocol.NativeDownloadImportResultV1Payload{RequestID: p.RequestID, ReservationID: p.ReservationID, DownloadID: p.DownloadID, Outcome: "stale", Reason: "authority_lost"}
	reply := func() ([]json.RawMessage, error) {
		f, e := b.frame(protocol.MsgNativeDownloadImportResultV1, jobID, result)
		if e != nil {
			return nil, e
		}
		return []json.RawMessage{f}, nil
	}
	if b.fileReplyOwed(sessionID, protocol.MsgNativeDownloadImportResultV1, p.RequestID) {
		return nil, nil // sent again before its answer
	}
	// answer runs work under b.mu, which work releases for its slow steps.
	answer := func(work func(context.Context)) ([]json.RawMessage, error) {
		b.answerWhenDone(ctx, sessionID, &fileReply{msgType: protocol.MsgNativeDownloadImportResultV1, jobID: jobID, requestID: p.RequestID}, jobID,
			func(ctx context.Context) any {
				b.mu.Lock()
				defer b.mu.Unlock()
				work(ctx)
				return result
			})
		return nil, nil
	}
	r := b.nativeDownloads[jobID]
	arm := protocol.NativeDownloadArmRequestV1Payload{Producer: p.Producer, BrowserEpoch: p.BrowserEpoch, DocumentID: p.DocumentID}
	if r == nil || r.record.ReservationID != p.ReservationID || r.sessionID != sessionID || r.record.BindingSHA256 != nativeBinding(sessionID, jobID, &arm) || !b.nativeAvailable(sessionID) || r.record.HolderGeneration != b.arbitration.generation() {
		return reply()
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil || attempt != r.record.JobAttemptRevision {
		return reply()
	}
	observed := *p
	observed.RequestID = ""
	fingerprint := nativeDigest(observed)
	if r.observation != "" {
		if r.observation == fingerprint {
			if !r.busy && r.outcome == "deferred" && r.digest != "" {
				r.busy = true
				return answer(func(ctx context.Context) {
					if r.staged.root != nil {
						// A publish failed after admission. Republish the
						// retained daemon-owned staging; never reopen the source.
						staged := r.staged
						r.staged = nativeStageResult{}
						b.publishNativeStage(ctx, jobID, r, staged)
					} else {
						b.mu.Unlock()
						outcome, reason := b.nativeImportOutcome(ctx, jobID, r.digest, false)
						b.mu.Lock()
						r.busy = false
						if outcome != "" {
							r.outcome, r.reason = outcome, reason
						}
					}
					if b.nativeAvailable(sessionID) && r.record.HolderGeneration == b.arbitration.generation() {
						result.Outcome, result.Reason = r.outcome, r.reason
					}
				})
			}
			result.Outcome = r.outcome
			result.Reason = r.reason
			if r.busy {
				result.Outcome = "deferred"
				result.Reason = "source_busy"
			}
		}
		return reply()
	}
	permit, ok := b.nativeAuthority(ctx, sessionID, jobID, p.Producer)
	if !ok || permit.ID != r.record.PermitID || r.root == nil || r.record.ExpiresAtMS <= b.now().UnixMilli() || p.StartedAtMS < r.record.ArmedAtMS || p.StartedAtMS > b.now().UnixMilli() {
		return reply()
	}
	r.observation = fingerprint
	r.busy = true
	r.outcome = "refused"
	r.reason = "source_rejected"
	root := r.root
	r.root = nil // worker exclusively owns the handles until it returns
	gate, maxBytes := b.nativeGate(), b.cfg.Fetch.MaxBytes
	return answer(func(ctx context.Context) {
		defer func() { result.Outcome, result.Reason = r.outcome, r.reason }()
		b.mu.Unlock()
		stage, err := queuedNativeIO(ctx, gate, nativeImportWait(), nativeIOBudget, func(ctx context.Context) (nativeStageResult, error) {
			f, e := root.stage(ctx, p.SourcePath, r.record.ReservationID, p.SizeBytes, maxBytes)
			if e != nil {
				root.close()
				return nativeStageResult{}, e
			}
			return nativeStageResult{root: root, file: f}, nil
		}, cleanupNativeStage)
		b.mu.Lock()
		r.busy = false
		if err != nil {
			if errors.Is(err, errNativeIOBusy) {
				go root.close()
			}
			return
		}
		permit, ok := b.nativeAuthority(ctx, sessionID, jobID, p.Producer)
		if !ok || permit.ID != r.record.PermitID {
			r.outcome, r.reason = "stale", "authority_lost"
			go cleanupNativeStage(stage)
			return
		}
		admission := job.NativeDownloadAdmission{NativeDownloadReservation: r.record, DownloadID: p.DownloadID, StartedAtMS: p.StartedAtMS, ObservationSHA256: fingerprint, Filename: r.record.ReservationID + ".pdf", SHA256: stage.file.digest, SizeBytes: stage.file.size}
		if err := b.jobs.AdmitNativeDownload(ctx, admission, b.now()); err != nil {
			r.outcome, r.reason = "stale", "authority_lost"
			go cleanupNativeStage(stage)
			return
		}
		// This is the durable admission boundary. From here only daemon-created,
		// exact digest-correlated staging bytes are used; never re-open the source.
		r.digest = stage.file.digest
		r.outcome, r.reason = "deferred", "validation_pending"
		b.publishNativeStage(ctx, jobID, r, stage)
	})
}

// publishNativeStage copies admitted staging into the job folder and ingests
// it. Called under b.mu, which it releases for the filesystem work and holds
// again on return. A publish that fails, times out or finds the IO gate busy
// hands the staging back to r instead of deleting it, so the next import with
// the same observation can republish it; only a successful publish, a
// retirement or a settled outcome removes it.
func (b *Bridge) publishNativeStage(ctx context.Context, jobID string, r *nativeDownloadReservation, staged nativeStageResult) {
	r.busy = true
	filename := r.record.ReservationID + ".pdf"
	gate := b.nativeGate()
	b.mu.Unlock()
	retain := func(s nativeStageResult) {
		if s.root == nil {
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.agentClosed {
			// Shutdown cut this run short. The admission is durable, so the
			// staging stays for recoverAdmittedNativeStages, as after a crash.
			s.root.close()
			return
		}
		if b.nativeDownloads[jobID] == r && r.staged.root == nil && r.outcome == "deferred" {
			r.staged = s
			return
		}
		go cleanupNativeStage(s)
	}
	kept := staged
	var err error
	if !staged.published {
		// The worker keeps the staging after a successful link: a caller
		// that timed out cannot tell success from failure, so the staging
		// must survive in either case until an ingest settles the receipt.
		// retain also owns the result of a worker that finishes late.
		kept, err = queuedNativeIO(ctx, gate, nativeImportWait(), nativeIOBudget, func(ctx context.Context) (nativeStageResult, error) {
			if err := publishNativeFile(staged.root, ctx, jobID, filename, staged.file); err != nil {
				return staged, err
			}
			published := staged
			published.published = true
			return published, nil
		}, retain)
		if errors.Is(err, errNativeIOBusy) {
			kept = staged
		}
	}
	if err == nil {
		_, err = b.ingestAdoptedFile(app.WithExpectedAttempt(ctx, r.record.JobAttemptRevision), jobID, filename, nil, &r.record.Producer)
	}
	var finalOutcome, finalReason string
	if errors.Is(err, job.ErrMaterializationStale) {
		// A retry began a new attempt. As in recoverAdmittedNativeStages, bytes
		// admitted for the earlier one are withdrawn, never adopted.
		finalOutcome, finalReason = "stale", "authority_lost"
		if full, pathErr := b.adoptionPath(jobID, filename); pathErr == nil {
			_ = os.Remove(full)
		}
	} else {
		finalOutcome, finalReason = b.nativeImportOutcome(ctx, jobID, r.digest, err == nil)
	}
	if finalOutcome != "" {
		cleanupNativeStage(kept)
	} else {
		retain(kept)
	}
	b.mu.Lock()
	r.busy = false
	if finalOutcome != "" {
		r.outcome = finalOutcome
		r.reason = finalReason
	}
	if r.outcome != "deferred" && r.staged.root != nil {
		go cleanupNativeStage(r.staged)
		r.staged = nativeStageResult{}
	}
}

// A deferred receipt only reads daemon-owned evidence; it never reopens the
// browser source. Exact artifact/candidate identity is required for success.
func (b *Bridge) nativeImportOutcome(ctx context.Context, jobID, digest string, validated bool) (string, string) {
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return "", ""
	}
	switch row.State {
	case job.StateReady:
		candidate, err := b.jobs.GetCandidate(ctx, row.SelectedCandidateID)
		if err == nil && candidate != nil && candidate.Source == "browser" && candidate.Status == job.CandidateAccepted && candidate.URLKey == "browser-adopt:sha256:"+digest && row.ArtifactSHA256 == digest && b.svc.Artifacts.Verify(digest) == nil {
			return "ready", ""
		}
	case job.StateNeedsReview:
		candidate, err := b.jobs.GetCandidate(ctx, row.SelectedCandidateID)
		if validated || (err == nil && candidate != nil && candidate.Source == "browser" && candidate.URLKey == "browser-adopt:sha256:"+digest) {
			return "review", "invalid_pdf"
		}
	case job.StateAwaitingHuman:
		if validated {
			return "rejected", "invalid_pdf"
		}
	case job.StateCancelled, job.StateFailed:
		return "stale", "authority_lost"
	}
	return "", ""
}

// Called under the session lock. Busy workers exclusively own their handles;
// their post-copy authority check fences any departed holder before admission.
func (b *Bridge) retireNativeDownloads(sessionID string) {
	for id, r := range b.nativeDownloads {
		if b.agentClosed || r.sessionID == sessionID || r.record.HolderGeneration != b.arbitration.generation() {
			delete(b.nativeDownloads, id)
			if r.root != nil {
				go r.root.close()
			}
			if r.staged.root != nil {
				if b.agentClosed {
					// Admitted staging outlives a shutdown; see publishNativeStage.
					go r.staged.root.close()
				} else {
					go cleanupNativeStage(r.staged)
				}
				r.staged = nativeStageResult{}
			}
		}
	}
}

// nativeStagePrefix and nativeStageSuffix frame the root-level staging name
// nativeDownloadRoot.stage writes for one reservation.
const (
	nativeStagePrefix = "native_stage_"
	nativeStageSuffix = ".tmp"
)

// liveNativeStages names the staging files an in-memory reservation still
// owns. Reservations never survive a restart, so after a crash every stage on
// disk is absent from this set.
func (b *Bridge) liveNativeStages() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	live := make(map[string]bool, len(b.nativeDownloads))
	for _, r := range b.nativeDownloads {
		live[nativeStagePrefix+r.record.ReservationID+nativeStageSuffix] = true
	}
	return live
}

// abandonedNativeStage reports whether a root-level entry is staging no live
// reservation owns and old enough that no retired worker can still be using
// it. A reservation lives at most agentAttemptDuration, and every IO step on
// its staging is bounded to seconds, so older unowned staging is a crash
// leftover. recoverAdmittedNativeStages has already republished any of it that
// matches a durable admission by size and digest; what remains is reclaimed.
func abandonedNativeStage(e os.DirEntry, live map[string]bool, now time.Time) bool {
	name := e.Name()
	if !strings.HasPrefix(name, nativeStagePrefix) || !strings.HasSuffix(name, nativeStageSuffix) || live[name] || !e.Type().IsRegular() {
		return false
	}
	info, err := e.Info()
	return err == nil && now.Sub(info.ModTime()) > agentAttemptDuration
}

// recoverAdmittedNativeStages finishes native downloads whose daemon died
// after the durable admission but before the bytes were published. The
// authority is the admission event alone; the stage is only bytes checked
// against its size and digest, and the source baseline is never rebuilt. A
// missing, partial, mismatching or old-format (no digest) stage is left as is:
// the job keeps awaiting a human and the terminal sweep reclaims the stage.
func (b *Bridge) recoverAdmittedNativeStages(ctx context.Context, root string, entries []os.DirEntry) error {
	if b.jobs == nil || filepath.Clean(root) != filepath.Clean(b.cfg.EffectiveAdoptionRoot()) {
		return nil
	}
	var live map[string]bool
	var errs []error
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, nativeStagePrefix) || !strings.HasSuffix(name, nativeStageSuffix) || !e.Type().IsRegular() {
			continue
		}
		if live == nil {
			live = b.liveNativeStages()
		}
		if live[name] {
			continue
		}
		reservation := strings.TrimSuffix(strings.TrimPrefix(name, nativeStagePrefix), nativeStageSuffix)
		admission, err := b.jobs.NativeDownloadAdmissionByReservation(ctx, reservation)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if admission == nil || admission.ReservationID != reservation || admission.Filename != reservation+".pdf" || !filepath.IsLocal(admission.JobID) || filepath.Base(admission.JobID) != admission.JobID {
			continue
		}
		row, err := b.jobs.Get(ctx, admission.JobID)
		if err != nil || row == nil || !sweepAdoptableState(row.State) {
			continue
		}
		if attempt, err := b.jobs.MaterializationAttemptRevision(ctx, admission.JobID); err != nil || attempt != admission.JobAttemptRevision {
			continue // admitted for an earlier attempt: never adopt into this one
		}
		if _, err := os.Lstat(filepath.Join(root, admission.JobID, admission.Filename)); err == nil || !errors.Is(err, os.ErrNotExist) {
			continue // already published: the ordinary sweep adopts it
		}
		staged := nativeStagedFile{name: name, digest: admission.SHA256, size: admission.SizeBytes}
		published, err := boundedNativeIO(ctx, b.nativeGate(), nativeIOBudget, func(ctx context.Context) (bool, error) {
			r, err := openNativeRecoveryRoot(b.cfg)
			if err != nil {
				return false, err
			}
			defer r.close()
			// A crash between creating the partial copy and linking it leaves a
			// .part that fails every exclusive create and blocks the dir scan.
			// The verified stage is the source of truth; the partial is not.
			if err := r.landing.Remove(filepath.Join(admission.JobID, admission.Filename+".part")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			if err := r.verifyStage(ctx, name, staged.size, staged.digest); err != nil {
				return false, err
			}
			if err := publishNativeFile(r, ctx, admission.JobID, admission.Filename, staged); err != nil {
				return false, err
			}
			return true, nil
		}, func(bool) {})
		if err != nil || !published {
			continue // mismatch or transient failure: the stage is kept for the next tick
		}
		// A retry may start a new attempt between publish and ingest. The
		// adoption transition itself is fenced to the admitted attempt, in its
		// own transaction; stale bytes are withdrawn, never adopted.
		producer := admission.Producer
		fenced := app.WithExpectedAttempt(ctx, admission.JobAttemptRevision)
		if _, err := b.ingestAdoptedFile(fenced, admission.JobID, admission.Filename, nil, &producer); err != nil {
			if errors.Is(err, job.ErrMaterializationStale) {
				if full, perr := b.adoptionPath(admission.JobID, admission.Filename); perr == nil {
					_ = os.Remove(full)
				}
				continue
			}
			errs = append(errs, err)
			continue
		}
		_ = os.Remove(filepath.Join(root, name))
	}
	return errors.Join(errs...)
}

// nativeStageReclaimable reports whether an abandoned stage may be deleted. An
// admitted stage of a live job is the only copy recovery can publish, so it is
// kept unless the job is terminal or the stage is PROVEN not to equal the
// admission. A lookup error, a busy IO gate or any other transient failure
// proves nothing and keeps the stage.
func (b *Bridge) nativeStageReclaimable(ctx context.Context, name string) bool {
	if b.jobs == nil {
		return true
	}
	reservation := strings.TrimSuffix(strings.TrimPrefix(name, nativeStagePrefix), nativeStageSuffix)
	admission, err := b.jobs.NativeDownloadAdmissionByReservation(ctx, reservation)
	if err != nil {
		return false
	}
	if admission == nil {
		return true
	}
	row, err := b.jobs.Get(ctx, admission.JobID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && row == nil) {
		return true
	}
	if err != nil {
		return false
	}
	if job.Terminal(row.State) {
		return true
	}
	_, err = boundedNativeIO(ctx, b.nativeGate(), nativeIOBudget, func(ctx context.Context) (bool, error) {
		r, err := openNativeRecoveryRoot(b.cfg)
		if err != nil {
			return false, err
		}
		defer r.close()
		return true, r.verifyStage(ctx, name, admission.SizeBytes, admission.SHA256)
	}, func(bool) {})
	return errors.Is(err, errNativeStageMismatch)
}

// nativeAdmissionForFile returns the durable admission that produced
// <jobID>/<filename>, only when the file's bytes equal the admitted digest.
func (b *Bridge) nativeAdmissionForFile(ctx context.Context, jobID, filename string) *job.NativeDownloadAdmission {
	if b.jobs == nil || !strings.HasPrefix(filename, "native_") || !strings.HasSuffix(filename, ".pdf") {
		return nil
	}
	admission, err := b.jobs.NativeDownloadAdmissionByReservation(ctx, strings.TrimSuffix(filename, ".pdf"))
	if err != nil || admission == nil || admission.JobID != jobID || admission.Filename != filename {
		return nil
	}
	full, err := b.adoptionPath(jobID, filename)
	if err != nil {
		return nil
	}
	if info, err := os.Lstat(full); err != nil || !info.Mode().IsRegular() || info.Size() != admission.SizeBytes {
		return nil
	}
	if digest, err := fileDigest(full); err != nil || digest != admission.SHA256 {
		return nil
	}
	return admission
}

// reclaimNativePart removes a .part left beside a published native PDF by a
// crash between the link and the part's removal. settledFileName treats any
// .part as a browser still writing, so both names would block the directory
// forever. Only a part whose final PDF equals its admission is removed.
func (b *Bridge) reclaimNativePart(ctx context.Context, root, jobID string) {
	if b.jobs == nil || filepath.Clean(root) != filepath.Clean(b.cfg.EffectiveAdoptionRoot()) {
		return
	}
	dir := filepath.Join(root, jobID)
	entries, err := b.readAdoptionDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "native_") || !strings.HasSuffix(name, ".pdf.part") {
			continue
		}
		if b.nativeAdmissionForFile(ctx, jobID, strings.TrimSuffix(name, ".part")) != nil {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}
