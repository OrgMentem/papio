// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/work"
)

// stallValidation holds every validation until release is closed or its context
// ends, and makes a Sync leave as soon as an adoption does not settle at once.
func stallValidation(t *testing.T, b *Bridge) (entered chan string, release chan struct{}) {
	t.Helper()
	b.adoptionGrace = 0
	entered, release = make(chan string, 8), make(chan struct{})
	validate := b.svc.Validate
	b.svc.Validate = func(ctx context.Context, path, mime string, expected work.Work) (pdf.ValidationReport, error) {
		entered <- path
		select {
		case <-release:
			return validate(ctx, path, mime, expected)
		case <-ctx.Done():
			return pdf.ValidationReport{}, ctx.Err()
		}
	}
	// Registered after the store's cleanup, so it runs first.
	t.Cleanup(b.CloseAcquisitionBackend)
	return entered, release
}

// syncWithin fails instead of hanging when a Sync waits for the stalled PDF.
func syncWithin(t *testing.T, b *Bridge, sessionID string, frames ...json.RawMessage) []*protocol.BrowserMessage {
	t.Helper()
	type reply struct {
		out []json.RawMessage
		err error
	}
	done := make(chan reply, 1)
	go func() {
		out, err := b.Sync(context.Background(), sessionID, false, frames)
		done <- reply{out, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("sync: %v", got.err)
		}
		var msgs []*protocol.BrowserMessage
		for _, raw := range got.out {
			msg, err := protocol.DecodeBrowserMessage(raw)
			if err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, msg)
		}
		return msgs
	case <-time.After(20 * time.Second):
		t.Fatal("a Sync waited for a PDF that is still being validated")
		return nil
	}
}

func awaitValidation(t *testing.T, entered chan string) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the PDF never reached validation")
	}
}

func jobState(t *testing.T, jobs *job.Store, id string) string {
	t.Helper()
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row.State
}

func countAcks(msgs []*protocol.BrowserMessage, id string) (n int) {
	for _, msg := range msgs {
		if msg.Type == protocol.MsgAck && msg.JobID == id {
			n++
		}
	}
	return n
}

// claimedDriveDownload starts the generic tuple from a materialization
// offer. The worker still owns the navigated tab when it reports success.
func claimedDriveDownload(t *testing.T, b *Bridge, jobs *job.Store) (string, *job.ArtifactProducerIdentity, json.RawMessage) {
	t.Helper()
	ctx := t.Context()
	runSync(t, b, helloWithFeatures(t, "0.21.0", institutionalMaterializationFeature, effectPermitFeature, providerDriveEpochV1Feature))
	id := parkInstitutional(t, jobs, "claimed-download", handoffWork(), "")
	if n, live, err := b.FocusHandoffs(ctx, []string{id}); err != nil || !live || n != 1 {
		t.Fatalf("focus: queued=%d live=%v err=%v", n, live, err)
	}
	msgs, _ := runSync(t, b)
	msg := firstOfType(msgs, protocol.MsgInstitutionalCandidateOffer)
	if msg == nil || msg.JobID != id {
		t.Fatalf("no candidate offer for %s: %v", id, msgs)
	}
	offer := msg.Payload.(*protocol.InstitutionalCandidateOfferPayload)
	if offer.DriveOrdinal == nil {
		t.Fatal("candidate offer lacked a generic epoch")
	}
	binding := bindCandidate(t, b, id, offer.CandidateID, "claimed-download", 73)
	claim, err := jobs.MaterializationClaimByBindingID(ctx, binding)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	generation := b.arbitration.generation()
	ordinal, err := jobs.IssueMaterializationRoute(ctx, claim.ID, binding, generation, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.AcknowledgeMaterializationNavigation(ctx, claim.ID, binding, generation, ordinal, 73); err != nil {
		t.Fatal(err)
	}
	if got := startOutcome(t, b, id, &protocol.ProviderDriveEpochStartRequestPayload{
		DriveAttemptID: offer.DriveAttemptID, Ordinal: *offer.DriveOrdinal, Strategy: offer.DriveStrategy, Revision: offer.DriveRevision,
	}); got != "started" {
		t.Fatalf("generic epoch start = %s", got)
	}
	producer := &job.ArtifactProducerIdentity{
		Kind: job.GenericDrive, DriveAttemptID: offer.DriveAttemptID, Ordinal: offer.DriveOrdinal,
		Strategy: offer.DriveStrategy, Revision: offer.DriveRevision,
	}
	return id, producer, inFrame(t, protocol.MsgProviderDriveEpochResultRequest, id, protocol.ProviderDriveEpochResultRequestPayload{
		RequestID: "claimed-download-success", DriveAttemptID: offer.DriveAttemptID, Ordinal: *offer.DriveOrdinal,
		Strategy: offer.DriveStrategy, Revision: offer.DriveRevision, Outcome: "success",
	})
}

func TestClaimedDriveResultLeavesDownloadForWorker(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	id, producer, success := claimedDriveDownload(t, b, jobs)
	now := time.Now()
	b.now = func() time.Time { return now }
	path := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
	writeFixturePDF(t, path)
	digest, err := fileDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	// Scheduling alone can take longer than the entire receipt window.
	b.scheduleEligibleCandidates = func(ctx context.Context, limit int, cursor job.CandidateScheduleCursor) (job.CandidateSchedulePage, error) {
		now = now.Add(claimedDownloadGrace + time.Second)
		return jobs.ScheduleEligibleBrowserCandidates(ctx, limit, cursor)
	}
	msgs := syncWithin(t, b, testSessionID, success)
	b.scheduleEligibleCandidates = nil
	result := firstOfType(msgs, protocol.MsgProviderDriveEpochResult)
	if result == nil || result.Payload.(*protocol.ProviderDriveEpochResultPayload).Outcome != "applied" {
		t.Fatalf("result = %+v, want applied", result)
	}
	if firstOfType(msgs, protocol.MsgCancel) != nil || jobState(t, jobs, id) != job.StateAwaitingHuman {
		t.Fatal("the result poll took the file or cancelled the worker before it could report")
	}
	if live, err := jobs.LiveEffectPermit(t.Context()); err != nil || live != nil {
		t.Fatalf("waiting for the report retained the lane: %+v %v", live, err)
	}
	if err := b.SweepAdoptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.SweepTerminalAdoptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	msgs = syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgDownloadStarted, id, map[string]any{
		"download_id": 5, "filename": "paper.pdf",
	}))
	if firstOfType(msgs, protocol.MsgCancel) != nil || jobState(t, jobs, id) != job.StateAwaitingHuman {
		t.Fatal("the sweep or start poll preempted download_complete")
	}

	entered, release := stallValidation(t, b)
	msgs = syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
		"download_id": 5, "filename": "paper.pdf", "size_bytes": 535, "producer": producer,
	}))
	awaitValidation(t, entered)
	if countAcks(msgs, id) != 0 || firstOfType(msgs, protocol.MsgCancel) != nil {
		t.Fatal("the worker lost the download while validation was running")
	}
	close(release)
	b.adoptionRuns.Wait()
	if countAcks(syncWithin(t, b, testSessionID), id) != 1 || jobState(t, jobs, id) != job.StateReady {
		t.Fatal("the worker did not receive an ack for the ready file")
	}
	got, err := jobs.ArtifactProducerForArtifact(t.Context(), id, "paper.pdf", digest)
	if err != nil || !artifactProducersMatch(got, producer) {
		t.Fatalf("producer for the exact file = %+v, want %+v: %v", got, producer, err)
	}
}

func TestClaimedDriveDiscardedReplyReleasesDownload(t *testing.T) {
	ctx := t.Context()
	b, jobs, cfg, _ := newBridge(t)
	id, _, success := claimedDriveDownload(t, b, jobs)
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
	// A later malformed frame discards the batch after the permit settles.
	if _, err := b.Sync(ctx, testSessionID, false, []json.RawMessage{success, json.RawMessage(`{}`)}); err == nil {
		t.Fatal("invalid batch returned a reply")
	}
	if live, err := jobs.LiveEffectPermit(ctx); err != nil || live != nil {
		t.Fatalf("discarding the reply left a live permit: %+v %v", live, err)
	}
	if err := b.SweepAdoptions(ctx); err != nil {
		t.Fatal(err)
	}
	if got := jobState(t, jobs, id); got != job.StateReady {
		t.Fatalf("sweep waited for a receipt the worker cannot send: %s", got)
	}
}

// Without a materialization claim, the result releases the file for the
// same poll to scan. Its validation must not hold the native host.
func TestDriveResultReplyDoesNotWaitForValidation(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	const session = "permit-test-holder"
	id, permit := startedGenericPermit(t, b, jobs, "slow-result")
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
	entered, release := stallValidation(t, b)

	msgs := syncWithin(t, b, session, inFrame(t, protocol.MsgProviderDriveEpochResultRequest, id, map[string]any{
		"request_id": "slow-result-0001", "drive_attempt_id": permit.DriveAttemptID, "ordinal": 0,
		"strategy": "generic", "revision": "1", "outcome": "success",
	}))
	result := firstOfType(msgs, protocol.MsgProviderDriveEpochResult)
	if result == nil || result.Payload.(*protocol.ProviderDriveEpochResultPayload).Outcome != "applied" {
		t.Fatalf("drive result reply = %+v, want applied", result)
	}
	awaitValidation(t, entered)

	// The browser's own report of the same file arrives while it is being
	// validated. It waits its turn: it is neither refused nor acknowledged.
	started := inFrame(t, protocol.MsgDownloadStarted, id, map[string]any{"download_id": 5, "filename": "paper.pdf"})
	complete := inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
		"download_id": 5, "filename": "paper.pdf", "size_bytes": 535,
		"producer": map[string]any{"effect_kind": "generic_drive", "drive_attempt_id": permit.DriveAttemptID,
			"ordinal": 0, "strategy": "generic", "revision": "1"},
	})
	if msgs := syncWithin(t, b, session, started, complete); countAcks(msgs, id) != 0 {
		t.Fatal("the download was acknowledged before its validation ended")
	}
	if got := jobState(t, jobs, id); got != job.StateValidating {
		t.Fatalf("state = %s during validation", got)
	}

	close(release)
	b.adoptionRuns.Wait()
	if got := jobState(t, jobs, id); got != job.StateReady {
		t.Fatalf("state = %s after validation, want ready", got)
	}
	if n := countEvents(t, jobs, id, "browser.adoption_deferred"); n != 0 {
		t.Errorf("%d deferrals for a file that was adopted", n)
	}
	if len(entered) != 0 {
		t.Error("the same file was validated twice")
	}
	if n := countAcks(syncWithin(t, b, session), id); n != 1 {
		t.Errorf("acks on the next poll = %d, want 1", n)
	}
	if n := countAcks(syncWithin(t, b, session), id); n != 0 {
		t.Errorf("the ack was sent again")
	}
}

func TestSlowDownloadCompleteDoesNotHoldOtherPapers(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	runSync(t, b, hello())
	slow := park(t, jobs, "slow-complete", handoffWork())
	other := park(t, jobs, "other-paper", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"})
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), slow, "paper.pdf"))
	entered, release := stallValidation(t, b)

	msgs := syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgDownloadComplete, slow, map[string]any{
		"download_id": 7, "filename": "paper.pdf", "size_bytes": 535,
	}))
	awaitValidation(t, entered)
	if countAcks(msgs, slow) != 0 {
		t.Fatal("the download was acknowledged before its validation ended")
	}
	syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgJobAccept, other, map[string]any{}))
	if n := countEvents(t, jobs, other, "browser.job_accept"); n != 1 {
		t.Fatalf("the other paper's accept was recorded %d times during the validation", n)
	}

	close(release)
	b.adoptionRuns.Wait()
	if n := countAcks(syncWithin(t, b, testSessionID), slow); n != 1 || jobState(t, jobs, slow) != job.StateReady {
		t.Fatalf("acks = %d, state = %s; want one ack for a ready job", n, jobState(t, jobs, slow))
	}
}

func TestPollValidatesOneSlowFileAtATime(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	runSync(t, b, hello())
	for _, name := range []string{"scan-one", "scan-two"} {
		id := park(t, jobs, name, work.Work{DOI: "10.1002/" + name, Title: name})
		writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
	}
	entered, release := stallValidation(t, b)
	for range 3 {
		syncWithin(t, b, testSessionID)
	}
	awaitValidation(t, entered)
	b.mu.Lock()
	running := len(b.adoptions)
	b.mu.Unlock()
	if running != 1 {
		t.Fatalf("%d poll validations run together, want 1", running)
	}
	close(release)
	b.adoptionRuns.Wait()
	// The next poll takes the next file.
	syncWithin(t, b, testSessionID)
	awaitValidation(t, entered)
}

// A browser that leaves keeps its paper but is owed no ack, and shutdown ends a
// validation without stranding the job in validating or losing the file.
func TestSlowAdoptionOutlivesItsSessionAndEndsAtShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "goodbye", true: "shutdown"}[shutdown], func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			runSync(t, b, hello())
			id := park(t, jobs, "departed", handoffWork())
			file := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
			writeFixturePDF(t, file)
			entered, release := stallValidation(t, b)
			syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
				"download_id": 7, "filename": "paper.pdf", "size_bytes": 535,
			}))
			awaitValidation(t, entered)
			if shutdown {
				b.CloseAcquisitionBackend()
				if got := jobState(t, jobs, id); got != job.StateAwaitingHuman {
					t.Fatalf("state = %s after shutdown, want awaiting_human", got)
				}
				if name, ok, err := b.settledFileIn(filepath.Dir(file)); err != nil || !ok || name != "paper.pdf" {
					t.Fatalf("landing file = %q %v %v, want it kept", name, ok, err)
				}
				return
			}
			if _, err := b.Sync(t.Context(), testSessionID, true, nil); err != nil {
				t.Fatal(err)
			}
			close(release)
			b.adoptionRuns.Wait()
			if got := jobState(t, jobs, id); got != job.StateReady {
				t.Fatalf("state = %s, want ready", got)
			}
			if len(b.adoptionAcks) != 0 {
				t.Fatalf("acks kept for a departed session: %v", b.adoptionAcks)
			}
		})
	}
}

func reportDownload(t *testing.T, id, filename string, size int) json.RawMessage {
	t.Helper()
	return inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{"download_id": 7, "filename": filename, "size_bytes": size})
}

func TestRepeatedCompletionJoinsTheRunningAdoption(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	runSync(t, b, hello())
	id := park(t, jobs, "repeated", handoffWork())
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
	entered, release := stallValidation(t, b)
	for range 5 {
		syncWithin(t, b, testSessionID, reportDownload(t, id, "paper.pdf", 535))
	}
	awaitValidation(t, entered)
	key := browserDownloadKey{JobID: id, DownloadID: 7}
	b.mu.Lock()
	first := b.pendingDownloads[key].run
	b.mu.Unlock()

	// A different report under the same ID is work of its own. An older
	// run that settles while it is queued must not touch it.
	syncWithin(t, b, testSessionID, reportDownload(t, id, "other.pdf", 99))
	// A successful older run applies whatever context it can see to its own
	// candidate, and consumes it.
	rows, err := jobs.InsertCandidates(t.Context(), id, []job.Candidate{{JobID: id, Source: "browser", URLKey: "browser-adopt:older"}})
	if err != nil || rows != 1 {
		t.Fatalf("older candidate: %d %v", rows, err)
	}
	older, err := jobs.CandidateIDByKey(t.Context(), id, "browser-adopt:older")
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	second := b.pendingDownloads[key]
	b.deliveryContexts[key] = pendingDeliveryContext{ReceivedAt: b.now(), Payload: protocol.DeliveryContextPayload{
		DownloadID: 7, Route: "resolver", SessionEvidence: "warm", PageHost: "other.example.edu",
	}}
	b.settleDownloadComplete(t.Context(), key, pendingBrowserDownload{Filename: "paper.pdf", run: first}, older, nil)
	kept, ok := b.pendingDownloads[key]
	_, delivery := b.deliveryContexts[key]
	delete(b.adoptionAcks, testSessionID)
	otherProfile := kept
	otherProfile.run = &adoptionRun{sessionID: sessB, attempt: kept.run.attempt}
	retried := kept
	retried.run = &adoptionRun{sessionID: kept.run.sessionID, attempt: kept.run.attempt + 1}
	joins := []bool{b.joinAdoption(key, kept), b.joinAdoption(key, otherProfile), b.joinAdoption(key, retried)}
	b.mu.Unlock()
	if !slices.Equal(joins, []bool{true, false, false}) {
		t.Fatalf("joins for the same report, another session, a later attempt = %v", joins)
	}
	if candidate, err := jobs.GetCandidate(t.Context(), older); err != nil || candidate.BrowserRoute != "" {
		t.Fatalf("the older candidate took the replacement's delivery context: %+v %v", candidate, err)
	}
	if second.run == first || !ok || kept.run != second.run || !kept.Adopting || kept.Filename != "other.pdf" || !delivery {
		t.Fatalf("the older run changed the replacement: %+v, delivery context kept %v", kept, delivery)
	}

	close(release)
	b.adoptionRuns.Wait()
	if len(entered) != 0 || jobState(t, jobs, id) != job.StateReady {
		t.Fatalf("extra validations = %d, state = %s", len(entered), jobState(t, jobs, id))
	}
	if n := countAcks(syncWithin(t, b, testSessionID), id); n != 1 {
		t.Fatalf("acks = %d, want 1", n)
	}
}

// The browser closes the job's tab on an ack, so a retry must end the claim of
// every report made before it, whether it was validating, queued or settled.
func TestRetryEndsEarlierReports(t *testing.T) {
	ctx := context.Background()
	b, jobs, cfg, _ := newBridge(t)
	runSync(t, b, hello())
	retry := func(id string) {
		t.Helper()
		if err := jobs.RecordEvent(ctx, id, "job.retry_requested", nil); err != nil {
			t.Fatal(err)
		}
	}
	running := park(t, jobs, "retried-running", handoffWork())
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), running, "paper.pdf"))
	entered, release := stallValidation(t, b)
	syncWithin(t, b, testSessionID, reportDownload(t, running, "paper.pdf", 535))
	awaitValidation(t, entered)
	retry(running)
	close(release)
	b.adoptionRuns.Wait()
	if len(b.pendingDownloads) != 0 || len(b.adoptionAcks) != 0 {
		t.Fatalf("a retried job kept the old report: %v, acks %v", b.pendingDownloads, b.adoptionAcks)
	}

	settled := park(t, jobs, "retried-settled", work.Work{DOI: "10.1002/example.44", Title: "Settled"})
	b.mu.Lock()
	b.adoptionAcks[testSessionID] = []adoptionAck{{jobID: settled, attempt: 1}}
	blocked := b.settlingJobs()[settled]
	b.mu.Unlock()
	if !blocked {
		t.Fatal("a job may be offered ahead of the ack that closes its old tab")
	}
	retry(settled)
	if n := countAcks(syncWithin(t, b, testSessionID), settled); n != 0 {
		t.Fatal("an ack for the earlier attempt reached the browser")
	}
}

// A browser that lost the bridge still owns the old tab, so it gets the ack;
// the browser that took over does not.
func TestLateAckGoesToTheSessionThatReported(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	version := helloWithFeatures(t, "0.15.0")
	runSyncAs(t, b, sessA, version)
	runSyncAs(t, b, sessB, version)
	if _, err := b.Claim(sessA); err != nil {
		t.Fatal(err)
	}
	id := park(t, jobs, "demoted", handoffWork())
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
	entered, release := stallValidation(t, b)
	syncWithin(t, b, sessA, reportDownload(t, id, "paper.pdf", 535))
	awaitValidation(t, entered)
	if _, err := b.Claim(sessB); err != nil {
		t.Fatal(err)
	}
	close(release)
	b.adoptionRuns.Wait()
	if n := countAcks(syncWithin(t, b, sessB), id); n != 0 {
		t.Fatal("the new holder got an ack for a download it did not report")
	}
	if n := countAcks(syncWithin(t, b, sessA), id); n != 1 {
		t.Fatalf("acks to the reporting session = %d, want 1", n)
	}
}

// Once the wait has ended it stays ended: a run that settles in the same moment
// must not leave the next file of that poll waiting without a bound.
func TestEndedAdoptionWaitStaysEnded(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	entered, _ := stallValidation(t, b)
	wait, cancel := context.WithCancel(context.Background())
	cancel()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, name := range []string{"wait-one", "wait-two"} {
			id := park(t, jobs, name, work.Work{DOI: "10.1002/" + name, Title: name})
			writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
			b.startAdoption(wait, id, pendingBrowserDownload{Filename: "paper.pdf"}, nil, func(context.Context, int64, error) {})
		}
	}()
	select {
	case <-returned:
	case <-time.After(20 * time.Second):
		t.Fatal("the second file waited on a spent budget")
	}
	awaitValidation(t, entered)
}
