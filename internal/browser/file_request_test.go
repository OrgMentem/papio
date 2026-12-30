// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

// proveSessionServes shows that an unrelated request and another paper's frame
// are served while a file request is stalled, and returns the reply's seq.
func proveSessionServes(t *testing.T, b *Bridge, jobs *job.Store, sessionID, other string) int64 {
	t.Helper()
	before := countEvents(t, jobs, other, "browser.job_accept")
	msgs := syncWithin(t, b, sessionID, inFrame(t, protocol.MsgJobAccept, other, map[string]any{}),
		inFrame(t, protocol.MsgWatchListRequest, "", protocol.WatchListRequestPayload{RequestID: "unrelated-0001"}))
	reply := firstOfType(msgs, protocol.MsgWatchListResponse)
	if reply == nil || countEvents(t, jobs, other, "browser.job_accept") != before+1 {
		t.Fatalf("unrelated frames were not served during the stall: %v", msgs)
	}
	return reply.Seq
}

func TestStalledFileRequestsAnswerLaterWithoutHoldingTheSession(t *testing.T) {
	type setup func(t *testing.T, b *Bridge, jobs *job.Store, root string) json.RawMessage
	grabSetup := func(frame func(t *testing.T, grabID, picked string) json.RawMessage) setup {
		return func(t *testing.T, b *Bridge, jobs *job.Store, root string) json.RawMessage {
			vor, preprint := versionPair()
			picked := parkManualDownload(t, jobs, "wr_stall_vor", vor)
			parkManualDownload(t, jobs, "wr_stall_pre", preprint)
			return frame(t, parkedGrabWithPool(t, b, root, exoticExcerpt(vor), "Stalled grab"), picked)
		}
	}
	for _, tc := range []struct {
		name, reply string
		setup       setup
		outcome     func(payload any) string
		want        string
	}{
		{"pdf_supply", protocol.MsgPdfSupplyResult, func(t *testing.T, b *Bridge, jobs *job.Store, _ string) json.RawMessage {
			id := settleUnavailable(t, jobs, "wr_stall_supply", handoffWork())
			pickedPDF(t, b, id, "supplied-01.pdf")
			return inFrame(t, protocol.MsgPdfSupplyRequest, "", protocol.PdfSupplyRequestPayload{RequestID: "stalled-0001", JobID: id, Filename: "supplied-01.pdf"})
		}, func(p any) string {
			r := p.(*protocol.PdfSupplyResultPayload)
			return r.RequestID + " " + r.Outcome + " " + r.State
		}, "stalled-0001 accepted ready"},
		{"pdf_grab_suggest", protocol.MsgPdfGrabSuggestResponse, grabSetup(func(t *testing.T, grabID, _ string) json.RawMessage {
			return inFrame(t, protocol.MsgPdfGrabSuggestRequest, "", protocol.PdfGrabSuggestRequestPayload{RequestID: "stalled-0001", GrabID: grabID})
		}), func(p any) string {
			r := p.(*protocol.PdfGrabSuggestResponsePayload)
			return fmt.Sprint(r.RequestID, " ", r.Outcome, " ", len(r.Suggestions))
		}, "stalled-0001 ok 2"},
		{"pdf_grab_confirm", protocol.MsgPdfGrabConfirmResponse, grabSetup(func(t *testing.T, grabID, picked string) json.RawMessage {
			return inFrame(t, protocol.MsgPdfGrabConfirmRequest, "", protocol.PdfGrabConfirmRequestPayload{RequestID: "stalled-0001", GrabID: grabID, JobID: picked})
		}), func(p any) string {
			r := p.(*protocol.PdfGrabConfirmResponsePayload)
			return r.RequestID + " " + r.Outcome
		}, "stalled-0001 job_created"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			version := helloWithFeatures(t, "0.15.0")
			runSyncAs(t, b, sessA, version)
			runSyncAs(t, b, sessB, version)
			if _, err := b.Claim(sessA); err != nil {
				t.Fatal(err)
			}
			other := park(t, jobs, "wr_stall_other", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"})
			request := tc.setup(t, b, jobs, cfg.EffectiveAdoptionRoot())
			entered, release := stallValidation(t, b)

			if msgs := syncWithin(t, b, sessA, request); firstOfType(msgs, tc.reply) != nil {
				t.Fatal("answered before the validation ended")
			}
			awaitValidation(t, entered)
			// Sent again before its answer: it starts nothing.
			if msgs := syncWithin(t, b, sessA, request); firstOfType(msgs, tc.reply) != nil {
				t.Fatal("a repeated request was answered before the validation ended")
			}
			seq := proveSessionServes(t, b, jobs, sessA, other)
			// Another browser takes over. The answer still belongs to the first.
			if _, err := b.Claim(sessB); err != nil {
				t.Fatal(err)
			}
			close(release)
			b.adoptionRuns.Wait()

			if msgs := syncWithin(t, b, sessB); firstOfType(msgs, tc.reply) != nil {
				t.Fatal("another session received the answer")
			}
			msgs := syncWithin(t, b, sessA)
			reply := firstOfType(msgs, tc.reply)
			if reply == nil || countType(msgs, tc.reply) != 1 {
				t.Fatalf("late answers = %v, want one %s", msgs, tc.reply)
			}
			if got := tc.outcome(reply.Payload); got != tc.want {
				t.Fatalf("answer = %q, want %q", got, tc.want)
			}
			if reply.Seq <= seq {
				t.Fatalf("late answer seq %d follows a frame already sent with seq %d", reply.Seq, seq)
			}
			if msgs := syncWithin(t, b, sessA); firstOfType(msgs, tc.reply) != nil {
				t.Fatal("the answer was sent twice")
			}
			if b.fileRequests != 0 || len(b.fileReplies) != 0 || len(b.fileSlots) != 0 {
				t.Fatalf("left over: %d requests, %d replies, %d slots", b.fileRequests, len(b.fileReplies), len(b.fileSlots))
			}
		})
	}
}

// A browser that leaves is owed nothing, but the file it handed over is kept;
// shutdown ends the check and still settles the job.
func TestStalledSupplySurvivesDisconnectAndEndsAtShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "goodbye", true: "shutdown"}[shutdown], func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			runSync(t, b, hello())
			id := settleUnavailable(t, jobs, "wr_departed_supply", handoffWork())
			pickedPDF(t, b, id, "supplied-01.pdf")
			entered, release := stallValidation(t, b)
			request := inFrame(t, protocol.MsgPdfSupplyRequest, "", protocol.PdfSupplyRequestPayload{RequestID: "departed-0001", JobID: id, Filename: "supplied-01.pdf"})
			syncWithin(t, b, testSessionID, request)
			awaitValidation(t, entered)
			if shutdown {
				b.CloseAcquisitionBackend()
				if got := jobState(t, jobs, id); got == job.StateValidating {
					t.Fatal("shutdown stranded the job in validating")
				}
				b.mu.Lock()
				frames, err := b.pdfSupply(t.Context(), testSessionID, &protocol.PdfSupplyRequestPayload{RequestID: "departed-0002", JobID: id, Filename: "supplied-01.pdf"})
				b.mu.Unlock()
				if err != nil || len(frames) != 1 {
					t.Fatalf("a request after shutdown got %d frames, %v; want a structured refusal", len(frames), err)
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
			if len(b.fileReplies) != 0 {
				t.Fatal("an answer was kept for a departed session")
			}
		})
	}
}

func TestFileRequestOverTheLimitIsRefusedAtOnce(t *testing.T) {
	b, _, _, _ := newBridge(t)
	runSync(t, b, hello())
	b.fileRequests = maxFileRequests
	msgs := syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgPdfGrabConfirmRequest, "", protocol.PdfGrabConfirmRequestPayload{
		RequestID: "over-0001", GrabID: "grab_0001", JobID: "job_0001",
	}))
	reply := firstOfType(msgs, protocol.MsgPdfGrabConfirmResponse)
	if reply == nil || reply.Payload.(*protocol.PdfGrabConfirmResponsePayload).Outcome != "unavailable" || len(b.fileReplies) != 0 {
		t.Fatalf("over the limit = %v", msgs)
	}
}

// The wire's limits count characters, so a legal ranking can still pass the
// frame cap, and several late answers together can pass the IPC result cap.
// Either one ends the browser session.
func TestLargeGrabRankingsFitTheTransport(t *testing.T) {
	b, _, _, _ := newBridge(t)
	runSync(t, b, hello())
	ranking := GrabSuggestResult{GrabID: "grab_0001", Outcome: "ok"}
	for i := range grabSuggestMaxLimit {
		row := GrabSuggestionRow{JobID: fmt.Sprintf("job_%04d", i), Title: strings.Repeat("\u6f22", 600), Verdict: "review", Reason: strings.Repeat("<", 600)}
		for range 20 {
			row.Evidence = append(row.Evidence, strings.Repeat("\u6f22", 400))
		}
		ranking.Suggestions = append(ranking.Suggestions, row)
	}
	const answers = 6
	for i := range answers {
		id := fmt.Sprintf("large-%04d", i)
		payload := b.grabSuggestPayload(id, ranking)
		if n := len(payload.Suggestions); n == 0 || n >= grabSuggestMaxLimit || !payload.Truncated || payload.Suggestions[0].JobID != "job_0000" {
			t.Fatalf("kept %d rows, truncated %v; want the best rows only", n, payload.Truncated)
		}
		b.fileReplies[testSessionID] = append(b.fileReplies[testSessionID], &fileReply{msgType: protocol.MsgPdfGrabSuggestResponse, requestID: id, payload: payload})
	}
	var got []string
	for poll := 0; len(got) < answers; poll++ {
		if poll > 2*answers {
			t.Fatalf("answers starved: %v", got)
		}
		var frames []json.RawMessage
		if poll == 0 { // rides with another solicited reply
			frames = append(frames, inFrame(t, protocol.MsgWatchListRequest, "", protocol.WatchListRequestPayload{RequestID: "beside-0001"}))
		}
		out, err := b.Sync(t.Context(), testSessionID, false, frames)
		if err != nil {
			t.Fatal(err)
		}
		size := 0
		for _, raw := range out {
			size += len(raw)
			msg, err := protocol.DecodeBrowserMessage(raw)
			if err != nil {
				t.Fatal(err)
			}
			if p, ok := msg.Payload.(*protocol.PdfGrabSuggestResponsePayload); ok {
				got = append(got, p.RequestID)
			}
		}
		if size > protocol.MaxBrowserMessageBytes {
			t.Fatalf("poll %d carried %d bytes of answers", poll, size)
		}
	}
	if !slices.IsSorted(got) || len(got) != answers {
		t.Fatalf("answers = %v, want each once and in order", got)
	}
}

func TestStalledSupplementsKeepTheirOrderAndFinalCount(t *testing.T) {
	b, jobs, cfg := supplementBridge(t)
	id := park(t, jobs, "wr_stall_supplement", handoffWork())
	other := park(t, jobs, "wr_stall_supplement_other", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"})
	syncSupplementPeer(t, b)
	deliverMain(t, b, cfg, id)
	askSupplements(t, b, id, 3)
	for _, name := range []string{"one.pdf", "two.pdf"} {
		landBrowserSupplement(t, cfg, id, name, pdfBody(name))
	}
	entered, release := stallValidation(t, b)
	syncWithin(t, b, testSessionID, savedSupplement(t, id, "one.pdf", false))
	awaitValidation(t, entered)
	failed := inFrame(t, protocol.MsgSupplementComplete, id, map[string]any{"status": "failed", "final": false})
	syncWithin(t, b, testSessionID, savedSupplement(t, id, "one.pdf", false), failed, savedSupplement(t, id, "two.pdf", true), savedSupplement(t, id, "late.pdf", false))
	proveSessionServes(t, b, jobs, testSessionID, other)
	if outcomes, settled := supplementEvents(t, b, id); len(outcomes) != 0 || settled != nil {
		t.Fatalf("recorded during the stall: %v %v", outcomes, settled)
	}
	// The grant lapses while its files wait. They were reported in time.
	b.mu.Lock()
	b.now = func() time.Time { return time.Now().Add(supplementGrantWindow + time.Minute) }
	b.mu.Unlock()
	if err := b.SweepTerminalAdoptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(release)
	b.adoptionRuns.Wait()
	outcomes, settled := supplementEvents(t, b, id)
	if !slices.Equal(outcomes, []string{"filed", "download_failed", "filed"}) || settled["filed"] != float64(2) || settled["not_filed"] != float64(1) {
		t.Fatalf("outcomes = %v settled = %v", outcomes, settled)
	}
	if len(b.supplementRuns) != 0 || b.supplementLandingHeld(t.Context(), id) {
		t.Fatal("a settled capture still holds the landing directory")
	}
}

func armedNativeImport(t *testing.T) (b *Bridge, jobs *job.Store, id, landing string, request protocol.NativeDownloadImportRequestV1Payload) {
	t.Helper()
	b, jobs, id, source, p := nativeAttempt(t)
	arm := nativeArm(t, b, id, p)
	if arm.Outcome != "armed" {
		t.Fatal(arm)
	}
	body := adoptionProbePDF(handoffWork().DOI)
	path := filepath.Join(source, "stalled.pdf")
	writeAdoptionProbeFile(t, path, body)
	return b, jobs, id, filepath.Join(source, "papio"), nativeObservation(p, arm, path, len(body))
}

// blockPublish holds the filesystem step until release is closed, or, when
// interruptible, until its context ends.
func blockPublish(t *testing.T, b *Bridge, interruptible bool) (entered chan string, release chan struct{}) {
	t.Helper()
	b.adoptionGrace = 0
	budget, publish := nativeIOBudget, publishNativeFile
	t.Cleanup(func() { nativeIOBudget, publishNativeFile = budget, publish })
	t.Cleanup(b.CloseAcquisitionBackend)
	nativeIOBudget = time.Minute
	entered, release = make(chan string, 1), make(chan struct{})
	publishNativeFile = func(r *nativeDownloadRoot, ctx context.Context, jobID, filename string, f nativeStagedFile) error {
		entered <- filename
		var ended <-chan struct{}
		if interruptible {
			ended = ctx.Done()
		}
		select {
		case <-release:
			return publish(r, ctx, jobID, filename, f)
		case <-ended:
			return ctx.Err()
		}
	}
	return entered, release
}

func TestStalledNativeImportAnswersLater(t *testing.T) {
	for _, step := range []string{"publish", "validation"} {
		t.Run(step, func(t *testing.T) {
			b, jobs, id, _, request := armedNativeImport(t)
			other := park(t, jobs, "wr_native_other", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"})
			var entered chan string
			var release chan struct{}
			if step == "publish" {
				entered, release = blockPublish(t, b, false)
			} else {
				entered, release = stallValidation(t, b)
			}
			frame := inFrame(t, protocol.MsgNativeDownloadImportRequestV1, id, request)
			results := func(msgs []*protocol.BrowserMessage) (out []string) {
				for _, msg := range msgs {
					if p, ok := msg.Payload.(*protocol.NativeDownloadImportResultV1Payload); ok && msg.JobID == id {
						out = append(out, p.RequestID+" "+p.Outcome+" "+p.Reason)
					}
				}
				return out
			}
			if got := results(syncWithin(t, b, testSessionID, frame)); len(got) != 0 {
				t.Fatalf("answered before the %s ended: %v", step, got)
			}
			awaitValidation(t, entered)
			if got := results(syncWithin(t, b, testSessionID, frame)); len(got) != 0 {
				t.Fatalf("the repeated frame was answered early: %v", got)
			}
			again := request
			again.RequestID = "native-import-2"
			if got := results(syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgNativeDownloadImportRequestV1, id, again))); !slices.Equal(got, []string{"native-import-2 deferred source_busy"}) {
				t.Fatalf("second import of a busy reservation = %v", got)
			}
			// A cancel now would make the browser drop the download.
			b.mu.Lock()
			b.materializationTracked[id] = true
			b.mu.Unlock()
			if msgs := syncWithin(t, b, testSessionID); firstOfType(msgs, protocol.MsgCancel) != nil {
				t.Fatal("the browser was told to drop a download that is being imported")
			}
			proveSessionServes(t, b, jobs, testSessionID, other)

			close(release)
			b.adoptionRuns.Wait()
			msgs := syncWithin(t, b, testSessionID)
			if got := results(msgs); !slices.Equal(got, []string{"native-import-1 ready "}) {
				t.Fatalf("late result = %v", got)
			}
			if cancel := slices.IndexFunc(msgs, func(m *protocol.BrowserMessage) bool { return m.Type == protocol.MsgCancel && m.JobID == id }); cancel >= 0 &&
				cancel < slices.IndexFunc(msgs, func(m *protocol.BrowserMessage) bool { return m.Type == protocol.MsgNativeDownloadImportResultV1 }) {
				t.Fatal("the cancel overtook the result")
			}
			if got := jobState(t, jobs, id); got != job.StateReady {
				t.Fatalf("state = %s, want ready", got)
			}
			if n := nativeEventCount(t, jobs, id, "browser.native_download_admitted"); n != 1 {
				t.Fatalf("admissions = %d, want 1", n)
			}
		})
	}
}

// Bytes admitted for one attempt never settle the attempt that replaced it.
func TestRetryDuringNativePublishWithdrawsTheFile(t *testing.T) {
	b, jobs, id, landing, request := armedNativeImport(t)
	entered, release := blockPublish(t, b, false)
	syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgNativeDownloadImportRequestV1, id, request))
	var filename string
	select {
	case filename = <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the import never reached its publish")
	}
	if err := jobs.RecordEvent(t.Context(), id, "job.retry_requested", nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	b.adoptionRuns.Wait()
	reply := firstOfType(syncWithin(t, b, testSessionID), protocol.MsgNativeDownloadImportResultV1)
	if reply == nil || reply.Payload.(*protocol.NativeDownloadImportResultV1Payload).Outcome != "stale" {
		t.Fatalf("result after a retry = %+v, want stale", reply)
	}
	if got := jobState(t, jobs, id); got != job.StateAwaitingHuman {
		t.Fatalf("state = %s; the old attempt's file settled the new one", got)
	}
	if _, err := os.Stat(filepath.Join(landing, id, filename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the withdrawn file remains: %v", err)
	}
}

// Shutdown after the admission leaves the staging, the only copy that the next
// daemon may publish.
func TestShutdownDuringNativePublishKeepsTheAdmittedStage(t *testing.T) {
	b, jobs, id, landing, request := armedNativeImport(t)
	entered, _ := blockPublish(t, b, true)
	syncWithin(t, b, testSessionID, inFrame(t, protocol.MsgNativeDownloadImportRequestV1, id, request))
	awaitValidation(t, entered)
	b.CloseAcquisitionBackend()
	select { // the worker frees the gate after it has handed back the staging
	case b.nativeGate() <- struct{}{}:
		<-b.nativeGate()
	case <-time.After(20 * time.Second):
		t.Fatal("the publish worker never finished")
	}
	stage := nativeStagePrefix + request.ReservationID + nativeStageSuffix
	if _, err := os.Stat(filepath.Join(landing, stage)); err != nil {
		t.Fatalf("the admitted staging was lost at shutdown: %v", err)
	}
	if got := jobState(t, jobs, id); got != job.StateAwaitingHuman {
		t.Fatalf("state = %s, want awaiting_human", got)
	}
}

// The same holds for staging that a failed publish had already handed back.
func TestShutdownAfterFailedNativePublishKeepsTheAdmittedStage(t *testing.T) {
	b, _, id, landing, request := armedNativeImport(t)
	publish := publishNativeFile
	t.Cleanup(func() { publishNativeFile = publish })
	publishNativeFile = func(*nativeDownloadRoot, context.Context, string, string, nativeStagedFile) error {
		return errors.New("publish failed")
	}
	if got := nativeImport(t, b, id, request); got.Outcome != "deferred" {
		t.Fatalf("result = %+v, want deferred", got)
	}
	b.mu.Lock()
	root := b.nativeDownloads[id].staged.root
	b.mu.Unlock()
	if root == nil {
		t.Fatal("the failed publish did not hand back its staging")
	}
	b.CloseAcquisitionBackend()
	deadline := time.Now().Add(20 * time.Second)
	for { // retirement releases the handles on its own goroutine
		if _, err := root.landing.Stat("."); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shutdown kept the staging's handles open")
		}
		time.Sleep(time.Millisecond)
	}
	stage := nativeStagePrefix + request.ReservationID + nativeStageSuffix
	if _, err := os.Stat(filepath.Join(landing, stage)); err != nil {
		t.Fatalf("the admitted staging was lost at shutdown: %v", err)
	}
}

// Imports of two papers overlap now, and a lost gate would cost one its file.
func TestQueuedNativeIOWaitsForAnotherImportsStep(t *testing.T) {
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	run := func(context.Context) (int, error) { return 8, nil }
	if _, err := queuedNativeIO(t.Context(), gate, time.Millisecond, time.Second, run, func(int) {}); !errors.Is(err, errNativeIOBusy) {
		t.Fatalf("a hung step = %v, want busy", err)
	}
	done := make(chan error, 1)
	go func() {
		got, err := queuedNativeIO(t.Context(), gate, time.Minute, time.Minute, run, func(int) {})
		if got != 8 {
			err = errors.Join(err, fmt.Errorf("value %d", got))
		}
		done <- err
	}()
	<-gate
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the freed gate was not taken")
	}
}
