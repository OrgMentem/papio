// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"strings"
	"testing"

	"papio/internal/syspause"
)

func TestSystemRPCPausesAndResumesAcquisition(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	call := func(method string, params any) syspause.State {
		t.Helper()
		var state syspause.State
		if rpcErr := callMethod(t, router, method, params, &state); rpcErr != nil {
			t.Fatalf("%s: %+v", method, rpcErr)
		}
		return state
	}
	if state := call("system.status", struct{}{}); state != (syspause.State{}) {
		t.Fatalf("initial status = %+v", state)
	}
	paused := call("system.pause", map[string]string{"reason": "travel"})
	if !paused.Paused || paused.Reason != "travel" || paused.PausedAt == "" {
		t.Fatalf("system.pause = %+v", paused)
	}
	if !system.App.Pause.Paused(context.Background()) {
		t.Fatal("the acquisition service did not see the pause")
	}
	checks := system.DoctorReport(context.Background()).Checks
	found := false
	for _, check := range checks {
		found = found || check.Name == "acquisition_pause"
	}
	if !found {
		t.Fatalf("doctor does not name the pause: %+v", checks)
	}
	if state := call("system.status", struct{}{}); state != paused {
		t.Fatalf("status = %+v, want %+v", state, paused)
	}
	if state := call("system.resume", struct{}{}); state.Paused {
		t.Fatalf("system.resume = %+v", state)
	}
}

func TestSystemRPCRejectsBadParamsAndAMissingGate(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	for method, params := range map[string]any{
		"system.status": map[string]string{"reason": "x"},
		"system.resume": map[string]string{"reason": "x"},
		"system.pause":  map[string]string{"reason": strings.Repeat("x", syspause.MaxReasonRunes+1)},
	} {
		if rpcErr := callMethod(t, router, method, params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("%s = %+v; want invalid_argument", method, rpcErr)
		}
	}
	system.Pause = nil
	for _, method := range []string{"system.status", "system.pause", "system.resume"} {
		if rpcErr := callMethod(t, router, method, struct{}{}, nil); rpcErr == nil || rpcErr.Code != "unavailable" {
			t.Fatalf("%s without a gate = %+v; want unavailable", method, rpcErr)
		}
	}
}
