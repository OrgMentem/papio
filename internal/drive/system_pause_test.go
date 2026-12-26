// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package drive

import (
	"context"
	"slices"
	"testing"

	"papio/internal/syspause"
)

func TestTheSystemPauseBlocksPacedOpens(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, true)
	gate := syspause.New(h.pacer.Jobs)
	h.pacer.SystemPause = gate
	h.park("wr_system_pause", "10.1000/one", handoffKind)
	if _, err := gate.Pause(ctx, ""); err != nil {
		t.Fatal(err)
	}
	h.run()
	if got := h.browser.openedJobs(); len(got) != 0 {
		t.Fatalf("opened %v while acquisition was paused", got)
	}
	status := h.status()
	if !slices.Contains(status.Blockers, BlockSystemPaused) || status.Paused {
		t.Fatalf("status = %+v; want the system pause as a blocker and the drive's own pause untouched", status)
	}
	if _, err := gate.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	h.run()
	if got := h.browser.openedJobs(); len(got) != 1 {
		t.Fatalf("opened %v after resume, want one paper", got)
	}
}
