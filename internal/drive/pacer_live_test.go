// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package drive

import (
	"context"
	"slices"
	"testing"

	"papio/internal/config"
)

func TestPacerFollowsLiveConfig(t *testing.T) {
	h := newHarness(t, false)
	live := config.NewLive(h.pacer.Config)
	h.pacer.Live = live
	disabled := func() bool {
		t.Helper()
		status, err := h.pacer.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(status.Blockers, BlockDisabled)
	}
	if !disabled() {
		t.Fatal("the drive must start disabled")
	}
	next := h.pacer.Config
	next.Drive.Enabled = true
	live.Set(next)
	if disabled() {
		t.Fatal("the drive did not follow the live setting")
	}
}
