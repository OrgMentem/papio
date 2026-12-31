// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/work"
)

func TestSweepAdoptionGivesHeldGenericPermitOneReceiptWindow(t *testing.T) {
	for _, result := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost", true: "arrived"}[result], func(t *testing.T) {
			ctx := t.Context()
			b, jobs, cfg, _ := newBridge(t)
			id, permit := startedGenericPermit(t, b, jobs, "receipt-window")
			other := park(t, jobs, "unrelated-file", handoffWork())
			now := time.Now()
			b.now = func() time.Time { return now }
			for _, key := range []string{id, other} {
				writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), key, "paper.pdf"))
			}
			check := func(key, state string) {
				t.Helper()
				row, err := jobs.Get(ctx, key)
				if err != nil || row.State != state {
					t.Fatalf("want %s for %s: row=%+v err=%v", state, key, row, err)
				}
			}
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			check(id, job.StateAwaitingHuman)
			check(other, job.StateReady)
			now = now.Add(9 * time.Second)
			if _, ok := b.scanAdoptionDir(ctx, id); ok {
				t.Fatal("poll consumed the file before the receipt deadline")
			}
			if result {
				frames, err := b.providerDriveEpochResult(ctx, id, &protocol.ProviderDriveEpochResultRequestPayload{
					DriveAttemptID: permit.DriveAttemptID, Ordinal: 0, Strategy: "generic", Revision: "1", Outcome: "success",
				})
				if err != nil || permitOutcome(t, frames) != "applied" {
					t.Fatalf("worker could not finish the permit: %v", err)
				}
			} else {
				now = now.Add(time.Second)
			}
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			check(id, job.StateReady)
			live, err := jobs.LiveEffectPermit(ctx)
			if err != nil || result && live != nil || !result && (live == nil || live.ID != permit.ID) {
				t.Fatalf("only the worker result should settle this permit: %+v %v", live, err)
			}
		})
	}
}

func TestClaimedDriveLostDownloadReport(t *testing.T) {
	for _, recovery := range []string{"poll", "sweep"} {
		t.Run(recovery, func(t *testing.T) {
			ctx := t.Context()
			b, jobs, cfg, _ := newBridge(t)
			id, _, success := claimedDriveDownload(t, b, jobs)
			now := time.Now()
			b.now = func() time.Time { return now }
			path := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
			writeFixturePDF(t, path)
			// The original held-permit window is almost spent. Success must
			// release the lane but give the separate report its own chance.
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			now = now.Add(9 * time.Second)
			// The scheduler runs without the bridge lock. An overlapping
			// poll must not start the original reply's clock.
			var pollErr, sweepErr error
			var swept *job.Row
			b.scheduleEligibleCandidates = func(ctx context.Context, limit int, cursor job.CandidateScheduleCursor) (job.CandidateSchedulePage, error) {
				_, pollErr = b.Sync(ctx, testSessionID, false, nil)
				now = now.Add(claimedDownloadGrace + time.Second)
				sweepErr = b.SweepAdoptions(ctx)
				if sweepErr == nil {
					swept, sweepErr = jobs.Get(ctx, id)
				}
				return jobs.ScheduleEligibleBrowserCandidates(ctx, limit, cursor)
			}
			runSync(t, b, success)
			b.scheduleEligibleCandidates = nil
			if pollErr != nil || sweepErr != nil || swept == nil || swept.State != job.StateAwaitingHuman {
				t.Fatalf("download before the result left: row=%+v poll=%v sweep=%v", swept, pollErr, sweepErr)
			}
			other := park(t, jobs, "other-download", work.Work{DOI: "10.1002/other", Title: "Another Paper"})
			writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), other, "other.pdf"))
			now = now.Add(claimedDownloadGrace - time.Millisecond)
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			if jobState(t, jobs, other) != job.StateReady {
				t.Fatal("waiting for one report blocked an unrelated file")
			}
			msgs, _ := runSync(t, b, success)
			result := firstOfType(msgs, protocol.MsgProviderDriveEpochResult)
			if result == nil || result.Payload.(*protocol.ProviderDriveEpochResultPayload).Outcome != "duplicate" ||
				jobState(t, jobs, id) != job.StateAwaitingHuman {
				t.Fatalf("expected a duplicate result and a pending download: %v", msgs)
			}
			now = now.Add(time.Millisecond)
			if recovery == "poll" {
				runSync(t, b)
			} else if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			if got := jobState(t, jobs, id); got != job.StateReady {
				t.Fatalf("lost report or duplicate delayed recovery: %s", got)
			}
			if n := countEvents(t, jobs, id, "browser.download_complete"); n != 0 {
				t.Fatalf("scan manufactured %d completion events", n)
			}
		})
	}
}

func TestClaimedDriveReceiptWindowDoesNotCrossFences(t *testing.T) {
	for _, change := range []string{"superseded", "retry", "holder"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			b, jobs, cfg, _ := newBridge(t)
			id, producer, success := claimedDriveDownload(t, b, jobs)
			if change == "superseded" {
				if err := jobs.RecordEvent(ctx, id, "browser.provider_drive_epoch_superseded", map[string]any{
					"drive_attempt_id": producer.DriveAttemptID, "ordinal": *producer.Ordinal,
					"strategy": producer.Strategy, "revision": producer.Revision,
				}); err != nil {
					t.Fatal(err)
				}
			}
			runSync(t, b, success)
			switch change {
			case "retry":
				if err := jobs.RecordEvent(ctx, id, "job.retry_requested", nil); err != nil {
					t.Fatal(err)
				}
			case "holder":
				runSyncAs(t, b, sessB, routeEpochHello(t))
				if _, err := b.Claim(sessB); err != nil {
					t.Fatal(err)
				}
			}
			writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
			if name, ok := b.scanAdoptionDir(ctx, id); !ok || name != "paper.pdf" {
				t.Fatal("an old drive held back the current file")
			}
		})
	}
}

// The sweep can publish the artifact before download_complete arrives. Replays
// must bind to that accepted candidate, including when delivery_context is late.
func TestDownloadCompleteAfterSweepIsIdempotent(t *testing.T) {
	for _, contextFirst := range []bool{false, true} {
		name := "context_after"
		if contextFirst {
			name = "context_before"
		}
		t.Run(name, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t) // uses storetest.DataDir
			ctx := context.Background()
			runSync(t, b, hello())
			id := park(t, jobs, "swept-completion", handoffWork())
			writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			before, err := jobs.Get(ctx, id)
			if err != nil || before.State != job.StateReady {
				t.Fatalf("sweep: row=%+v err=%v", before, err)
			}
			eventsBefore, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			// A replay must never invoke validation again.
			validate := b.svc.Validate
			validationCalls := 0
			b.svc.Validate = func(ctx context.Context, path, mime string, expected work.Work) (pdf.ValidationReport, error) {
				validationCalls++
				return validate(ctx, path, mime, expected)
			}
			for range 2 {
				key := browserDownloadKey{JobID: id, DownloadID: 7}
				provenance := inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
					"download_id": 7, "route": "resolver", "session_evidence": "warm", "page_host": "provider.example.edu",
				})
				if contextFirst {
					runSync(t, b, provenance)
				}
				msgs, _ := runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
					"download_id": 7, "filename": "paper.pdf", "size_bytes": 533,
				}))
				ack := firstOfType(msgs, protocol.MsgAck)
				if ack == nil || ack.JobID != id {
					t.Fatalf("completion ack = %+v", ack)
				}
				if !contextFirst {
					if pending := b.pendingDownloads[key]; pending.CandidateID != before.SelectedCandidateID || pending.Adopting {
						t.Errorf("completion did not recover the swept candidate: %+v", pending)
					}
					// An unrelated download's context cannot annotate the winner.
					runSync(t, b, inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
						"download_id": 8, "route": "direct", "session_evidence": "none",
					}))
					runSync(t, b, provenance)
				}
				if _, ok := b.pendingDownloads[key]; ok {
					t.Error("completed download remains pending after delivery context")
				}
				if _, ok := b.deliveryContexts[key]; ok {
					t.Error("paired delivery context remains pending")
				}
			}
			after, err := jobs.Get(ctx, id)
			if validationCalls != 0 {
				t.Errorf("duplicate validated %d times", validationCalls)
			}
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("duplicate changed job: before=%+v after=%+v err=%v", before, after, err)
			}
			candidate, err := jobs.GetCandidate(ctx, before.SelectedCandidateID)
			if err != nil || candidate.BrowserRoute != "resolver" || candidate.SessionEvidence != "warm" {
				t.Fatalf("candidate provenance = %+v err=%v", candidate, err)
			}
			eventsAfter, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if len(eventsAfter) < len(eventsBefore) || !reflect.DeepEqual(eventsBefore, eventsAfter[:len(eventsBefore)]) {
				t.Fatal("original events changed")
			}
			for _, event := range eventsAfter[len(eventsBefore):] {
				if event["kind"] == "browser.adoption_deferred" || event["kind"] == "job.transition" {
					t.Errorf("successful duplicate produced %+v", event)
				}
			}
		})
	}
}

// Reproduce success -> uncorrelated sweep -> started -> complete -> context.
// A completed producer epoch predates adoption, but no filename+SHA producer
// observation exists. Accepting the artifact is not authority to attach the
// late frame's producer or delivery metadata.
func TestDownloadCompleteAfterUncorrelatedSweepDoesNotDeferAdoption(t *testing.T) {
	for _, mode := range []string{"context_after", "long_filename", "context_before", "diagnostic_retry", "restart", "sanitized"} {
		t.Run(mode, func(t *testing.T) {
			filename := "paper.pdf"
			if mode == "long_filename" {
				filename = strings.Repeat("Long_Paper_Title_", 8) + ".pdf"
			}
			b, jobs, cfg, _ := newBridge(t)
			ctx := context.Background()
			effectPermitHolder(t, b)
			id := park(t, jobs, "uncorrelated-swept-completion", handoffWork())
			attempt := "swept-producer-attempt"
			effectPermitOffer(t, jobs, id, attempt, "swept-producer-domain")
			frames, err := b.providerDriveEpochStart(ctx, id, &protocol.ProviderDriveEpochStartRequestPayload{
				DriveAttemptID: attempt, Ordinal: 0, Strategy: "generic", Revision: "1",
			})
			if err != nil || permitOutcome(t, frames) != "started" {
				t.Fatalf("start: %v", err)
			}
			frames, err = b.providerDriveEpochResult(ctx, id, &protocol.ProviderDriveEpochResultRequestPayload{
				DriveAttemptID: attempt, Ordinal: 0, Strategy: "generic", Revision: "1", Outcome: "success",
			})
			if err != nil || permitOutcome(t, frames) != "applied" {
				t.Fatalf("result: %v", err)
			}
			identity := job.EffectPermitIdentity{
				JobID: id, Kind: job.GenericDrive, DriveAttemptID: attempt, Ordinal: 0, Strategy: "generic", Revision: "1",
			}
			permitBefore, err := jobs.GetEffectPermitByIdentity(ctx, identity)
			if err != nil || permitBefore == nil || permitBefore.Status != job.EffectPermitSettled {
				t.Fatalf("success did not settle permit: %+v %v", permitBefore, err)
			}
			path := filepath.Join(cfg.EffectiveAdoptionRoot(), id, filename)
			body := adoptionProbePDF(handoffWork().DOI)
			writeAdoptionProbeFile(t, path, body)
			sourceSHA, err := fileDigest(path)
			if err != nil {
				t.Fatal(err)
			}
			validationCalls := 0
			b.svc.Validate = func(ctx context.Context, path, mime string, expected work.Work) (pdf.ValidationReport, error) {
				validationCalls++
				return adoptionProbeValidate(ctx, path, mime, expected)
			}
			wantValidations := 1
			if mode == "sanitized" {
				enableAdoptionSanitization(t, b)
				wantValidations = 2
			}
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			before, err := jobs.Get(ctx, id)
			if err != nil || before.State != job.StateReady || validationCalls != wantValidations {
				t.Fatalf("sweep: row=%+v validations=%d err=%v", before, validationCalls, err)
			}
			assertUncorrelated := func() {
				t.Helper()
				producer, err := jobs.ArtifactProducerForArtifact(ctx, id, filename, sourceSHA)
				if err != nil || producer != nil {
					t.Fatalf("sweep/late frame invented producer correlation: %+v %v", producer, err)
				}
			}
			assertUncorrelated()
			// An internal replay has no delivery metadata to resolve. The new
			// completion disposition must not make a sweep report a failure.
			candidateID, err := b.ingestAdoptedFile(ctx, id, filename, nil, nil)
			if err != nil || candidateID != before.SelectedCandidateID {
				t.Fatalf("internal ready replay: candidate=%d err=%v", candidateID, err)
			}
			ordinal := int64(0)
			producer := &job.ArtifactProducerIdentity{
				Kind: job.GenericDrive, DriveAttemptID: attempt, Ordinal: &ordinal, Strategy: "generic", Revision: "1",
			}
			runSyncAs(t, b, "permit-test-holder", inFrame(t, protocol.MsgDownloadStarted, id, map[string]any{
				"download_id": 7, "filename": filename,
			}))
			contextFrame := inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
				"download_id": 7, "route": "direct", "session_evidence": "none", "page_host": "provider.example.edu",
			})
			if mode == "context_before" {
				runSyncAs(t, b, "permit-test-holder", contextFrame)
			}
			if mode == "diagnostic_retry" {
				if _, err := jobs.S.DB().ExecContext(ctx, `CREATE TRIGGER fail_provenance_diagnostic
					BEFORE INSERT ON events WHEN NEW.kind = 'browser.delivery_provenance_unconfirmed'
					BEGIN SELECT RAISE(ABORT, 'diagnostic write failed'); END`); err != nil {
					t.Fatal(err)
				}
			}
			payload := map[string]any{"download_id": 7, "filename": filename, "size_bytes": len(body), "producer": producer}
			complete := inFrame(t, protocol.MsgDownloadComplete, id, payload)
			msgs, _ := runSyncAs(t, b, "permit-test-holder", complete)
			if firstOfType(msgs, protocol.MsgAck) == nil {
				t.Fatal("completion was not acknowledged")
			}
			key := browserDownloadKey{JobID: id, DownloadID: 7}
			if mode == "diagnostic_retry" {
				if _, ok := b.pendingDownloads[key]; !ok {
					t.Fatal("failed diagnostic lost retryable metadata")
				}
				if _, err := jobs.S.DB().ExecContext(ctx, `DROP TRIGGER fail_provenance_diagnostic`); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "restart" {
				b = NewBridge(jobs, b.svc, b.triage, b.watchRunner, b.preview, b.captureStore, b.holdings, b.zotio, cfg, b.Version)
				effectPermitHolder(t, b)
			}
			runSyncAs(t, b, "permit-test-holder", contextFrame)
			assertCleared := func() {
				t.Helper()
				if _, ok := b.pendingDownloads[key]; ok {
					t.Error("unconfirmed completion remains pending")
				}
				if _, ok := b.deliveryContexts[key]; ok {
					t.Error("unconfirmed context remains pending")
				}
			}
			assertCleared()
			// Neither repeated contexts nor a replayed completion may rebuild
			// metadata, create another diagnostic, or invent provenance.
			for range 2 {
				runSyncAs(t, b, "permit-test-holder", contextFrame, complete, contextFrame)
				assertCleared()
			}
			// The disposition is download-scoped, not a blanket job tombstone.
			runSyncAs(t, b, "permit-test-holder", inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
				"download_id": 8, "route": "resolver", "session_evidence": "warm",
			}))
			if _, ok := b.deliveryContexts[browserDownloadKey{JobID: id, DownloadID: 8}]; !ok {
				t.Fatal("unrelated download context was discarded")
			}
			assertUncorrelated()
			after, err := jobs.Get(ctx, id)
			if err != nil || !reflect.DeepEqual(before, after) || validationCalls != wantValidations {
				t.Fatalf("late frames changed ready job: %+v validations=%d err=%v", after, validationCalls, err)
			}
			candidate, err := jobs.GetCandidate(ctx, before.SelectedCandidateID)
			if err != nil || candidate.BrowserRoute != "" || candidate.SessionEvidence != "" {
				t.Fatalf("unproven frame applied provenance: %+v %v", candidate, err)
			}
			permitAfter, err := jobs.GetEffectPermitByIdentity(ctx, identity)
			if err != nil || !reflect.DeepEqual(permitBefore, permitAfter) {
				t.Fatalf("late frame changed producer: %+v %v", permitAfter, err)
			}
			events, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			diagnostics := 0
			for _, event := range events {
				if event["kind"] == deliveryProvenanceUnconfirmedEvent {
					diagnostics++
					detail := event["detail"].(map[string]any)
					if detail["filename"] != filename || detail["reason"] != errDeliveryProvenanceUnconfirmed.Error() {
						t.Errorf("unconfirmed provenance diagnostic: %+v", event)
					}
				}
				if event["kind"] == "browser.adoption_deferred" {
					t.Errorf("already published artifact reported as deferred adoption: %+v", event)
				}
			}
			if diagnostics != 1 {
				t.Errorf("unconfirmed provenance diagnostics = %d, want 1", diagnostics)
			}
		})
	}
}

func TestDownloadCompleteAfterSweepRefusesUnprovenArtifact(t *testing.T) {
	for _, mode := range []string{"different_bytes", "missing_download", "symlink", "missing_artifact", "wrong_candidate", "imported"} {
		t.Run(mode, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			ctx := context.Background()
			runSync(t, b, hello())
			id := park(t, jobs, "unproven-completion", handoffWork())
			path := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
			writeFixturePDF(t, path)
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			row, err := jobs.Get(ctx, id)
			if err != nil || row.State != job.StateReady {
				t.Fatalf("sweep: row=%+v err=%v", row, err)
			}
			artifactPath, err := b.svc.Artifacts.ArtifactPath(row.ArtifactSHA256)
			if err != nil {
				t.Fatal(err)
			}
			// A prior unconfirmed disposition must never bypass file, digest,
			// candidate, or state checks on a subsequent completion.
			ordinal := int64(0)
			runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
				"download_id": 7, "filename": "paper.pdf", "size_bytes": 533,
				"producer": &job.ArtifactProducerIdentity{
					Kind: job.GenericDrive, DriveAttemptID: "unconfirmed-attempt", Ordinal: &ordinal, Strategy: "generic", Revision: "1",
				},
			}))
			if unconfirmed, err := b.deliveryProvenanceUnconfirmed(ctx, browserDownloadKey{JobID: id, DownloadID: 7}); err != nil || !unconfirmed {
				t.Fatalf("initial disposition: unconfirmed=%v err=%v", unconfirmed, err)
			}
			switch mode {
			case "different_bytes":
				err = os.WriteFile(path, []byte("different download"), 0o600)
			case "missing_download":
				err = os.Remove(path)
			case "symlink":
				if err = os.Remove(path); err == nil {
					adoptionTestSymlink(t, artifactPath, path)
				}
			case "missing_artifact":
				err = os.Remove(artifactPath)
			case "wrong_candidate":
				_, err = jobs.S.DB().ExecContext(ctx, "UPDATE candidates SET url_key = 'browser-adopt:other' WHERE id = ?", row.SelectedCandidateID)
			case "imported":
				err = jobs.Transition(ctx, id, job.StateReady, job.StateImported, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := jobs.Get(ctx, id)
			runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
				"download_id": 7, "filename": "paper.pdf", "size_bytes": 533,
			}), inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
				"download_id": 7, "route": "resolver", "session_evidence": "warm",
			}))
			if pending := b.pendingDownloads[browserDownloadKey{JobID: id, DownloadID: 7}]; pending.CandidateID != 0 {
				t.Fatalf("unproven download acquired a candidate: %+v", pending)
			}
			after, err := jobs.Get(ctx, id)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("refused completion changed job: %+v err=%v", after, err)
			}
			candidate, err := jobs.GetCandidate(ctx, row.SelectedCandidateID)
			if err != nil || candidate.BrowserRoute != "" {
				t.Fatalf("unproven download applied provenance: %+v err=%v", candidate, err)
			}
			events, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event["kind"] == "browser.adoption_deferred" {
					return
				}
			}
			t.Fatal("unproven completion silently accepted")
		})
	}
}

func TestDownloadCompleteReadyProducerRequiresPriorExactEvidence(t *testing.T) {
	for _, name := range []string{
		"exact", "recovered", "uncorrelated", "mismatch", "ambiguous", "forged_filename", "forged_digest",
		"sanitized_exact", "sanitized_recovered", "sanitized_uncorrelated", "sanitized_mismatch",
		"sanitized_ambiguous", "sanitized_forged_filename", "sanitized_forged_digest",
	} {
		t.Run(name, func(t *testing.T) {
			mode := strings.TrimPrefix(name, "sanitized_")
			b, jobs, cfg, _ := newBridge(t)
			ctx := context.Background()
			effectPermitHolder(t, b)
			id := park(t, jobs, "ready-producer", handoffWork())
			attempt := "ready-producer-attempt"
			effectPermitOffer(t, jobs, id, attempt, "ready-producer-domain")
			frames, err := b.providerDriveEpochStart(ctx, id, &protocol.ProviderDriveEpochStartRequestPayload{
				DriveAttemptID: attempt, Ordinal: 0, Strategy: "generic", Revision: "1",
			})
			if err != nil || permitOutcome(t, frames) != "started" {
				t.Fatalf("start: %v", err)
			}
			path := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
			writeFixturePDF(t, path)
			digest, err := fileDigest(path)
			if err != nil {
				t.Fatal(err)
			}
			ordinal := int64(0)
			producer := &job.ArtifactProducerIdentity{
				Kind: job.GenericDrive, DriveAttemptID: attempt, Ordinal: &ordinal, Strategy: "generic", Revision: "1",
			}
			if mode != "uncorrelated" {
				evidenceFilename, evidenceDigest := "paper.pdf", digest
				if mode == "forged_filename" {
					// Identical bytes under a different name are not authority
					// for the filename supplied by the late completion.
					evidenceFilename = "original.pdf"
					writeFixturePDF(t, filepath.Join(filepath.Dir(path), evidenceFilename))
				}
				if mode == "forged_digest" {
					evidenceDigest = strings.Repeat("0", 64)
				}
				if err := b.persistArtifactCorrelation(ctx, id, evidenceFilename, evidenceDigest, producer); err != nil {
					t.Fatal(err)
				}
			}
			other := *producer
			other.DriveAttemptID = "different-producer-attempt"
			if mode == "ambiguous" {
				if err := b.persistArtifactCorrelation(ctx, id, "paper.pdf", digest, &other); err != nil {
					t.Fatal(err)
				}
			}
			// Publish without bridge settlement: the crash/interleaving window
			// after validation commits but before the exact permit is released.
			if strings.HasPrefix(name, "sanitized_") {
				enableAdoptionSanitization(t, b)
			}
			candidateID, err := b.svc.AdoptDownloadCandidate(ctx, id, path)
			if err != nil {
				t.Fatal(err)
			}
			before, err := jobs.Get(ctx, id)
			if err != nil || before.State != job.StateReady {
				t.Fatalf("adopt: %+v %v", before, err)
			}
			var evidenceBefore int
			if err := jobs.S.DB().QueryRowContext(ctx, `SELECT count(*) FROM events WHERE job_id = ? AND kind = 'browser.download_complete' AND json_extract(detail_json, '$.sha256') IS NOT NULL`, id).Scan(&evidenceBefore); err != nil {
				t.Fatal(err)
			}
			supplied := producer
			if mode == "mismatch" {
				supplied = &other
			}
			accepted := mode == "exact" || mode == "recovered"
			unconfirmed := mode == "uncorrelated" || mode == "forged_filename" || mode == "forged_digest"
			for range 2 {
				payload := map[string]any{"download_id": 7, "filename": "paper.pdf", "size_bytes": 533}
				if mode != "recovered" {
					payload["producer"] = supplied
				}
				msgs, _ := runSyncAs(t, b, "permit-test-holder", inFrame(t, protocol.MsgDownloadComplete, id, payload))
				if firstOfType(msgs, protocol.MsgAck) == nil {
					t.Fatal("completion was not acknowledged")
				}
				pending := b.pendingDownloads[browserDownloadKey{JobID: id, DownloadID: 7}]
				if accepted && pending.CandidateID != candidateID || !accepted && pending.CandidateID != 0 {
					t.Fatalf("producer %s candidate binding: %+v", mode, pending)
				}
			}
			runSyncAs(t, b, "permit-test-holder", inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
				"download_id": 7, "route": "resolver", "session_evidence": "warm",
			}))
			candidate, err := jobs.GetCandidate(ctx, candidateID)
			wantRoute := ""
			if accepted {
				wantRoute = "resolver"
			}
			if err != nil || candidate.BrowserRoute != wantRoute {
				t.Fatalf("producer %s provenance: %+v %v", mode, candidate, err)
			}
			permit, err := jobs.GetEffectPermitByIdentity(ctx, job.EffectPermitIdentity{
				JobID: id, Kind: job.GenericDrive, DriveAttemptID: attempt, Ordinal: 0, Strategy: "generic", Revision: "1",
			})
			wantStatus := job.EffectPermitHeld
			if accepted {
				wantStatus = job.EffectPermitSettled
			}
			if err != nil || permit == nil || permit.Status != wantStatus {
				t.Fatalf("permit: %+v err=%v want=%s", permit, err, wantStatus)
			}
			var evidenceAfter int
			if err := jobs.S.DB().QueryRowContext(ctx, `SELECT count(*) FROM events WHERE job_id = ? AND kind = 'browser.download_complete' AND json_extract(detail_json, '$.sha256') IS NOT NULL`, id).Scan(&evidenceAfter); err != nil {
				t.Fatal(err)
			}
			if evidenceAfter != evidenceBefore {
				t.Fatal("ready completion minted fresh producer authority")
			}
			after, err := jobs.Get(ctx, id)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("producer replay changed job: %+v %v", after, err)
			}
			events, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			deferred, diagnostics := false, 0
			for _, event := range events {
				deferred = deferred || event["kind"] == "browser.adoption_deferred"
				if event["kind"] == deliveryProvenanceUnconfirmedEvent {
					diagnostics++
				}
			}
			if deferred != (!accepted && !unconfirmed) {
				t.Fatalf("deferred=%v accepted=%v unconfirmed=%v", deferred, accepted, unconfirmed)
			}
			wantDiagnostics := 0
			if unconfirmed {
				wantDiagnostics = 1
			}
			if diagnostics != wantDiagnostics {
				t.Fatalf("diagnostics=%d, want %d", diagnostics, wantDiagnostics)
			}
		})
	}
}

func TestDownloadCompleteRefusesUnsuccessfulTerminalJob(t *testing.T) {
	for _, state := range []string{job.StateCancelled, job.StateFailed, job.StateUnavailable} {
		t.Run(state, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			ctx := context.Background()
			runSync(t, b, hello())
			id := park(t, jobs, "terminal-completion", handoffWork())
			if err := jobs.Transition(ctx, id, job.StateAwaitingHuman, state, nil); err != nil {
				t.Fatal(err)
			}
			writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
			before, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
				"download_id": 7, "filename": "paper.pdf", "size_bytes": 533,
			}))
			after, err := jobs.Get(ctx, id)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("terminal completion changed job: %+v %v", after, err)
			}
			if candidateID := b.pendingDownloads[browserDownloadKey{JobID: id, DownloadID: 7}].CandidateID; candidateID != 0 {
				t.Fatalf("terminal completion bound candidate %d", candidateID)
			}
			events, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event["kind"] == "browser.adoption_deferred" {
					return
				}
			}
			t.Fatal("terminal completion silently accepted")
		})
	}
}

// Reproduces job_272d01737a12bbb6a68958eab1 (2026-09-24): a Firefox stream
// capture landed, the sweep promoted it to ready, SweepTerminalAdoptions
// collected the landing directory, and only then did the extension report
// download_complete and delivery_context for the same download. Each frame
// re-ran adoption against a directory that no longer existed and recorded
// browser.adoption_deferred, naming the legacy root the job never used.
func TestDownloadCompleteAfterReadyCollectionIsQuiet(t *testing.T) {
	for _, mode := range []string{"same_download", "later_download", "deferred_publication"} {
		t.Run(mode, func(t *testing.T) {
			b, jobs, cfg, data := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
				// Production layout: the effective root is distinct from the
				// drain-only <data_dir>/adoptions legacy root.
				cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "Downloads", "papio")
			})
			if len(cfg.AdoptionRoots()) != 2 {
				t.Fatalf("adoption roots = %v, want effective and legacy", cfg.AdoptionRoots())
			}
			ctx := context.Background()
			runSync(t, b, hello())
			id := park(t, jobs, "stream-capture-ready", handoffWork())
			runSync(t, b,
				inFrame(t, protocol.MsgViewerCapture, id, map[string]any{"mechanism": "stream_capture"}),
				inFrame(t, protocol.MsgDownloadStarted, id, map[string]any{"download_id": 2, "filename": "paper.pdf"}),
			)
			landed := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
			writeFixturePDF(t, landed)
			// A directory at the destination postpones the filing, so the job
			// leaves validating once before it is promoted.
			var blocked string
			if mode == "deferred_publication" {
				body, err := os.ReadFile(landed)
				if err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(body)
				if blocked, err = b.svc.Artifacts.ArtifactPath(hex.EncodeToString(sum[:])); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(blocked, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.SweepAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			if blocked != "" {
				recovery := b.svc.PreparedPublicationRecovery()
				if err := recovery.RunDue(ctx); err != nil {
					t.Fatal(err)
				}
				if parked, err := jobs.Get(ctx, id); err != nil || parked.State != job.StateRetryWait {
					t.Fatalf("parked: row=%+v err=%v", parked, err)
				}
				if err := os.Remove(blocked); err != nil {
					t.Fatal(err)
				}
				if err := recovery.RunDue(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.SweepTerminalAdoptions(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(cfg.EffectiveAdoptionRoot(), id)); !os.IsNotExist(err) {
				t.Fatalf("ready landing directory was not collected: %v", err)
			}
			before, err := jobs.Get(ctx, id)
			if err != nil || before.State != job.StateReady {
				t.Fatalf("sweep: row=%+v err=%v", before, err)
			}
			downloadID := 2
			if mode == "later_download" {
				// A download that starts after the promotion cannot have
				// produced it; its missing file stays a deferred adoption.
				downloadID = 3
				runSync(t, b, inFrame(t, protocol.MsgDownloadStarted, id, map[string]any{"download_id": downloadID, "filename": "paper.pdf"}))
			}
			eventsBefore, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				msgs, _ := runSync(t, b,
					inFrame(t, protocol.MsgDownloadComplete, id, map[string]any{
						"download_id": downloadID, "filename": "paper.pdf", "size_bytes": 533,
					}),
					inFrame(t, protocol.MsgDeliveryContext, id, map[string]any{
						"download_id": downloadID, "route": "direct", "session_evidence": "fresh_auth",
					}),
				)
				if firstOfType(msgs, protocol.MsgAck) == nil {
					t.Fatal("completion was not acknowledged")
				}
			}
			after, err := jobs.Get(ctx, id)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("late completion changed ready job: %+v err=%v", after, err)
			}
			candidate, err := jobs.GetCandidate(ctx, before.SelectedCandidateID)
			if err != nil || candidate.BrowserRoute != "" || candidate.SessionEvidence != "" {
				t.Fatalf("byte-less completion applied provenance: %+v err=%v", candidate, err)
			}
			eventsAfter, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var deferred []map[string]any
			diagnostics := 0
			for _, event := range eventsAfter[len(eventsBefore):] {
				switch event["kind"] {
				case "browser.adoption_deferred":
					deferred = append(deferred, event)
				case deliveryProvenanceUnconfirmedEvent:
					diagnostics++
				case "browser.download_complete", "browser.delivery_context":
				default:
					t.Errorf("late completion produced %+v", event)
				}
			}
			key := browserDownloadKey{JobID: id, DownloadID: int64(downloadID)}
			if mode != "later_download" {
				if len(deferred) != 0 {
					t.Fatalf("adopted download reported as deferred: %+v", deferred)
				}
				if diagnostics != 1 {
					t.Fatalf("unconfirmed provenance diagnostics = %d, want 1", diagnostics)
				}
				if _, ok := b.pendingDownloads[key]; ok {
					t.Error("adopted download remains pending")
				}
				if _, ok := b.deliveryContexts[key]; ok {
					t.Error("adopted download context remains pending")
				}
				return
			}
			if len(deferred) == 0 || diagnostics != 0 {
				t.Fatalf("later download: deferred=%d diagnostics=%d, want deferral only", len(deferred), diagnostics)
			}
			// Both roots lack the job directory; the reason must name the
			// effective root, not the drain-only legacy root.
			realData, err := filepath.EvalSymlinks(data)
			if err != nil {
				t.Fatal(err)
			}
			reason, _ := deferred[0]["detail"].(map[string]any)["reason"].(string)
			if !strings.Contains(reason, filepath.Join(realData, "Downloads", "papio")) || strings.Contains(reason, filepath.Join(realData, "adoptions")) {
				t.Fatalf("deferral reason %q does not name the effective root", reason)
			}
		})
	}
}

// providerDriveEpochResult applies one result as the current holder.
func (b *Bridge) providerDriveEpochResult(ctx context.Context, jobID string, p *protocol.ProviderDriveEpochResultRequestPayload) ([]json.RawMessage, error) {
	var downloads downloadReply
	frames, err := b.providerDriveEpochResultForSession(ctx, jobID, p, true, &downloads)
	downloads.finish(b, err == nil && ctx.Err() == nil)
	return frames, err
}
