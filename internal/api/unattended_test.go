// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"strings"
	"testing"

	"papio/internal/browser"
	"papio/internal/doctor"
	"papio/internal/job"
)

func TestUnattendedReportsBlockedSetupWithoutResumingOrLeakingSites(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	router := Router(system)
	if rpcErr := callMethod(t, router, "system.pause", struct{}{}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	id := bulkParkedJob(t, system, "access-failure")
	for _, code := range []string{"provider_permission_missing", "provider_permission_lost"} {
		if err := system.Store.AppendEvent(ctx, id, "browser.error", map[string]any{"code": code, "message": "private.example"}); err != nil {
			t.Fatal(err)
		}
	}
	var report doctor.Report
	if rpcErr := callMethod(t, router, "doctor.unattended_v1", struct{}{}, &report); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if report.OK || !system.Pause.Paused(ctx) {
		t.Fatalf("blocked setup must stay paused: %+v", report)
	}
	checks := map[string]doctor.Check{}
	for _, c := range report.Checks {
		checks[c.Name] = c
		if strings.Contains(c.Detail+c.Remediation, "private.example") {
			t.Fatalf("leaked event detail: %+v", c)
		}
	}
	for _, name := range []string{"delegation", "acquisition", "drive", "library access"} {
		if c := checks[name]; c.Status != doctor.Fail || c.Remediation == "" {
			t.Fatalf("missing actionable %s failure: %+v", name, report)
		}
	}
	if c := checks["site access"]; c.Status != doctor.Warn || !strings.HasPrefix(c.Detail, "1 waiting") || !strings.Contains(c.Remediation, "restore") {
		t.Fatalf("permission errors must count papers, not events: %+v", c)
	}
	if checks["automatic delivery"].Status != doctor.Skip {
		t.Fatalf("optional Zotero delivery should not be required: %+v", report)
	}
	if rpcErr := callMethod(t, router, "doctor.unattended_v1", map[string]bool{"resume": true}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("invalid parameter accepted: %+v", rpcErr)
	}
}

func TestUnattendedAuthReturnNeedsIndependentConfirmation(t *testing.T) {
	r := browser.ResolverReadiness{Route: "shared", Holder: true, Evidence: job.ProfileEvidenceAuthReturned}
	if status, _, fix := signInCheck(r, nil); status == doctor.Pass || fix == "" {
		t.Fatal("a redirect alone cannot prove sign-in")
	}
	r.Shared = job.SignInSharedBySessionConfirmed
	if status, _, _ := signInCheck(r, nil); status != doctor.Pass {
		t.Fatal("ignored the subsequent library probe")
	}
	r.Holder = false
	if status, _, _ := signInCheck(r, nil); status == doctor.Pass {
		t.Fatal("a pending browser cannot use the previous holder's evidence")
	}
}
