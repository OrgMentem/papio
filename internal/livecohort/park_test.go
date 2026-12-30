// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/job"
)

// heldPark is a needs_review job on one bound action, with later events.
func heldPark(kind, reason string, later ...map[string]any) api.JobDetailV3 {
	d := detailFor("job_held", job.StateNeedsReview, "", job.HumanAction{
		ID: 7, JobID: "job_held", Kind: kind, Status: "open", Revision: 1,
		CandidateID: 3, QuarantinePath: "/quarantine/held.pdf", QuarantineSHA256: strings.Repeat("a", 64),
	})
	d.Events = append([]map[string]any{moveAt(0, job.StateValidating, job.StateNeedsReview, reason)}, later...)
	for i, event := range d.Events {
		event["seq"] = i + 1
	}
	return d
}

// runHeldPark polls every five fake seconds with a 15-minute park window.
func runHeldPark(t *testing.T, states ...api.JobDetailV3) Result {
	t.Helper()
	daemon := newFakeDaemon()
	daemon.states["job_held"] = states
	clock := stageStart
	return runWith(t, daemon, cohortOf(work("held", bench.IdentityReview)), func(o *Options) {
		o.ParkSettle, o.PerWorkBudget = 15*time.Minute, 30*time.Minute
		o.Now = func() time.Time {
			clock = clock.Add(5 * time.Second)
			return clock
		}
	}).Results[0]
}

func TestDefinitiveParkSettlesAfterTheShortConfirmation(t *testing.T) {
	for kind, reason := range map[string]string{
		"verify_identity": "semantic_or_identity_review",
		"unsafe_pdf":      "encrypted_or_active_content",
		"manual_download": "adopted_download_rejected_unquarantined",
	} {
		t.Run(kind, func(t *testing.T) {
			// The browser can report the end of its download after the park.
			row := runHeldPark(t, heldPark(kind, reason, eventAt(5, "browser.download_complete", nil)))
			if row.Outcome != IdentityReview || row.Verdict != VerdictMet || row.StopDetail != kind {
				t.Fatalf("result = %+v, want a met identity review on %s", row, kind)
			}
			if row.ElapsedSeconds < 60 || row.ElapsedSeconds >= 120 {
				t.Fatalf("elapsed = %ds, want the one-minute confirmation", row.ElapsedSeconds)
			}
		})
	}
}

// slowReads makes each job read take 25 seconds of the fake clock.
type slowReads struct {
	*fakeDaemon
	clock     *time.Time
	parkedAt  time.Time // The first answer that showed a park.
	lastAsked time.Time
}

func (s *slowReads) Call(ctx context.Context, method string, params, result any) error {
	if method != "jobs.get_v3" {
		return s.fakeDaemon.Call(ctx, method, params, result)
	}
	s.lastAsked = *s.clock
	*s.clock = s.clock.Add(25 * time.Second)
	err := s.fakeDaemon.Call(ctx, method, params, result)
	if d, ok := result.(*api.JobDetailV3); ok && err == nil && s.parkedAt.IsZero() && parking(d.Job.State) {
		s.parkedAt = *s.clock
	}
	return err
}

func TestParkConfirmationExcludesReadLatency(t *testing.T) {
	for name, tc := range map[string]struct {
		park   api.JobDetailV3
		settle time.Duration
	}{
		"definitive park": {heldPark("verify_identity", "semantic_or_identity_review"), 15 * time.Minute},
		"ordinary window": {detailFor("job_held", job.StateAwaitingHuman, "",
			job.HumanAction{ID: 1, Kind: "openurl_handoff", Status: "open", Revision: 1}), time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			clock := stageStart
			daemon := newFakeDaemon()
			daemon.states["job_held"] = []api.JobDetailV3{detailFor("job_held", job.StateFetching, ""), tc.park}
			slow := &slowReads{fakeDaemon: daemon, clock: &clock}
			row := runWith(t, daemon, cohortOf(work("held", bench.IdentityReview)), func(o *Options) {
				o.Caller, o.ParkSettle, o.PerWorkBudget = slow, tc.settle, 30*time.Minute
				o.Now = func() time.Time {
					clock = clock.Add(time.Second)
					return clock
				}
			}).Results[0]
			held := slow.lastAsked.Sub(slow.parkedAt)
			if row.Outcome == TimedOut || held < time.Minute || held >= 2*time.Minute {
				t.Fatalf("outcome = %q after the park held for %s, want one full minute between reads", row.Outcome, held)
			}
		})
	}
}

func TestAmbiguousParkKeepsTheFullWindow(t *testing.T) {
	const reason = "semantic_or_identity_review"
	review := func(later ...map[string]any) api.JobDetailV3 { return heldPark("verify_identity", reason, later...) }
	change := func(edit func(*api.JobDetailV3)) api.JobDetailV3 {
		d := review()
		edit(&d)
		return d
	}
	awaiting := func(kinds ...string) api.JobDetailV3 {
		actions := make([]job.HumanAction, 0, len(kinds))
		for i, kind := range kinds {
			actions = append(actions, job.HumanAction{ID: int64(i + 1), Kind: kind, Status: "open", Revision: 1})
		}
		d := detailFor("job_held", job.StateAwaitingHuman, "", actions...)
		d.Events = []map[string]any{moveAt(0, job.StateResolving, job.StateAwaitingHuman, "institutional_handoff")}
		d.Events[0]["seq"] = 1
		return d
	}
	for name, d := range map[string]api.JobDetailV3{
		"open handoff":       awaiting("openurl_handoff"),
		"renewable sign-in":  awaiting("openurl_handoff", "human_auth_required"),
		"terms with handoff": awaiting("openurl_handoff", "terms_acceptance_required"),
		"no open action":     change(func(d *api.JobDetailV3) { d.Actions[0].Status = "resolved" }),
		"second open action": change(func(d *api.JobDetailV3) {
			d.Actions = append(d.Actions, api.ActionRow{HumanAction: job.HumanAction{ID: 8, Kind: "openurl_handoff", Status: "open", Revision: 1}})
		}),
		"validation error":         heldPark("validation_error", "validation_error"),
		"generic manual download":  heldPark("manual_download", "landing_page_only"),
		"retry after the park":     review(eventAt(5, "job.retry_requested", map[string]any{"reason": "explicit_retry"})),
		"queued after the park":    review(eventAt(5, "browser.job_accept", map[string]any{"disposition": job.JobAcceptDispositionQueued})),
		"driving after the park":   review(eventAt(5, "browser.provider_drive_epoch_started", nil)),
		"sign-in after the park":   review(eventAt(5, "browser.auth_pending", nil)),
		"download after the park":  review(eventAt(5, "browser.download_started", nil)),
		"legacy without binding":   change(func(d *api.JobDetailV3) { d.Actions[0].CandidateID, d.Actions[0].QuarantineSHA256 = 0, "" }),
		"legacy without revision":  change(func(d *api.JobDetailV3) { d.Actions[0].Revision = 0 }),
		"legacy without sequences": change(func(d *api.JobDetailV3) { delete(d.Events[0], "seq") }),
		"legacy without events":    change(func(d *api.JobDetailV3) { d.Events = nil }),
	} {
		t.Run(name, func(t *testing.T) {
			if row := runHeldPark(t, d); row.ElapsedSeconds < 900 || row.Outcome == TimedOut {
				t.Fatalf("outcome = %q after %ds, want a park held for the full 15 minutes", row.Outcome, row.ElapsedSeconds)
			}
		})
	}
}

// Each change arrives after 50 seconds, inside the one-minute confirmation.
func TestDefinitiveParkConfirmationStartsAgainAfterAChange(t *testing.T) {
	const reason = "semantic_or_identity_review"
	before := slices.Repeat([]api.JobDetailV3{heldPark("verify_identity", reason)}, 10)
	revised := heldPark("verify_identity", reason)
	revised.Actions[0].Revision = 2
	reparked := heldPark("verify_identity", reason,
		moveAt(50_000, job.StateNeedsReview, job.StateFetching, "review_accepted"),
		moveAt(51_000, job.StateValidating, job.StateNeedsReview, reason))
	for name, after := range map[string]api.JobDetailV3{
		"new revision": revised,
		// The poll missed the working states between the two parks.
		"parked again": reparked,
		"new event":    heldPark("verify_identity", reason, eventAt(50_000, "browser.surface_closed", nil)),
	} {
		t.Run(name, func(t *testing.T) {
			row := runHeldPark(t, append(slices.Clone(before), after)...)
			if row.Outcome != IdentityReview || row.ElapsedSeconds < 110 || row.ElapsedSeconds >= 180 {
				t.Fatalf("outcome = %q after %ds, want a new one-minute confirmation", row.Outcome, row.ElapsedSeconds)
			}
		})
	}

	ready := detailFor("job_held", job.StateReady, "", job.HumanAction{ID: 7, Kind: "verify_identity", Status: "resolved"})
	working := detailFor("job_held", job.StateFetching, "")
	if row := runHeldPark(t, append(slices.Clone(before), working, ready)...); row.Outcome != AssistedReady {
		t.Fatalf("outcome = %q, want the late completion", row.Outcome)
	}
}
