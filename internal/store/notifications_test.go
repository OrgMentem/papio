// Copyright 2026 OrgMentem. Licensed under MIT.

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestNotificationLedgerUpsertCoalescesAndReservesOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.Upsert(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "batch-1", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`})
	if err != nil {
		t.Fatal(err)
	}
	second, err := ledger.Upsert(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "batch-1", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now.Add(time.Minute), AvailableAt: now.Add(time.Minute), Count: 1, PayloadJSON: `{"count":2}`})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.Count != 2 || second.PayloadJSON != `{"count":2}` {
		t.Fatalf("coalesced = %+v then %+v", first, second)
	}
	rows, err := ledger.DueDesktop(ctx, now.Add(2*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("due rows = %d, want 1", len(rows))
	}
	reserved, err := ledger.ReserveDesktop(ctx, first.ID, now.Add(2*time.Minute), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reserved {
		t.Fatal("first reservation rejected")
	}
	again, err := ledger.ReserveDesktop(ctx, first.ID, now.Add(2*time.Minute), 1)
	if err != nil {
		t.Fatal(err)
	}
	if again {
		t.Fatal("reserved row replayed")
	}
}

func TestNotificationLedgerConcurrentUpserts(t *testing.T) {
	t.Parallel()
	const writers = 8
	for _, mode := range []string{"webhook", "desktop"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, err := Open(ctx, seededDataDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ledger := db.Notifications()
			now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
			rec := NotificationRecord{
				Category: "decision_opened", EventKind: "action.opened", AggregateKey: "batch:concurrent",
				Phase: "opened", WindowStart: now, LastAt: now, PayloadJSON: `{"count":1}`,
			}
			upsert := ledger.Upsert
			wantCount := writers
			var winner NotificationRecord
			var changesBefore int
			if mode == "webhook" {
				upsert = ledger.UpsertWebhookGeneration
				wantCount = 1
				initial, err := upsert(ctx, rec)
				if err != nil {
					t.Fatal(err)
				}
				if claimed, err := ledger.ClaimWebhook(ctx, initial.ID, now); err != nil || !claimed {
					t.Fatalf("claim winner = %v, %v, want true", claimed, err)
				}
				winner, err = upsert(ctx, rec)
				if err != nil {
					t.Fatalf("read claimed winner: %v", err)
				}
				changesBefore = hideNotificationUntilConflictingInsert(t, db)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			var results [writers]struct {
				row NotificationRecord
				err error
			}
			for i := range results {
				wg.Go(func() {
					<-start
					results[i].row, results[i].err = upsert(ctx, rec)
				})
			}
			close(start)
			wg.Wait()
			for i, result := range results {
				if result.err != nil {
					t.Fatalf("upsert %d: %v", i, result.err)
				}
			}

			if mode == "webhook" {
				var changes, markers int
				if err := db.db.QueryRowContext(ctx, `SELECT total_changes(), COUNT(*) FROM notification_insert_attempt`).Scan(&changes, &markers); err != nil {
					t.Fatal(err)
				}
				if changes != changesBefore+1 || markers != 0 {
					t.Fatalf("conflict fixture recorded %d attempts with %d committed, want one rolled-back attempt", changes-changesBefore, markers)
				}
			}
			if n := notificationPhaseCount(t, db, rec.AggregateKey, rec.Phase); n != 1 {
				t.Fatalf("persisted %d rows for the notification identity, want one", n)
			}
			stored, err := ledger.getByIdentity(ctx, rec.Category, rec.EventKind, rec.AggregateKey, rec.Phase, rec.WindowStart)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Count != wantCount {
				t.Fatalf("persisted count = %d, want %d", stored.Count, wantCount)
			}
			if mode == "webhook" && stored != winner {
				t.Fatalf("persisted row changed: got %+v, want %+v", stored, winner)
			}
			for i, result := range results {
				if result.row.ID != stored.ID || mode == "webhook" && result.row != winner {
					t.Fatalf("upsert %d returned %+v, want winning row %d", i, result.row, stored.ID)
				}
			}
		})
	}
}

func hideNotificationUntilConflictingInsert(t *testing.T, db *Store) int {
	t.Helper()
	ctx := t.Context()
	// Store serializes transactions. Give the first contender a stale read via
	// a temporary view, but send its insert to the real identity index.
	var before int
	if err := db.db.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	// The marker rolls back with the failed insert, but total_changes() still
	// counts it. The next transaction can then see the committed winner.
	if _, err := db.db.ExecContext(ctx, fmt.Sprintf(`
		ALTER TABLE notification_intents RENAME TO persisted_notification_intents;
		CREATE TEMP TABLE notification_insert_attempt (marker INTEGER);
		CREATE TEMP VIEW notification_intents AS
			SELECT * FROM persisted_notification_intents WHERE total_changes() > %d;
		CREATE TEMP TRIGGER insert_notification_contender
		INSTEAD OF INSERT ON notification_intents
		BEGIN
			INSERT INTO notification_insert_attempt VALUES (1);
			INSERT INTO persisted_notification_intents
				(category,event_kind,aggregate_key,phase,window_start,job_id,batch_id,scan_id,
				 payload_json,first_at,last_at,count,available_at,desktop_state,webhook_state)
			VALUES (NEW.category,NEW.event_kind,NEW.aggregate_key,NEW.phase,NEW.window_start,
				NEW.job_id,NEW.batch_id,NEW.scan_id,NEW.payload_json,NEW.first_at,NEW.last_at,
				NEW.count,NEW.available_at,NEW.desktop_state,NEW.webhook_state);
		END`, before)); err != nil {
		t.Fatalf("install notification conflict fixture: %v", err)
	}
	return before
}

func TestNotificationLedgerTerminalReplayIsImmutable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:1",
		Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now,
		AvailableAt: now, Count: 1, PayloadJSON: `{"count":1,"message":"first"}`,
		WebhookState: "skipped",
	})
	if err != nil {
		t.Fatal(err)
	}
	if reserved, err := ledger.ReserveDesktop(ctx, first.ID, now, 0); err != nil || !reserved {
		t.Fatalf("reserve = %v, %v", reserved, err)
	}
	if applied, err := ledger.SetDesktopState(ctx, first.ID, "attempted", now.Add(time.Minute)); err != nil || !applied {
		t.Fatalf("attempted transition = %v, %v", applied, err)
	}
	replayed, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:1",
		Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now.Add(2 * time.Hour),
		AvailableAt: now.Add(2 * time.Hour), Count: 1, PayloadJSON: `{"count":1,"message":"replay"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Count != 1 || !replayed.LastAt.Equal(now) || replayed.PayloadJSON != `{"count":1,"message":"first"}` {
		t.Fatalf("terminal replay mutated audit row: %+v", replayed)
	}
	if replayed.DesktopSentCount != 1 || replayed.DesktopSentPayloadJSON != `{"count":1,"message":"first"}` {
		t.Fatalf("desktop snapshot = %d/%q, want the delivered count and payload", replayed.DesktopSentCount, replayed.DesktopSentPayloadJSON)
	}
}

// A finished desktop leg must not freeze a webhook digest that has not been
// sent: the shared row keeps coalescing for the pending webhook leg, while the
// desktop snapshot preserves exactly what the desktop already delivered.
func TestNotificationLedgerCoalescesForPendingWebhookAfterDesktopDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "discovery_new", EventKind: "watch.alert", AggregateKey: "watch:1",
		Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now,
		Count: 1, PayloadJSON: `{"count":1,"message":"first"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if reserved, err := ledger.ReserveDesktop(ctx, first.ID, now, 0); err != nil || !reserved {
		t.Fatalf("reserve = %v, %v", reserved, err)
	}
	if applied, err := ledger.SetDesktopState(ctx, first.ID, "attempted", now.Add(time.Minute)); err != nil || !applied {
		t.Fatalf("attempted transition = %v, %v", applied, err)
	}
	merged, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "discovery_new", EventKind: "watch.alert", AggregateKey: "watch:1",
		Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now.Add(2 * time.Minute),
		AvailableAt: now.Add(2 * time.Minute), Count: 1, PayloadJSON: `{"count":1,"message":"second"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if merged.Count != 2 {
		t.Fatalf("count after a second event = %d, want 2: the webhook digest lost an event", merged.Count)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(merged.PayloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["message"] != "second" || payload["count"] != float64(2) {
		t.Fatalf("merged payload = %v, want the second message and count 2", payload)
	}
	if merged.DesktopSentCount != 1 || merged.DesktopSentPayloadJSON != `{"count":1,"message":"first"}` {
		t.Fatalf("coalescing rewrote the desktop audit: snapshot = %d/%q", merged.DesktopSentCount, merged.DesktopSentPayloadJSON)
	}
	// Once the webhook leg is sent too, neither leg can still deliver and the
	// row becomes an immutable audit record.
	if err := ledger.SetWebhookState(ctx, first.ID, "attempted", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	frozen, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "discovery_new", EventKind: "watch.alert", AggregateKey: "watch:1",
		Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now.Add(4 * time.Minute),
		AvailableAt: now.Add(4 * time.Minute), Count: 1, PayloadJSON: `{"count":1,"message":"third"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Count != 2 || frozen.PayloadJSON != merged.PayloadJSON {
		t.Fatalf("both legs terminal but the row still mutated: %+v", frozen)
	}
}

// A desktop leg that never delivered leaves the snapshot empty, so audit reads
// fall back to the live count and payload.
func TestNotificationLedgerUndeliveredDesktopLegKeepsNoSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	off, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "discovery_new", EventKind: "watch.alert", AggregateKey: "watch:2",
		Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now,
		Count: 1, PayloadJSON: `{"count":1,"message":"first"}`, DesktopState: "platform_unavailable",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"desktop_sent_count", "desktop_sent_payload_json"} {
		if got := notificationColumn(t, db, off.ID, column); got != "" {
			t.Errorf("%s = %q for a desktop leg that never sent, want NULL", column, got)
		}
	}
	held, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "discovery_new", EventKind: "watch.alert", AggregateKey: "watch:3",
		Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now,
		Count: 1, PayloadJSON: `{"count":1,"message":"first"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := ledger.SetDesktopState(ctx, held.ID, "suppressed_presence", now); err != nil || !applied {
		t.Fatalf("suppression transition = %v, %v", applied, err)
	}
	if got := notificationColumn(t, db, held.ID, "desktop_sent_payload_json"); got != "" {
		t.Errorf("suppressed leg recorded a delivery snapshot %q", got)
	}
}

// Every nonterminal desktop transition is a compare-and-swap: a stale caller
// cannot pull a superseded row back into the drain.
func TestNotificationLedgerSetDesktopStateRefusesTerminalRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	row, err := ledger.Upsert(ctx, NotificationRecord{
		Category: "completion_batch", EventKind: "batch.progress", AggregateKey: "batch-7",
		Phase: "checkpoint", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now,
		Count: 1, PayloadJSON: `{"count":1}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if superseded, err := ledger.SupersedeCheckpoints(ctx, "batch-7", now); err != nil || superseded != 1 {
		t.Fatalf("supersede = %d, %v", superseded, err)
	}
	for _, state := range []string{"held", "dropped_quiet", "platform_unavailable", "suppressed_presence", "reserved"} {
		applied, err := ledger.SetDesktopState(ctx, row.ID, state, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if applied {
			t.Fatalf("transition to %q applied to a superseded row", state)
		}
		if got := notificationColumn(t, db, row.ID, "desktop_state"); got != "superseded" {
			t.Fatalf("desktop_state = %q after a lost swap to %q, want superseded", got, state)
		}
	}
	if applied, err := ledger.SetDesktopState(ctx, row.ID, "attempted", now.Add(time.Minute)); err != nil || applied {
		t.Fatalf("attempted transition from superseded = %v, %v, want false", applied, err)
	}
}

func TestRecordSystemEventIsJobless(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RecordSystemEvent(ctx, "notify.attempted", map[string]any{"category": "request_outcome"}); err != nil {
		t.Fatal(err)
	}
	entries, err := db.RecentEvents(10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].JobID != "" || entries[0].Kind != "notify.attempted" {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestNotificationTimeParseErrorSurfaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	makeRow := func(cat, kind, agg, phase string, window time.Time) NotificationRecord {
		r, err := ledger.Upsert(ctx, NotificationRecord{Category: cat, EventKind: kind, AggregateKey: agg, Phase: phase, WindowStart: window, FirstAt: window, LastAt: window, AvailableAt: window, Count: 1, PayloadJSON: `{"message":"ok"}`})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Row for DueDesktop
	r1 := makeRow("decision_opened", "action.opened", "agg:1", "opened", now)
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET first_at=? WHERE id=?`, "not-rfc3339", r1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.DueDesktop(ctx, now.Add(time.Hour), 10); err == nil {
		t.Fatal("DueDesktop with bad first_at = nil, want error")
	} else if !contains(err.Error(), itoa(r1.ID)) {
		t.Fatalf("DueDesktop error %q must name row %d", err, r1.ID)
	}
	// Fix r1 so later tests can proceed
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET first_at=? WHERE id=?`, now.Format(time.RFC3339Nano), r1.ID); err != nil {
		t.Fatal(err)
	}
	// Row for DueWebhook
	r2 := makeRow("decision_opened", "action.opened", "agg:2", "opened", now.Add(time.Hour))
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET first_at=? WHERE id=?`, "bad-time", r2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.DueWebhook(ctx, now.Add(2*time.Hour), 10); err == nil {
		t.Fatal("DueWebhook with bad first_at = nil, want error")
	} else if !contains(err.Error(), itoa(r2.ID)) {
		t.Fatalf("DueWebhook error %q must name row %d", err, r2.ID)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET first_at=? WHERE id=?`, now.Format(time.RFC3339Nano), r2.ID); err != nil {
		t.Fatal(err)
	}
	// Row for LatestCheckpoint
	r3 := makeRow("completion_batch", "batch.checkpoint", "cohort:1", "checkpoint", now.Add(2*time.Hour))
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET window_start=? WHERE id=?`, "bogus", r3.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ledger.LatestCheckpoint(ctx, "cohort:1"); err == nil {
		t.Fatal("LatestCheckpoint with bad window_start = nil, want error")
	} else if !contains(err.Error(), itoa(r3.ID)) {
		t.Fatalf("LatestCheckpoint error %q must name row %d", err, r3.ID)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET window_start=? WHERE id=?`, now.Add(2*time.Hour).Format(time.RFC3339Nano), r3.ID); err != nil {
		t.Fatal(err)
	}
	// Row for scanNotification via Upsert getByIdentity
	r4 := makeRow("request_outcome", "request.outcome", "job:2", "terminal", now.Add(3*time.Hour))
	if _, err := db.DB().ExecContext(ctx, `UPDATE notification_intents SET desktop_reserved_at=? WHERE id=?`, "not-a-time", r4.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Upsert(ctx, NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:2", Phase: "terminal", WindowStart: now.Add(3 * time.Hour), FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"message":"x"}`}); err == nil {
		t.Fatal("Upsert getByIdentity with bad desktop_reserved_at = nil, want error")
	} else if !contains(err.Error(), itoa(r4.ID)) {
		t.Fatalf("Upsert error %q must name row %d", err, r4.ID)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 || search(s, substr))
}
func search(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
func itoa(n int64) string {
	s := ""
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	if neg {
		s = "-" + s
	}
	return s
}

// notificationColumn reads one column straight from the row so a test can
// assert on state the ledger's own readers normalise away.
func notificationColumn(t *testing.T, db *Store, id int64, column string) string {
	t.Helper()
	var value *string
	if err := db.db.QueryRowContext(context.Background(),
		`SELECT `+column+` FROM notification_intents WHERE id=?`, id).Scan(&value); err != nil {
		t.Fatalf("reading %s of intent %d: %v", column, id, err)
	}
	if value == nil {
		return ""
	}
	return *value
}

func notificationPhaseCount(t *testing.T, db *Store, aggregateKey, phase string) int {
	t.Helper()
	var count int
	if err := db.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM notification_intents WHERE aggregate_key=? AND phase=?`,
		aggregateKey, phase).Scan(&count); err != nil {
		t.Fatalf("counting %s/%s rows: %v", aggregateKey, phase, err)
	}
	return count
}

func TestNotificationLedgerSupersedeCheckpointsRetiresOnlyLiveCheckpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	seed := func(aggregateKey, phase, desktopState string, window time.Time) NotificationRecord {
		t.Helper()
		rec, err := ledger.Upsert(ctx, NotificationRecord{Category: "completion_batch", EventKind: "batch.progress", AggregateKey: aggregateKey, Phase: phase, WindowStart: window, FirstAt: window, LastAt: window, AvailableAt: window, Count: 1, DesktopState: desktopState, PayloadJSON: `{"count":1}`})
		if err != nil {
			t.Fatalf("seeding %s/%s: %v", aggregateKey, phase, err)
		}
		return rec
	}
	pending := seed("batch-1", "checkpoint", "pending", now)
	held := seed("batch-1", "checkpoint", "held", now.Add(time.Minute))
	reserved := seed("batch-1", "checkpoint", "reserved", now.Add(2*time.Minute))
	final := seed("batch-1", "final", "pending", now)
	otherBatch := seed("batch-2", "checkpoint", "pending", now)

	superseded, err := ledger.SupersedeCheckpoints(ctx, "batch-1", now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if superseded != 2 {
		t.Fatalf("superseded rows = %d, want 2 (the pending and held checkpoints)", superseded)
	}
	for _, want := range []struct {
		name  string
		id    int64
		state string
	}{
		{"pending checkpoint", pending.ID, "superseded"},
		{"held checkpoint", held.ID, "superseded"},
		{"reserved checkpoint", reserved.ID, "reserved"},
		{"final leg", final.ID, "pending"},
		{"other batch checkpoint", otherBatch.ID, "pending"},
	} {
		if got := notificationColumn(t, db, want.id, "desktop_state"); got != want.state {
			t.Errorf("%s desktop_state = %q, want %q", want.name, got, want.state)
		}
	}
	rows, err := ledger.DueDesktop(ctx, now.Add(3*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("due desktop rows after supersession = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if row.ID == pending.ID || row.ID == held.ID {
			t.Errorf("superseded checkpoint %d is still due for the desktop", row.ID)
		}
	}
}

func TestNotificationLedgerSupersedeAndUpsertCheckpointIsAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	checkpoint, err := ledger.Upsert(ctx, NotificationRecord{Category: "completion_batch", EventKind: "batch.progress", AggregateKey: "batch-1", Phase: "checkpoint", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 3, PayloadJSON: `{"count":3}`})
	if err != nil {
		t.Fatal(err)
	}
	finalAt := now.Add(5 * time.Minute)
	finalRec := NotificationRecord{Category: "completion_batch", EventKind: "batch.completed", AggregateKey: "batch-1", Phase: "final", WindowStart: finalAt, FirstAt: now, LastAt: finalAt, AvailableAt: finalAt, Count: 1, PayloadJSON: `{"count":7}`}

	// A rejecting trigger is the only way to fail the insert leg after the
	// supersession update has already run inside the transaction. That is
	// exactly the window the single transaction exists to close: a batch whose
	// checkpoint is cancelled without its replacement completion.
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER notification_insert_fails BEFORE INSERT ON notification_intents
		BEGIN SELECT RAISE(ABORT, 'insert leg rejected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.SupersedeAndUpsertCheckpoint(ctx, "batch-1", finalAt, finalRec); err == nil {
		t.Fatal("SupersedeAndUpsertCheckpoint reported success while the insert leg was blocked")
	}
	if _, err := db.db.ExecContext(ctx, `DROP TRIGGER notification_insert_fails`); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, checkpoint.ID, "desktop_state"); got != "pending" {
		t.Fatalf("checkpoint desktop_state = %q after a failed finalisation, want %q: the batch completion is lost", got, "pending")
	}
	if got := notificationPhaseCount(t, db, "batch-1", "final"); got != 0 {
		t.Fatalf("final rows after a failed finalisation = %d, want 0", got)
	}

	stored, err := ledger.SupersedeAndUpsertCheckpoint(ctx, "batch-1", finalAt, finalRec)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ID == 0 || stored.Count != 1 || stored.PayloadJSON != `{"count":7}` {
		t.Fatalf("stored final leg = %+v, want one row carrying the final payload", stored)
	}
	if got := notificationColumn(t, db, checkpoint.ID, "desktop_state"); got != "superseded" {
		t.Fatalf("checkpoint desktop_state = %q after finalisation, want %q", got, "superseded")
	}
	rows, err := ledger.DueDesktop(ctx, finalAt, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != stored.ID {
		t.Fatalf("due desktop rows = %+v, want only the final leg %d", rows, stored.ID)
	}
	latest, ok, err := ledger.LatestCheckpoint(ctx, "batch-1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || latest.ID != checkpoint.ID || latest.DesktopState != "superseded" {
		t.Fatalf("latest checkpoint = %+v (found=%v), want row %d superseded", latest, ok, checkpoint.ID)
	}

	// Re-finalising the same identity coalesces into the existing final row
	// and replaces its payload rather than duplicating the completion.
	replay := finalRec
	replay.PayloadJSON = `{"count":9}`
	again, err := ledger.SupersedeAndUpsertCheckpoint(ctx, "batch-1", now.Add(6*time.Minute), replay)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != stored.ID {
		t.Fatalf("re-finalisation created row %d, want the existing row %d", again.ID, stored.ID)
	}
	if again.Count != 2 || again.PayloadJSON != `{"count":9}` {
		t.Fatalf("re-finalised leg = %+v, want count 2 and the replacement payload", again)
	}
	if got := notificationPhaseCount(t, db, "batch-1", "final"); got != 1 {
		t.Fatalf("final rows after re-finalisation = %d, want 1", got)
	}
}

func TestNotificationLedgerWebhookStateAndDesktopAvailabilityRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	row, err := ledger.Upsert(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "batch-9", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`})
	if err != nil {
		t.Fatal(err)
	}
	due, err := ledger.DueWebhook(ctx, now, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != row.ID {
		t.Fatalf("due webhook rows = %+v, want the pending leg %d", due, row.ID)
	}
	attemptedAt := now.Add(time.Minute)
	if err := ledger.SetWebhookState(ctx, row.ID, "attempted", attemptedAt); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "attempted" {
		t.Fatalf("webhook_state = %q, want %q", got, "attempted")
	}
	if got := notificationColumn(t, db, row.ID, "webhook_attempted_at"); got != formatNotificationTime(attemptedAt) {
		t.Fatalf("webhook_attempted_at = %q, want %q", got, formatNotificationTime(attemptedAt))
	}
	due, err = ledger.DueWebhook(ctx, now.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("attempted leg is still due for webhook delivery: %+v", due)
	}
	if err := ledger.SetWebhookState(ctx, row.ID, "sent", now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "sent" {
		t.Fatalf("webhook_state = %q, want %q", got, "sent")
	}
	if got := notificationColumn(t, db, row.ID, "webhook_attempted_at"); got != formatNotificationTime(attemptedAt) {
		t.Fatalf("a non-attempt transition restamped webhook_attempted_at = %q, want %q", got, formatNotificationTime(attemptedAt))
	}

	// SetDesktopAvailable defers a held leg only; a pending leg keeps its slot.
	deferred := now.Add(time.Hour)
	if err := ledger.SetDesktopAvailable(ctx, row.ID, deferred); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, row.ID, "available_at"); got != formatNotificationTime(now) {
		t.Fatalf("pending leg available_at = %q, want %q left untouched", got, formatNotificationTime(now))
	}
	if applied, err := ledger.SetDesktopState(ctx, row.ID, "held", now); err != nil || !applied {
		t.Fatalf("hold transition = %v, %v", applied, err)
	}
	if err := ledger.SetDesktopAvailable(ctx, row.ID, deferred); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, row.ID, "available_at"); got != formatNotificationTime(deferred) {
		t.Fatalf("held leg available_at = %q, want %q", got, formatNotificationTime(deferred))
	}
	early, err := ledger.DueDesktop(ctx, now.Add(30*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(early) != 0 {
		t.Fatalf("deferred leg is due before its new availability: %+v", early)
	}
	released, err := ledger.DueDesktop(ctx, deferred, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(released) != 1 || released[0].ID != row.ID || released[0].DesktopState != "held" {
		t.Fatalf("released desktop rows = %+v, want the held leg %d", released, row.ID)
	}
}

// The webhook claim is the at-most-once boundary: one claimant wins, the leg
// leaves the due set, and failures settle visibly as failed with a stamp.
func TestNotificationLedgerClaimWebhookIsAtMostOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	row, err := ledger.Upsert(ctx, NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:claim", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := ledger.ClaimWebhook(ctx, row.ID, now)
	if err != nil || !claimed {
		t.Fatalf("first claim = %v, %v, want true", claimed, err)
	}
	again, err := ledger.ClaimWebhook(ctx, row.ID, now)
	if err != nil || again {
		t.Fatalf("second claim = %v, %v, want false so concurrent drains cannot POST twice", again, err)
	}
	if missing, err := ledger.ClaimWebhook(ctx, row.ID+999, now); err != nil || missing {
		t.Fatalf("missing claim = %v, %v, want false", missing, err)
	}
	due, err := ledger.DueWebhook(ctx, now.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("claimed leg is still due: %+v", due)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "sending" {
		t.Fatalf("webhook_state after claim = %q, want sending", got)
	}
	failedAt := now.Add(time.Minute)
	if err := ledger.SetWebhookState(ctx, row.ID, "failed", failedAt); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "failed" {
		t.Fatalf("webhook_state after failure = %q, want failed", got)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_attempted_at"); got != formatNotificationTime(failedAt) {
		t.Fatalf("webhook_attempted_at after failure = %q, want the failure time", got)
	}
	due, err = ledger.DueWebhook(ctx, now.Add(2*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("failed leg is still due: %+v", due)
	}
	if settled, err := ledger.ClaimWebhook(ctx, row.ID, now); err != nil || settled {
		t.Fatalf("claim after failure = %v, %v, want false", settled, err)
	}
}

// DeferWebhook requeues a claimed leg as pending with a webhook-owned retry
// time and records the first failure once. The retry time gates both
// DueWebhook and ClaimWebhook, whatever happens to the desktop leg's
// available_at. Once the window has elapsed since the first failure the row
// settles instead: undelivered when no attempt was answered. Only the claim
// holder's sending row moves: settled rows and unknown IDs stay put.
func TestNotificationLedgerDeferWebhookRequeuesClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	const window = 24 * time.Hour
	rec := NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:defer", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`}
	row, err := ledger.UpsertWebhookGeneration(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	retryAt := now.Add(5 * time.Minute)
	if state, err := ledger.DeferWebhook(ctx, row.ID, now, retryAt, window, false); err != nil || state != "pending" {
		t.Fatalf("defer = %q, %v, want pending", state, err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "pending" {
		t.Fatalf("webhook_state after defer = %q, want pending", got)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_attempted_at"); got != formatNotificationTime(retryAt) {
		t.Fatalf("webhook_attempted_at after defer = %q, want the retry time %q", got, formatNotificationTime(retryAt))
	}
	if got := notificationColumn(t, db, row.ID, "webhook_first_failed_at"); got != formatNotificationTime(now) {
		t.Fatalf("webhook_first_failed_at after defer = %q, want the failure time %q", got, formatNotificationTime(now))
	}
	if got := notificationColumn(t, db, row.ID, "available_at"); got != formatNotificationTime(now) {
		t.Fatalf("available_at after defer = %q, want the desktop leg's %q kept", got, formatNotificationTime(now))
	}
	due, err := ledger.DueWebhook(ctx, now.Add(time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("deferred leg is due inside the backoff: %+v", due)
	}
	// A caller holding the due snapshot from before the deferral cannot
	// claim inside the backoff: the claim itself checks the retry time.
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, now.Add(time.Minute)); err != nil || claimed {
		t.Fatalf("claim inside the backoff = %v, %v, want false", claimed, err)
	}
	// The producer's byte-identical retry inside the backoff returns the
	// deferred row unchanged instead of growing its count.
	replayed, err := ledger.UpsertWebhookGeneration(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.ID != row.ID || replayed.Count != 1 {
		t.Fatalf("replay into the deferred row = id %d count %d, want id %d count 1", replayed.ID, replayed.Count, row.ID)
	}
	// Quiet hours or a reminder upsert can move the shared available_at
	// later; the retry still comes due on its own webhook-owned time.
	if _, err := db.db.ExecContext(ctx, `UPDATE notification_intents SET available_at=? WHERE id=?`, formatNotificationTime(now.Add(8*time.Hour)), row.ID); err != nil {
		t.Fatal(err)
	}
	due, err = ledger.DueWebhook(ctx, retryAt, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != row.ID {
		t.Fatalf("due rows after the backoff = %+v, want the deferred row %d", due, row.ID)
	}
	// A later deferral keeps the first failure time, and once the window
	// has elapsed since it the row is no longer deferred.
	later := now.Add(time.Hour)
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, later); err != nil || !claimed {
		t.Fatalf("claim after the backoff = %v, %v, want true", claimed, err)
	}
	if state, err := ledger.DeferWebhook(ctx, row.ID, later, later.Add(5*time.Minute), window, false); err != nil || state != "pending" {
		t.Fatalf("second defer = %q, %v, want pending", state, err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_first_failed_at"); got != formatNotificationTime(now) {
		t.Fatalf("webhook_first_failed_at after a second defer = %q, want the first failure %q kept", got, formatNotificationTime(now))
	}
	expired := now.Add(window)
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, expired); err != nil || !claimed {
		t.Fatalf("claim at the window = %v, %v, want true", claimed, err)
	}
	if state, err := ledger.DeferWebhook(ctx, row.ID, expired, expired.Add(5*time.Minute), window, false); err != nil || state != "undelivered" {
		t.Fatalf("defer past the window = %q, %v, want undelivered", state, err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "undelivered" {
		t.Fatalf("webhook_state after an expired defer = %q, want undelivered", got)
	}
	// A settled row is not the claim holder's: deferring it moves nothing.
	if state, err := ledger.DeferWebhook(ctx, row.ID, expired, expired.Add(time.Hour), window, true); err != nil || state != "" {
		t.Fatalf("defer of a settled row = %q, %v, want nothing", state, err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "undelivered" {
		t.Fatalf("webhook_state after deferring a settled row = %q, want undelivered", got)
	}
	// An unknown ID moves nothing and reports no error.
	if state, err := ledger.DeferWebhook(ctx, row.ID+999, retryAt, retryAt, window, false); err != nil || state != "" {
		t.Fatalf("deferring a missing row = %q, %v, want nothing", state, err)
	}
}

// A retry window that expires after any attempt got an HTTP answer settles
// failed, not undelivered, even when the last attempt never sent the
// request: the receiver may have committed the answered one.
func TestNotificationLedgerDeferWebhookAnsweredAttemptExpiresFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	const window = 24 * time.Hour
	rec := NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:answered", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`}
	row, err := ledger.UpsertWebhookGeneration(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	if state, err := ledger.DeferWebhook(ctx, row.ID, now, now.Add(5*time.Minute), window, true); err != nil || state != "pending" {
		t.Fatalf("defer after a 503 = %q, %v, want pending", state, err)
	}
	expired := now.Add(window)
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, expired); err != nil || !claimed {
		t.Fatalf("claim at the window = %v, %v", claimed, err)
	}
	if state, err := ledger.DeferWebhook(ctx, row.ID, expired, expired.Add(5*time.Minute), window, false); err != nil || state != "failed" {
		t.Fatalf("expiry after an answered attempt = %q, %v, want failed", state, err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_state"); got != "failed" {
		t.Fatalf("webhook_state = %q, want failed", got)
	}
}

// A successful POST settles as attempted with the same visible stamp the
// failure path uses, so both outcomes stay distinguishable from pending.
func TestNotificationLedgerClaimWebhookSuccessStampsAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	row, err := ledger.Upsert(ctx, NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:deliver", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, row.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	settledAt := now.Add(time.Minute)
	if err := ledger.SetWebhookState(ctx, row.ID, "attempted", settledAt); err != nil {
		t.Fatal(err)
	}
	if got := notificationColumn(t, db, row.ID, "webhook_attempted_at"); got != formatNotificationTime(settledAt) {
		t.Fatalf("webhook_attempted_at after success = %q, want the settle time", got)
	}
}

// A merge that lands after the webhook claim must neither rewrite the
// claimed snapshot nor drop the late event: the generation upsert queues a
// fresh generation row with its own delivery key, and the claimed payload
// stays frozen. Plain Upsert keeps desktop-leg coalescing: it still merges
// into the row, because only the webhook snapshot is immutable.
func TestNotificationLedgerPostClaimMergeRedirectsToNewGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "decision:postclaim", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1,"message":"first"}`})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, first.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	before := notificationColumn(t, db, first.ID, "payload_json")
	second, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "decision:postclaim", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now.Add(time.Minute), AvailableAt: now.Add(time.Minute), Count: 1, PayloadJSON: `{"count":1,"message":"second"}`})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatalf("post-claim merge reused row %d, want a fresh generation row with its own key", first.ID)
	}
	if second.Count != 1 || second.WebhookState != "pending" {
		t.Fatalf("generation = %+v, want count 1 with a pending webhook leg", second)
	}
	if got := notificationColumn(t, db, first.ID, "payload_json"); got != before {
		t.Fatalf("claimed payload = %q, want the frozen snapshot %q", got, before)
	}
	if got := notificationColumn(t, db, first.ID, "count"); got != "1" {
		t.Fatalf("claimed count = %q, want 1", got)
	}
}

// A non-pending desktop leg never blocks the webhook generation redirect:
// the redirect fires on the webhook leg alone.
func TestNotificationLedgerPostClaimMergeRedirectsWithHeldDesktop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "decision:held", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1,"message":"first"}`})
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := ledger.SetDesktopState(ctx, first.ID, "suppressed_presence", now); err != nil || !applied {
		t.Fatalf("suppression transition = %v, %v, want true", applied, err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, first.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	second, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "decision:held", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now.Add(time.Minute), AvailableAt: now.Add(time.Minute), Count: 1, PayloadJSON: `{"count":1,"message":"second"}`})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatalf("post-claim merge reused row %d, want a fresh generation row", first.ID)
	}
	if got := notificationColumn(t, db, first.ID, "count"); got != "1" {
		t.Fatalf("claimed count = %q, want 1", got)
	}
}

// A distinct second decision with an identical payload is a new event even
// when nothing else differs except time: a later LastAt must queue a fresh
// generation instead of being suppressed as a replay.
func TestNotificationLedgerIdenticalPayloadWithLaterTimeOpensNewGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:distinct", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, first.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	second, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:distinct", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now.Add(time.Minute), AvailableAt: now.Add(time.Minute), Count: 1, PayloadJSON: `{"count":1}`})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatalf("identical payload with a later time reused row %d: a distinct decision was dropped", first.ID)
	}
	if second.Count != 1 || second.WebhookState != "pending" {
		t.Fatalf("generation = %+v, want count 1 with a pending webhook leg", second)
	}
}

// A producer retry after the first generation settles is the exact same
// event: same identity, LastAt, count, and payload. It must return the
// settled row instead of opening a new generation, so the lost claim skips
// delivery and the key POSTs once.
func TestNotificationLedgerSettledRetryReturnsSameGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	mkrow := func() NotificationRecord {
		return NotificationRecord{Category: "request_outcome", EventKind: "request.outcome", AggregateKey: "job:settled-retry", Phase: "terminal", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1}`}
	}
	first, err := ledger.UpsertWebhookGeneration(ctx, mkrow())
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, first.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	if err := ledger.SetWebhookState(ctx, first.ID, "attempted", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	retry, err := ledger.UpsertWebhookGeneration(ctx, mkrow())
	if err != nil {
		t.Fatal(err)
	}
	if retry.ID != first.ID {
		t.Fatalf("settled retry opened row %d, want the settled generation %d", retry.ID, first.ID)
	}
	var n int
	if err := db.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_intents`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("ledger rows = %d, want the single settled generation", n)
	}
}

// A retry of a redirected event matches its own generation: after the
// original generation settles, event B redirects to +1ns and settles, and
// a byte-identical retry of B must return the +1ns row instead of opening
// a +2ns duplicate.
func TestNotificationLedgerRedirectedGenerationRetryMatchesOwnGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	first, err := ledger.UpsertWebhookGeneration(ctx, NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "decision:breplay", Phase: "opened", WindowStart: now, FirstAt: now, LastAt: now, AvailableAt: now, Count: 1, PayloadJSON: `{"count":1,"message":"first"}`})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, first.ID, now); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want true", claimed, err)
	}
	if err := ledger.SetWebhookState(ctx, first.ID, "attempted", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	secondAt := now.Add(2 * time.Minute)
	eventB := func() NotificationRecord {
		return NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: "decision:breplay", Phase: "opened", WindowStart: now, FirstAt: secondAt, LastAt: secondAt, AvailableAt: secondAt, Count: 1, PayloadJSON: `{"count":1,"message":"second"}`}
	}
	second, err := ledger.UpsertWebhookGeneration(ctx, eventB())
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatalf("late event reused settled row %d, want a fresh generation", first.ID)
	}
	if claimed, err := ledger.ClaimWebhook(ctx, second.ID, now); err != nil || !claimed {
		t.Fatalf("generation claim = %v, %v, want true", claimed, err)
	}
	if err := ledger.SetWebhookState(ctx, second.ID, "attempted", secondAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	retry, err := ledger.UpsertWebhookGeneration(ctx, eventB())
	if err != nil {
		t.Fatal(err)
	}
	if retry.ID != second.ID {
		t.Fatalf("redirected retry opened row %d, want its own settled generation %d", retry.ID, second.ID)
	}
	var n int
	if err := db.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_intents`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("ledger rows = %d, want the two settled generations", n)
	}
}

// Coalescing two webhook events must keep what each one carried: nested
// per-event maps accumulate key by key, an entry both sides mention is merged
// rather than replaced, and the count is the merged total. The plain desktop
// upsert merges in SQL (json_patch); the generation path merges in Go, so both
// must agree or the webhook digest differs from the desktop one.
func TestNotificationLedgerWebhookMergeKeepsNestedEventDetailFromBothEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	firstPayload := `{"count":1,"message":"first","events":{"a":{"doi":"10.1/a","state":"opened"}}}`
	secondPayload := `{"count":1,"message":"second","events":{"a":{"state":"done"},"b":{"doi":"10.1/b"}}}`
	record := func(key string, last time.Time, payload string) NotificationRecord {
		return NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: key, Phase: "opened", WindowStart: now, FirstAt: now, LastAt: last, AvailableAt: last, Count: 1, PayloadJSON: payload}
	}

	var generation, desktop NotificationRecord
	for i, payload := range []string{firstPayload, secondPayload} {
		last := now.Add(time.Duration(i) * time.Minute)
		if generation, err = ledger.UpsertWebhookGeneration(ctx, record("decision:nested-webhook", last, payload)); err != nil {
			t.Fatal(err)
		}
		if desktop, err = ledger.Upsert(ctx, record("decision:nested-desktop", last, payload)); err != nil {
			t.Fatal(err)
		}
	}

	want := map[string]any{
		"count":   float64(2),
		"message": "second",
		"events": map[string]any{
			"a": map[string]any{"doi": "10.1/a", "state": "done"},
			"b": map[string]any{"doi": "10.1/b"},
		},
	}
	for name, row := range map[string]NotificationRecord{"webhook generation": generation, "desktop upsert": desktop} {
		var got map[string]any
		if err := json.Unmarshal([]byte(row.PayloadJSON), &got); err != nil {
			t.Fatalf("%s payload %q: %v", name, row.PayloadJSON, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s payload = %s, want %v", name, row.PayloadJSON, want)
		}
		if row.Count != 2 {
			t.Fatalf("%s count = %d, want 2", name, row.Count)
		}
	}
}

// A stored payload that is not a JSON object cannot be patched key by key, so
// the incoming payload replaces it instead of the merge failing or dropping the
// new event.
func TestMergeWebhookPayloadFallsBackToIncomingWhenEitherSideIsNotAnObject(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ stored, incoming string }{
		"stored array":    {`["x"]`, `{"count":1,"message":"b"}`},
		"stored scalar":   {`7`, `{"count":1,"message":"b"}`},
		"incoming array":  {`{"count":1,"message":"a"}`, `["y"]`},
		"incoming scalar": {`{"count":1,"message":"a"}`, `"y"`},
	} {
		if got := mergeWebhookPayload(tc.stored, tc.incoming, 2); got != tc.incoming {
			t.Fatalf("%s: merged = %q, want the incoming payload %q", name, got, tc.incoming)
		}
	}
}

// The recursion arm descends through every shared object level, replaces a
// value when either side is not an object, and adds keys only the incoming
// payload has.
func TestDeepPatchWebhookPayloadRecursesAndReplacesOnShapeMismatch(t *testing.T) {
	t.Parallel()
	dst := map[string]any{
		"a": map[string]any{"b": map[string]any{"x": 1.0, "y": 2.0}},
		"c": map[string]any{"k": 1.0},
		"d": 5.0,
	}
	src := map[string]any{
		"a": map[string]any{"b": map[string]any{"y": 3.0, "z": 4.0}},
		"c": 5.0,
		"d": map[string]any{"m": 1.0},
		"e": map[string]any{"n": 1.0},
	}
	deepPatchWebhookPayload(dst, src)
	want := map[string]any{
		"a": map[string]any{"b": map[string]any{"x": 1.0, "y": 3.0, "z": 4.0}},
		"c": 5.0,
		"d": map[string]any{"m": 1.0},
		"e": map[string]any{"n": 1.0},
	}
	if !reflect.DeepEqual(dst, want) {
		t.Fatalf("patched = %v, want %v", dst, want)
	}
}

// json_patch (the plain upsert) follows RFC 7396: a null deletes the key and a
// nested object patched in where none existed is stripped of its nulls. The
// generation path merges in Go and must produce the same payload.
func TestNotificationLedgerWebhookMergeNullDeletesKeyLikeJSONPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := Open(ctx, seededDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := db.Notifications()
	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	payloads := []string{
		`{"count":1,"keep":1,"drop":2,"events":{"a":{"x":1,"y":2}}}`,
		`{"count":1,"drop":null,"events":{"a":{"x":null},"b":{"n":null,"m":1}}}`,
	}
	record := func(key string, last time.Time, payload string) NotificationRecord {
		return NotificationRecord{Category: "decision_opened", EventKind: "action.opened", AggregateKey: key, Phase: "opened", WindowStart: now, FirstAt: now, LastAt: last, AvailableAt: last, Count: 1, PayloadJSON: payload}
	}
	var generation, desktop NotificationRecord
	for i, payload := range payloads {
		last := now.Add(time.Duration(i) * time.Minute)
		if generation, err = ledger.UpsertWebhookGeneration(ctx, record("decision:null-webhook", last, payload)); err != nil {
			t.Fatal(err)
		}
		if desktop, err = ledger.Upsert(ctx, record("decision:null-desktop", last, payload)); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]any{
		"count": float64(2),
		"keep":  float64(1),
		"events": map[string]any{
			"a": map[string]any{"y": float64(2)},
			"b": map[string]any{"m": float64(1)},
		},
	}
	for name, row := range map[string]NotificationRecord{"webhook generation": generation, "desktop upsert": desktop} {
		var got map[string]any
		if err := json.Unmarshal([]byte(row.PayloadJSON), &got); err != nil {
			t.Fatalf("%s payload %q: %v", name, row.PayloadJSON, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s payload = %s, want %v", name, row.PayloadJSON, want)
		}
	}
}

// A stored or incoming JSON null decodes to a nil map without an error; merging
// must fall back to the incoming payload rather than write into a nil map.
func TestMergeWebhookPayloadTopLevelNullFallsBackToIncoming(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ stored, incoming string }{
		"stored null":   {`null`, `{"count":1,"message":"b"}`},
		"incoming null": {`{"count":1,"message":"a"}`, `null`},
	} {
		if got := mergeWebhookPayload(tc.stored, tc.incoming, 2); got != tc.incoming {
			t.Fatalf("%s: merged = %q, want the incoming payload %q", name, got, tc.incoming)
		}
	}
}
