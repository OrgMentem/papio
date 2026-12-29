// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

// queueWork submits one synthetic work in class and returns its job.
func queueWork(t *testing.T, js *Store, name string, class QueueClass) string {
	t.Helper()
	result, err := js.CreateRequestForWork(context.Background(), "wr_"+name, work.Work{DOI: "10.1000/" + name}, "", "",
		Policy{AccessMode: "conservative", DesiredVersion: "any"}, nil, Attribution{QueueClass: class}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Existing {
		t.Fatalf("submission %s joined job %s; want a new job", name, result.JobID)
	}
	return result.JobID
}

// claimAndPark claims the next job and takes it off the queue.
func claimAndPark(t *testing.T, js *Store) *Row {
	t.Helper()
	ctx := context.Background()
	row, err := js.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("ClaimNext = %#v, %v; want a job", row, err)
	}
	if err := js.Cancel(ctx, row.ID, TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}
	return row
}

func queueExec(t *testing.T, js *Store, query string, args ...any) {
	t.Helper()
	if _, err := js.S.DB().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func classOf(t *testing.T, js *Store, id string) QueueClass {
	t.Helper()
	var class QueueClass
	if err := js.S.DB().QueryRow(`SELECT queue_class FROM jobs WHERE id = ?`, id).Scan(&class); err != nil {
		t.Fatal(err)
	}
	return class
}

func TestHundredPaperQueuePastLiveOwnersAndRestart(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	var held []string
	for i := range 40 {
		id := queueWork(t, js, fmt.Sprintf("live-%d", i), QueueNormal)
		row, err := js.Claim(ctx, id, fmt.Sprintf("owner-%d", i), time.Hour)
		if err != nil || row == nil {
			t.Fatalf("claim %d: %v, %v", i, row, err)
		}
		held = append(held, id)
	}
	queueExec(t, js, `UPDATE jobs SET lease_expires_at = ?`, store.FormatTime(time.Unix(1, 0)))
	ready := map[string]QueueClass{}
	for i := range 60 {
		class := queueClasses[i%len(queueClasses)]
		id := queueWork(t, js, fmt.Sprintf("mixed-%d", i), class)
		ready[id] = class
	}
	cancelled := held[0]
	if err := js.Cancel(ctx, cancelled, TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}
	first := map[QueueClass]int{}
	for turn := 1; len(ready) > 0; turn++ {
		if turn == 12 {
			ready[queueWork(t, js, "late", QueueInteractive)] = QueueInteractive
		}
		row := claimAndPark(t, js)
		class, ok := ready[row.ID]
		if !ok {
			t.Fatalf("turn %d stole or repeated %s", turn, row.ID)
		}
		if first[class] == 0 {
			first[class] = turn
		}
		delete(ready, row.ID)
	}
	if first[QueueNormal] > maxInteractiveStreak+1 || first[QueueBackground] > (maxInteractiveStreak+1)*(maxNormalStreak+1) {
		t.Fatalf("first turns: %v", first)
	}
	if row, err := js.ClaimNext(ctx, "idle", time.Minute); err != nil || row != nil {
		t.Fatalf("live owners lost work: %v, %v", row, err)
	}
	restarted := &Store{S: js.S}
	for _, want := range held[1:] {
		if got := claimAndPark(t, restarted).ID; got != want {
			t.Fatalf("restart claimed %s, want %s", got, want)
		}
	}
}

func TestInteractiveJobPassesAnOlderBacklog(t *testing.T) {
	js := testStore(t)
	for i := range 50 {
		queueWork(t, js, fmt.Sprintf("campaign-%d", i), QueueBackground)
	}
	due := store.FormatTime(time.Now().Add(-time.Hour))
	for i := range 5 {
		id := queueWork(t, js, fmt.Sprintf("retry-%d", i), QueueNormal)
		queueExec(t, js, `UPDATE jobs SET state = 'retry_wait', retry_at = ? WHERE id = ?`, due, id)
	}
	// The backlog has been served for a while, so its own turns are owed.
	for range 7 {
		claimAndPark(t, js)
	}
	want := queueWork(t, js, "asked-now", QueueInteractive)
	if row := claimAndPark(t, js); row.ID != want {
		t.Fatalf("claimed %s (%s), want the interactive job %s in the next worker turn", row.ID, row.Work.DOI, want)
	}
}

func TestLowerClassesAreServedUnderASustainedInteractiveStream(t *testing.T) {
	js := testStore(t)
	for i := range 20 {
		queueWork(t, js, fmt.Sprintf("batch-%d", i), QueueNormal)
		queueWork(t, js, fmt.Sprintf("watch-%d", i), QueueBackground)
	}

	var order []QueueClass
	sinceNormal, sinceBackground := 0, 0
	const bound = (maxInteractiveStreak + 1) * (maxNormalStreak + 1)
	for i := range 2 * bound {
		queueWork(t, js, fmt.Sprintf("ask-%d", i), QueueInteractive)
		queueWork(t, js, fmt.Sprintf("ask-more-%d", i), QueueInteractive)
		row, err := js.ClaimNext(context.Background(), "worker", time.Minute)
		if err != nil || row == nil {
			t.Fatalf("ClaimNext = %#v, %v", row, err)
		}
		class := classOf(t, js, row.ID)
		order = append(order, class)
		sinceNormal, sinceBackground = sinceNormal+1, sinceBackground+1
		switch class {
		case QueueNormal:
			sinceNormal = 0
		case QueueBackground:
			sinceBackground = 0
		}
		if sinceNormal > 2*(maxInteractiveStreak+1) || sinceBackground >= bound {
			t.Fatalf("a waiting class was starved; claims so far: %v", order)
		}
	}
	if order[0] != QueueInteractive || order[maxInteractiveStreak] != QueueNormal {
		t.Fatalf("claims = %v, want %d interactive then one lower", order, maxInteractiveStreak)
	}
}

func TestQueueOrderWithinAClass(t *testing.T) {
	js := testStore(t)
	retry := queueWork(t, js, "old-retry", QueueNormal)
	first := queueWork(t, js, "first", QueueNormal)
	second := queueWork(t, js, "second", QueueNormal)
	interrupted := queueWork(t, js, "interrupted", QueueNormal)
	queueExec(t, js, `UPDATE jobs SET state = 'resolving' WHERE id = ?`, interrupted)
	queueExec(t, js, `UPDATE jobs SET state = 'retry_wait', retry_at = ? WHERE id = ?`, store.Now(), retry)
	notDue := queueWork(t, js, "not-due", QueueNormal)
	queueExec(t, js, `UPDATE jobs SET state = 'retry_wait', retry_at = ? WHERE id = ?`,
		store.FormatTime(time.Now().Add(time.Hour)), notDue)

	// A retry waits from the moment it fell due, not from its creation. Work
	// that is mid-flight takes its turn by age.
	for _, want := range []string{first, second, interrupted, retry} {
		if row := claimAndPark(t, js); row.ID != want {
			t.Fatalf("claimed %s, want %s (%s)", row.Work.DOI, want, "first, second, interrupted, then the retry")
		}
	}
	if row, err := js.ClaimNext(context.Background(), "worker", time.Minute); err != nil || row != nil {
		t.Fatalf("ClaimNext = %#v, %v; want nothing before the retry is due", row, err)
	}
}

func TestPreMigrationJobsQueueByCreation(t *testing.T) {
	js := testStore(t)
	newer := queueWork(t, js, "newer", QueueNormal)
	legacy := queueWork(t, js, "legacy", QueueNormal)
	queueExec(t, js, `UPDATE jobs SET enqueued_at = NULL, created_at = ? WHERE id = ?`,
		store.FormatTime(time.Now().Add(-time.Hour)), legacy)
	if row := claimAndPark(t, js); row.ID != legacy {
		t.Fatalf("claimed %s, want the older legacy job before %s", row.ID, newer)
	}
}

func TestQueueClassSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	s, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	queueWork(t, &Store{S: s}, "bulk", QueueBackground)
	want := queueWork(t, &Store{S: s}, "asked", QueueInteractive)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = store.Open(ctx, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if row := claimAndPark(t, &Store{S: s}); row.ID != want {
		t.Fatalf("claimed %s after restart, want the interactive job %s", row.ID, want)
	}
}

func TestResubmissionRaisesButNeverLowersTheQueueClass(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	submit := func(requestID string, class QueueClass) CreateResult {
		t.Helper()
		result, err := js.CreateRequestForWork(ctx, requestID, work.Work{DOI: "10.1000/shared"}, "", "",
			Policy{AccessMode: "conservative", DesiredVersion: "any"}, nil, Attribution{Consumer: requestID, QueueClass: class}, false)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := submit("campaign", QueueBackground)
	for _, step := range []struct {
		request     string
		class, want QueueClass
	}{
		{"batch", QueueNormal, QueueNormal},
		{"person", QueueInteractive, QueueInteractive},
		{"campaign", QueueBackground, QueueInteractive},
	} {
		if got := submit(step.request, step.class); !got.Existing || got.JobID != first.JobID {
			t.Fatalf("%s submission = %+v, want the live job %s", step.request, got, first.JobID)
		}
		if got := classOf(t, js, first.JobID); got != step.want {
			t.Fatalf("class after the %s submission = %q, want %q", step.request, got, step.want)
		}
	}
	if err := js.Cancel(ctx, first.JobID, TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}
	queueExec(t, js, `UPDATE jobs SET queue_class = 'background' WHERE id = ?`, first.JobID)
	if err := js.RaiseQueueClass(ctx, first.JobID, QueueInteractive); err != nil {
		t.Fatal(err)
	}
	if got := classOf(t, js, first.JobID); got != QueueBackground {
		t.Fatalf("a finished job was raised to %q", got)
	}
}

func TestQueueClassIsAClosedVocabulary(t *testing.T) {
	js := testStore(t)
	if _, err := js.CreateRequestForWork(context.Background(), "wr_bad", work.Work{DOI: "10.1000/bad"}, "", "",
		Policy{}, nil, Attribution{QueueClass: "urgent"}, false); err == nil {
		t.Fatal("an unknown queue class was accepted")
	}
	id := queueWork(t, js, "unstated", "")
	if got := classOf(t, js, id); got != QueueNormal {
		t.Fatalf("unstated class = %q, want %q", got, QueueNormal)
	}
	if _, err := js.S.DB().Exec(`UPDATE jobs SET queue_class = 'urgent' WHERE id = ?`, id); err == nil {
		t.Fatal("the schema stored an unknown queue class")
	}
}

// `papio mcp` writes the database beside the daemon. A promotion that read
// first and upgraded later failed at once with SQLITE_BUSY.
func TestPromotionWaitsForAnotherProcess(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	open := func() *Store {
		s, err := store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return &Store{S: s}
	}
	daemon, mcp := open(), open()
	id := queueWork(t, daemon, "bulk", QueueBackground)
	for name, promote := range map[string]func() error{
		"resubmission": func() error {
			_, err := mcp.CreateRequestForWork(ctx, "wr_bulk", work.Work{DOI: "10.1000/bulk"}, "", "",
				Policy{AccessMode: "conservative", DesiredVersion: "any"}, nil, Attribution{QueueClass: QueueInteractive}, false)
			return err
		},
		"page request": func() error { return mcp.RaiseQueueClass(ctx, id, QueueInteractive) },
	} {
		t.Run(name, func(t *testing.T) {
			queueExec(t, daemon, `UPDATE jobs SET queue_class = 'background' WHERE id = ?`, id)
			tx, err := daemon.S.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.Exec(`UPDATE jobs SET updated_at = updated_at`); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- promote() }()
			time.Sleep(200 * time.Millisecond)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := classOf(t, daemon, id); got != QueueInteractive {
				t.Fatalf("class = %s, want %s", got, QueueInteractive)
			}
		})
	}
}

func TestClaimRecordsTheSelection(t *testing.T) {
	js := testStore(t)
	queueWork(t, js, "alone", QueueNormal)
	claimAndPark(t, js)
	var uncontested int
	if err := js.S.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ?`, EventSchedulerSelected).Scan(&uncontested); err != nil || uncontested != 0 {
		t.Fatalf("selection events for an uncontested claim = %d, %v; want none", uncontested, err)
	}
	queueWork(t, js, "bulk", QueueBackground)
	id := queueWork(t, js, "asked", QueueInteractive)
	claimAndPark(t, js)
	var raw string
	if err := js.S.DB().QueryRow(`SELECT detail_json FROM events WHERE job_id = ? AND kind = ?`, id, EventSchedulerSelected).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var detail struct {
		QueueClass  QueueClass         `json:"queue_class"`
		Reason      string             `json:"reason"`
		WaitSeconds *int64             `json:"wait_seconds"`
		Waiting     map[QueueClass]int `json:"waiting"`
	}
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.QueueClass != QueueInteractive || detail.Reason != "class_order" || detail.WaitSeconds == nil ||
		detail.Waiting[QueueInteractive] != 1 || detail.Waiting[QueueBackground] != 1 {
		t.Fatalf("selection event = %s", raw)
	}
	feed, _, err := js.S.RecentEventsPage(50, 0, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range feed {
		if entry.Kind == EventSchedulerSelected {
			t.Fatal("the activity feed shows a scheduler selection")
		}
	}
}

func TestQueueStatusAndSummary(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	waiting := queueWork(t, js, "waiting", QueueBackground)
	queueExec(t, js, `UPDATE jobs SET enqueued_at = ? WHERE id = ?`, store.FormatTime(time.Now().Add(-90*time.Second)), waiting)
	later := store.FormatTime(time.Now().Add(time.Hour))
	scheduled := queueWork(t, js, "scheduled", QueueNormal)
	queueExec(t, js, `UPDATE jobs SET state = 'retry_wait', retry_at = ? WHERE id = ?`, later, scheduled)
	running := queueWork(t, js, "running", QueueInteractive)
	if row, err := js.ClaimNext(ctx, "worker", time.Minute); err != nil || row == nil || row.ID != running {
		t.Fatalf("ClaimNext = %#v, %v", row, err)
	}
	parked := queueWork(t, js, "parked", QueueInteractive)
	queueExec(t, js, `UPDATE jobs SET state = 'awaiting_human' WHERE id = ?`, parked)

	for id, want := range map[string]QueueStatus{
		waiting:   {Class: QueueBackground, Phase: QueuePhaseWaiting},
		scheduled: {Class: QueueNormal, Phase: QueuePhaseScheduled, EnqueuedAt: later},
		running:   {Class: QueueInteractive, Phase: QueuePhaseRunning},
	} {
		got, err := js.QueueStatus(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("QueueStatus(%s) = %v, %v", id, got, err)
		}
		if got.Class != want.Class || got.Phase != want.Phase || (want.EnqueuedAt != "" && got.EnqueuedAt != want.EnqueuedAt) {
			t.Errorf("QueueStatus = %+v, want %+v", *got, want)
		}
		if waits := got.AgeSeconds >= 90; waits != (id == waiting) {
			t.Errorf("age of the %s job = %ds", got.Phase, got.AgeSeconds)
		}
	}
	if got, err := js.QueueStatus(ctx, parked); err != nil || got != nil {
		t.Errorf("QueueStatus of a parked job = %+v, %v; want none", got, err)
	}
	summary, err := js.QueueSummary(ctx)
	if err != nil || len(summary) != 3 {
		t.Fatalf("QueueSummary = %+v, %v", summary, err)
	}
	if summary[0] != (QueueClassSummary{Class: QueueInteractive, Running: 1}) ||
		summary[1] != (QueueClassSummary{Class: QueueNormal, Scheduled: 1}) ||
		summary[2].Waiting != 1 || summary[2].OldestWaitSeconds < 90 {
		t.Errorf("QueueSummary = %+v", summary)
	}
}

// A job a person hands back joins the queue then; the months it was parked are
// not queue age.
func TestJobReturnedByAPersonRejoinsTheQueue(t *testing.T) {
	ctx := context.Background()
	old := store.FormatTime(time.Now().Add(-30 * 24 * time.Hour))
	for name, resume := range map[string]func(*Store, string) error{
		"transition": func(js *Store, id string) error {
			return js.Transition(ctx, id, StateAwaitingHuman, StateResolving, nil)
		},
		"retry": func(js *Store, id string) error {
			queueExec(t, js, `UPDATE jobs SET state = 'unavailable' WHERE id = ?`, id)
			return js.Retry(ctx, id)
		},
		"maintenance repair": func(js *Store, id string) error {
			return js.RepairAwaitingHuman(ctx, id, nil, nil)
		},
		"adopted file": func(js *Store, id string) error {
			if _, err := js.OpenHumanAction(ctx, id, "manual_download", "supply the file", AccessClassification{}); err != nil {
				return err
			}
			return js.TransitionAwaitingToValidatingIfAdoptEligible(ctx, id, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			js := testStore(t)
			id := queueWork(t, js, "parked", QueueNormal)
			queueExec(t, js, `UPDATE jobs SET state = 'awaiting_human', enqueued_at = ?, created_at = ? WHERE id = ?`, old, old, id)
			waiting := queueWork(t, js, "waiting", QueueNormal)
			if err := resume(js, id); err != nil {
				t.Fatal(err)
			}
			status, err := js.QueueStatus(ctx, id)
			if err != nil || status == nil || status.AgeSeconds > 60 {
				t.Fatalf("QueueStatus = %+v, %v; want a wait that began now", status, err)
			}
			if row := claimAndPark(t, js); row.ID != waiting {
				t.Fatalf("claimed %s, want the job that was already queued", row.Work.DOI)
			}
		})
	}
}
