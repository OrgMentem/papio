// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTryRemoveNeverWaitsForASubmittingRun(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, testWatchInput("busy removal"))

	watches.submissionMu.Lock()
	err := watches.TryRemoveIfNoPendingDigest(ctx, created.ID, "")
	watches.submissionMu.Unlock()
	if !errors.Is(err, ErrWatchBusy) {
		t.Fatalf("remove during a submission = %v, want ErrWatchBusy", err)
	}
	if _, err := watches.Get(ctx, created.ID); err != nil {
		t.Fatalf("busy removal changed the watch: %v", err)
	}
}

func TestTryRemoveKeepsThePendingDigestGuard(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, testWatchInput("guarded removal"))
	other := createWatch(t, watches, testWatchInput("no hits"))
	if _, err := watches.RecordDigest(ctx, created.ID, time.Now(), []DigestEntry{
		{WorkKey: "10.1000/a", DOI: "10.1000/a", Title: "A"},
		{WorkKey: "10.1000/b", DOI: "10.1000/b", Title: "B"},
	}); err != nil {
		t.Fatal(err)
	}
	counts, err := watches.PendingDigests(ctx)
	if err != nil || counts[created.ID].Count != 2 || counts[other.ID].Count != 0 {
		t.Fatalf("PendingDigests() = %v, %v", counts, err)
	}
	if err := watches.TryRemoveIfNoPendingDigest(ctx, created.ID, ""); !errors.Is(err, ErrWatchDigestPending) {
		t.Fatalf("remove with pending hits = %v, want ErrWatchDigestPending", err)
	}
	if _, err := watches.ConsumeDigest(ctx, created.ID, []string{"10.1000/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.RecordDigest(ctx, created.ID, time.Now(), []DigestEntry{{WorkKey: "10.1000/c", DOI: "10.1000/c", Title: "C"}}); err != nil {
		t.Fatal(err)
	}
	if err := watches.TryRemoveIfNoPendingDigest(ctx, created.ID, counts[created.ID].Revision); !errors.Is(err, ErrWatchDigestPending) {
		t.Fatalf("removed a different pair of hits: %v", err)
	}
	counts, err = watches.PendingDigests(ctx)
	if err != nil || counts[created.ID].Count != 2 {
		t.Fatalf("pending hits after stale confirmation = %v, %v", counts, err)
	}
	if err := watches.TryRemoveIfNoPendingDigest(ctx, created.ID, counts[created.ID].Revision); err != nil {
		t.Fatalf("confirmed remove = %v", err)
	}
	if err := watches.TryRemoveIfNoPendingDigest(ctx, other.ID, ""); err != nil {
		t.Fatalf("remove without hits = %v", err)
	}
}

// NextRun is shown to the user, so it must agree with what Due selects.
func TestNextRunAgreesWithDue(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	for _, tc := range []struct {
		name  string
		watch Watch
		want  time.Time
		ok    bool
	}{
		{"never run", Watch{Enabled: true, CadenceHours: 24}, now, true},
		{"waiting", Watch{Enabled: true, CadenceHours: 24, LastRunAt: at(-time.Hour)}, now.Add(23 * time.Hour), true},
		{"overdue", Watch{Enabled: true, CadenceHours: 24, LastRunAt: at(-48 * time.Hour)}, now, true},
		{"clock went back", Watch{Enabled: true, CadenceHours: 24, LastRunAt: at(time.Hour)}, now, true},
		{"unreadable last run", Watch{Enabled: true, CadenceHours: 24, LastRunAt: "never"}, time.Time{}, false},
		{"disabled", Watch{CadenceHours: 24, LastRunAt: at(-48 * time.Hour)}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.watch.NextRun(now)
			if ok != tc.ok || !got.Equal(tc.want) {
				t.Fatalf("NextRun() = %v, %v; want %v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}
