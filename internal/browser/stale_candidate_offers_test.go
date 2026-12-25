// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"fmt"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

// Candidate offers belong to the browser they were sent to. When that browser
// leaves and an older extension without materialization connects, the offers
// must not fill its transport budget: nothing it does could ever free them.
func TestCandidateOffersOfADepartedBrowserDoNotBlockTheNext(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	ctx := context.Background()
	runSyncAs(t, b, sessA, materializationHello(t))
	var ids []string
	for i := range maxOutstandingOffers {
		w := work.Work{DOI: fmt.Sprintf("10.1002/example.%d", 100+i), Title: "An Institutional Paper"}
		id := parkInstitutional(t, jobs, fmt.Sprintf("wr_departed_%d", i), w, "")
		explicitMaterializationCandidate(t, jobs, id, fmt.Sprintf("domain-%d", i))
		ids = append(ids, id)
	}
	if _, _, err := b.FocusHandoffs(ctx, ids); err != nil {
		t.Fatal(err)
	}
	runSyncAs(t, b, sessA)
	if len(b.materializationOffered) != maxOutstandingOffers {
		t.Fatalf("candidate offers = %d, want the whole budget %d", len(b.materializationOffered), maxOutstandingOffers)
	}
	if _, err := b.Sync(ctx, sessA, true, nil); err != nil {
		t.Fatal(err)
	}
	msgs, _ := runSyncAs(t, b, sessB, helloAs("0.12.0"))
	more, _ := runSyncAs(t, b, sessB)
	if got := countType(append(msgs, more...), protocol.MsgJobOffer); got != maxOutstandingOffers {
		t.Fatalf("next browser got %d offers, want %d", got, maxOutstandingOffers)
	}
}

// The departed browser may still hold the offered job, so a cancel recorded
// while no browser was connected goes to the next one.
func TestCancelOfACandidateOfferSurvivesAReconnect(t *testing.T) {
	for _, next := range []string{"capable", "without materialization"} {
		t.Run(next, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			ctx := context.Background()
			runSyncAs(t, b, sessA, materializationHello(t))
			id := parkInstitutional(t, jobs, "wr_cancelled", handoffWork(), "")
			explicitMaterializationCandidate(t, jobs, id, "domain-cancelled")
			if _, _, err := b.FocusHandoffs(ctx, []string{id}); err != nil {
				t.Fatal(err)
			}
			if msgs, _ := runSyncAs(t, b, sessA); countType(msgs, protocol.MsgInstitutionalCandidateOffer) != 1 {
				t.Fatalf("no candidate offer: %+v", msgs)
			}
			if _, err := b.Sync(ctx, sessA, true, nil); err != nil {
				t.Fatal(err)
			}
			if err := jobs.Cancel(ctx, id, job.TerminalReasonBrowserCancelled); err != nil {
				t.Fatal(err)
			}
			greeting := materializationHello(t)
			if next != "capable" {
				greeting = helloAs("0.12.0")
			}
			msgs, _ := runSyncAs(t, b, sessB, greeting)
			more, _ := runSyncAs(t, b, sessB)
			if got := countType(append(msgs, more...), protocol.MsgCancel); got != 1 {
				t.Fatalf("cancel frames = %d, want 1", got)
			}
		})
	}
}
