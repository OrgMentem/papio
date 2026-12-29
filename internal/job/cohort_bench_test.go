// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"fmt"
	"testing"

	"papio/internal/store"
	"papio/internal/store/storetest"
)

// BenchmarkJobCohort100 excludes setup. Each selection examines the same
// backlog without leasing it; event replay reads all 100 histories per op.
func BenchmarkJobCohort100(b *testing.B) {
	ctx := b.Context()
	dir := b.TempDir()
	if err := storetest.Seed(dir); err != nil {
		b.Fatal(err)
	}
	s, err := store.Open(ctx, dir)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	js := &Store{S: s}
	var ids [100]string
	for i := range ids {
		w := testWork()
		w.DOI = fmt.Sprintf("10.1000/cohort-%03d", i)
		result, err := js.CreateRequestForWork(ctx, fmt.Sprintf("wr_cohort_%03d", i), w, "", "", testPolicy(), nil, Attribution{QueueClass: queueClasses[i%len(queueClasses)]}, false)
		if err != nil || result.Existing {
			b.Fatalf("create %d: %+v, %v", i, result, err)
		}
		ids[i] = result.JobID
	}
	b.Run("Events", func(b *testing.B) {
		for b.Loop() {
			for _, id := range ids {
				if events, err := js.Events(ctx, id); err != nil || len(events) == 0 {
					b.Fatalf("events for %s: %v, %v", id, events, err)
				}
			}
		}
	})
	b.Run("ListPage", func(b *testing.B) {
		for b.Loop() {
			if rows, more, err := js.ListPage(ctx, "", len(ids)); err != nil || more || len(rows) != len(ids) {
				b.Fatalf("list: %d rows, more=%v, %v", len(rows), more, err)
			}
		}
	})
	b.Run("SelectRunnable", func(b *testing.B) {
		js.heldMu.Lock()
		defer js.heldMu.Unlock()
		for b.Loop() {
			if next, err := js.selectRunnable(ctx, "worker"); err != nil || next == nil {
				b.Fatalf("selection: %+v, %v", next, err)
			}
		}
	})
}
