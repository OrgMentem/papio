// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/zotio"
)

type fakeDesktop struct {
	statuses []zotio.DesktopStatus // answered in turn; the last repeats
	wait     zotio.DesktopStatus
	err      error
	asked    int
	waits    int
}

func (f *fakeDesktop) DesktopStatus(context.Context) (zotio.DesktopStatus, error) {
	if f.err != nil {
		return zotio.DesktopStatus{}, f.err
	}
	status := f.statuses[min(f.asked, len(f.statuses)-1)]
	f.asked++
	return status, nil
}

func (f *fakeDesktop) WaitForDesktop(context.Context) (zotio.DesktopStatus, error) {
	f.waits++
	return f.wait, f.err
}

var readyDesktop = zotio.DesktopStatus{Running: true, ConnectorReachable: true, State: "ready", DataDir: "/zotero"}

type changeFixture struct {
	t         *testing.T
	now       time.Time
	print     string
	refreshes int
	refresh   error
	queue     *fakeBackfillQueue
	desktop   *fakeDesktop
	watches   *Store
	listener  *ChangeListener
	id        int64
}

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	f := &changeFixture{
		t: t, now: time.Now().UTC().Add(time.Hour).Truncate(time.Second), print: "one",
		queue:   &fakeBackfillQueue{result: &zotio.QueueResult{}},
		desktop: &fakeDesktop{statuses: []zotio.DesktopStatus{readyDesktop}, wait: readyDesktop},
		watches: testStore(t),
	}
	f.id = createWatch(t, f.watches, CreateInput{Kind: KindBackfill, CadenceHours: 24, PerRunCap: 3, OnChange: true}).ID
	now := func() time.Time { return f.now }
	f.listener = &ChangeListener{
		Runner: &Runner{Store: f.watches, Backfill: f.queue, Now: now, Refresh: func(context.Context) error {
			f.refreshes++
			return f.refresh
		}},
		Desktop: f.desktop, Now: now,
		fingerprint: func(string) (string, error) { return f.print, nil },
	}
	return f
}

// advance runs the listener for d of fake time.
func (f *changeFixture) advance(d time.Duration) {
	f.t.Helper()
	for end := f.now.Add(d); f.now.Before(end); {
		f.now = f.now.Add(max(f.listener.step(context.Background()), time.Second))
	}
}

func (f *changeFixture) trigger() ChangeTrigger {
	f.t.Helper()
	triggers, err := f.watches.ChangeTriggers(context.Background())
	if err != nil || len(triggers) != 1 {
		f.t.Fatalf("change triggers = %+v, %v; want one", triggers, err)
	}
	return triggers[0]
}

func TestChangeListenerRunsOncePerSettledChange(t *testing.T) {
	f := newChangeFixture(t)
	// The first look catches items saved while the daemon was stopped.
	f.advance(2 * time.Minute)
	if len(f.queue.options) != 1 || f.refreshes != 1 {
		t.Fatalf("after start: runs = %d, refreshes = %d; want 1, 1", len(f.queue.options), f.refreshes)
	}
	f.advance(time.Hour)
	if len(f.queue.options) != 1 {
		t.Fatalf("an unchanged library ran %d times, want 1", len(f.queue.options))
	}
	changed := f.now
	f.print = "two"
	f.advance(changeSettle - changePoll)
	if len(f.queue.options) != 1 {
		t.Fatal("ran before the library was quiet")
	}
	f.advance(3 * changePoll)
	if len(f.queue.options) != 2 {
		t.Fatalf("a settled change ran %d times, want 2 in total", len(f.queue.options))
	}
	first, second := f.queue.options[0], f.queue.options[1]
	if second.Limit != 3 || second.New == nil || !second.New.After.Equal(first.New.Through) {
		t.Fatalf("second run = %+v, want the cap and a window that continues the first (%+v)", second, first.New)
	}
	if second.New.Through.Before(changed) {
		t.Fatalf("window ends %v, before the change at %v", second.New.Through, changed)
	}
	// Another change right after a run waits for the minimum gap.
	f.print = "three"
	f.advance(2 * time.Minute)
	if len(f.queue.options) != 2 {
		t.Fatal("ran again inside the minimum gap")
	}
	f.advance(changeMinGap)
	if len(f.queue.options) != 3 {
		t.Fatal("the change inside the minimum gap was lost")
	}
}

func TestChangeListenerRunsWhileZoteroKeepsWriting(t *testing.T) {
	f := newChangeFixture(t)
	f.advance(2 * time.Minute)
	runs := len(f.queue.options)
	for range 80 { // over 13 minutes without a quiet minute
		f.print += "x"
		f.advance(changePoll)
	}
	if len(f.queue.options) != runs+1 {
		t.Fatalf("runs during constant writes = %d, want 1", len(f.queue.options)-runs)
	}
	last := f.queue.options[len(f.queue.options)-1]
	if f.now.Sub(last.New.Through) < changeSettle {
		t.Fatal("the run took items the Connector may still be saving")
	}
}

func TestChangeListenerWaitsForZotero(t *testing.T) {
	f := newChangeFixture(t)
	closed := zotio.DesktopStatus{State: "stopped"}
	f.desktop.statuses = []zotio.DesktopStatus{closed}
	f.desktop.wait = closed // zotio's own timeout
	f.advance(time.Minute)
	if len(f.queue.options) != 0 || f.listener.State() != ListenerWaiting || f.desktop.waits == 0 {
		t.Fatalf("closed Zotero: runs = %d, state = %q, waits = %d", len(f.queue.options), f.listener.State(), f.desktop.waits)
	}
	f.desktop.wait = readyDesktop
	f.desktop.statuses = []zotio.DesktopStatus{readyDesktop}
	f.advance(2 * time.Minute)
	if len(f.queue.options) != 1 || f.listener.State() != ListenerListening {
		t.Fatalf("after Zotero opened: runs = %d, state = %q", len(f.queue.options), f.listener.State())
	}
}

func TestChangeListenerNeedsZotioSupport(t *testing.T) {
	for name, desktop := range map[string]*fakeDesktop{
		"no desktop commands": {err: zotio.ErrDesktopPresenceUnsupported},
		"no data directory":   {statuses: []zotio.DesktopStatus{{Running: true, ConnectorReachable: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChangeFixture(t)
			f.listener.Desktop = desktop
			if delay := f.listener.step(context.Background()); delay != changeUnsupportedRecheck || f.listener.State() != ListenerUnsupported {
				t.Fatalf("delay = %v, state = %q", delay, f.listener.State())
			}
		})
	}
}

func TestChangeListenerIdlesWithoutOnChangeWatch(t *testing.T) {
	f := newChangeFixture(t)
	off := false
	if _, err := f.watches.Edit(context.Background(), EditInput{ID: f.id, OnChange: &off}); err != nil {
		t.Fatal(err)
	}
	f.advance(10 * time.Minute)
	if f.desktop.asked != 0 || f.desktop.waits != 0 || len(f.queue.options) != 0 || f.listener.State() != ListenerIdle {
		t.Fatalf("an unused listener ran zotio: %+v, state %q", f.desktop, f.listener.State())
	}
}

func TestFailedChangeRunRetriesAndLeavesTheCadenceAlone(t *testing.T) {
	f := newChangeFixture(t)
	f.refresh = errors.New("local API closed")
	f.advance(3 * time.Hour)
	if f.refreshes <= DisableAfterFailures || f.refreshes > 12 {
		t.Fatalf("refresh attempts = %d, want more than the disable threshold but spaced", f.refreshes)
	}
	watched, err := f.watches.Get(context.Background(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	if !watched.Enabled || watched.ConsecutiveFailures != 0 || watched.LastRunAt != "" {
		t.Fatalf("failed change runs altered the timed schedule: %+v", watched)
	}
	if got := f.trigger(); !strings.Contains(got.LastChangeError, "local API closed") {
		t.Fatalf("trigger = %+v, want the error", got)
	}
	f.refresh = nil
	f.advance(time.Hour)
	if len(f.queue.options) != 1 {
		t.Fatalf("runs after recovery = %d, want the pending one", len(f.queue.options))
	}
	if got := f.trigger(); got.LastChangeError != "" || got.LastTrigger != TriggerChange || got.LastChangeRunAt == "" {
		t.Fatalf("trigger after recovery = %+v", got)
	}
}

func TestOnChangeWatchKeepsItsCadenceAndRecordsTheTrigger(t *testing.T) {
	ctx := context.Background()
	f := newChangeFixture(t)
	runner := f.listener.Runner
	if err := runner.RunChanges(ctx, f.now); err != nil {
		t.Fatal(err)
	}
	// A failed refresh does not stop the timed run: it reads the last mirror.
	f.refresh = errors.New("Zotero is closed")
	if err := runner.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.queue.options) != 2 || f.queue.options[1].New != nil || f.refreshes != 2 {
		t.Fatalf("options = %+v, refreshes = %d; want a full timed run after a refresh", f.queue.options, f.refreshes)
	}
	if got := f.trigger().LastTrigger; got != TriggerCadence {
		t.Fatalf("trigger = %q, want cadence", got)
	}
	if _, err := runner.Run(ctx, f.id); err != nil {
		t.Fatal(err)
	}
	if got := f.trigger().LastTrigger; got != TriggerManual {
		t.Fatalf("trigger = %q, want manual", got)
	}
}

func TestRunChangesSkipsDisabledAndPlainWatches(t *testing.T) {
	ctx := context.Background()
	f := newChangeFixture(t)
	createWatch(t, f.watches, CreateInput{Kind: KindBackfill, Collection: "ABCD2345", CadenceHours: 24, PerRunCap: 3})
	if _, err := f.watches.S.DB().ExecContext(ctx, `UPDATE watches SET enabled = 0 WHERE id = ?`, f.id); err != nil {
		t.Fatal(err)
	}
	if err := f.listener.Runner.RunChanges(ctx, f.now); err != nil {
		t.Fatal(err)
	}
	if len(f.queue.options) != 0 || f.refreshes != 0 {
		t.Fatalf("runs = %d, refreshes = %d; want none", len(f.queue.options), f.refreshes)
	}
}

func TestOnChangeNeedsAZoteroBackfillWatch(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	input := testWatchInput("retrieval")
	input.OnChange = true
	if _, err := watches.Create(ctx, input); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("discovery create error = %v, want invalid input", err)
	}
	on := true
	discovery := createWatch(t, watches, testWatchInput("retrieval"))
	generic := createWatch(t, watches, CreateInput{Kind: KindBackfill, CadenceHours: 24})
	if _, err := watches.S.DB().ExecContext(ctx, `INSERT INTO watch_backfill_sources (watch_id, source_name) VALUES (?, 'citations')`, generic.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{discovery.ID, generic.ID} {
		if _, err := watches.Edit(ctx, EditInput{ID: id, OnChange: &on}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("edit of watch %d error = %v, want invalid input", id, err)
		}
	}
	// Removing a watch removes its trigger.
	zotero := createWatch(t, watches, CreateInput{Kind: KindBackfill, CadenceHours: 24, OnChange: true})
	if err := watches.Remove(ctx, zotero.ID); err != nil {
		t.Fatal(err)
	}
	if left, err := watches.ChangeTriggers(ctx); err != nil || len(left) != 0 {
		t.Fatalf("triggers = %+v, %v; want none", left, err)
	}
}

func TestZoteroDatabaseFingerprint(t *testing.T) {
	dir := t.TempDir()
	if _, err := zoteroDatabaseFingerprint(dir); err == nil {
		t.Fatal("a missing database has a fingerprint")
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for _, change := range []struct{ name, body string }{
		{"zotero.sqlite", "a"}, {"zotero.sqlite", "ab"}, {"zotero.sqlite-wal", "a"}, {"zotero.sqlite-wal", "ab"},
	} {
		write(change.name, change.body)
		fingerprint, err := zoteroDatabaseFingerprint(dir)
		if err != nil || seen[fingerprint] {
			t.Fatalf("fingerprint after %+v = %q, %v; want a new one", change, fingerprint, err)
		}
		seen[fingerprint] = true
	}
}
