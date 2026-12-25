// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

// An open-access URL comes from a metadata source, so its host and length are
// data. One that an offer cannot carry made the offer fail self-validation,
// which is transport-fatal: every sync, the one that answers hello included,
// returned an error, and no browser could hold a session while the job waited.
func TestUnframeableOpenAccessURLDoesNotTearDownTheSession(t *testing.T) {
	for _, tc := range []struct{ name, url string }{
		{"underscore host", "https://oa_repository.example.org/paper.pdf"},
		{"host below the grammar minimum", "https://ab/paper.pdf"},
		{"longer than the frame allows", "https://repository.example.org/" + strings.Repeat("a", 4000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			id := park(t, jobs, "wr_unframeable", handoffWork())
			other := park(t, jobs, "wr_other", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"})
			if _, err := jobs.OpenHumanAction(context.Background(), id, handoffActionKind, app.OABrowserHandoffActionDetail(tc.url), job.Access(false, "")); err != nil {
				t.Fatal(err)
			}
			msgs, _ := runSync(t, b, hello())
			if firstOfType(msgs, protocol.MsgHelloAck) == nil {
				t.Fatal("hello was not acknowledged")
			}
			if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != other {
				t.Fatalf("the other paper was not offered: %+v", offer)
			}
			// The paper takes the institutional route, as after any other
			// failed open-access browser route.
			msgs, _ = runSync(t, b)
			offer := firstOfType(msgs, protocol.MsgJobOffer)
			if offer == nil || offer.JobID != id || !strings.HasPrefix(offer.Payload.(*protocol.JobOfferPayload).OpenURL, cfg.Browser.OpenURLBase+"?") {
				t.Fatalf("offer after the unusable open-access URL = %+v, want the institutional route", offer)
			}
		})
	}
}

// The focused and candidate offers carry the same hosts.
func TestUnframeableOpenAccessURLOnTheFocusedPath(t *testing.T) {
	for name, greeting := range map[string]func(*testing.T) json.RawMessage{
		"materialization": materializationHello,
		"legacy":          func(*testing.T) json.RawMessage { return helloAs("0.12.0") },
	} {
		t.Run(name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			ctx := context.Background()
			runSync(t, b, greeting(t))
			id := parkInstitutional(t, jobs, "wr_unframeable_focus", handoffWork(), "")
			explicitMaterializationCandidate(t, jobs, id, "domain-unframeable")
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.OABrowserHandoffActionDetail("https://oa_repository.example.org/paper.pdf"), job.Access(false, "")); err != nil {
				t.Fatal(err)
			}
			if _, _, err := b.FocusHandoffs(ctx, []string{id}); err != nil {
				t.Fatal(err)
			}
			var msgs []*protocol.BrowserMessage
			for range 3 {
				more, _ := runSync(t, b)
				msgs = append(msgs, more...)
			}
			if countType(msgs, protocol.MsgJobOffer)+countType(msgs, protocol.MsgInstitutionalCandidateOffer) == 0 {
				t.Fatalf("paper was never offered on the institutional route: %+v", msgs)
			}
		})
	}
}

// A route with nothing to fall back to is withheld alone.
func TestUnframeableRouteWithoutFallbackIsWithheld(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	b.cfg.Browser.OpenURLBase = "https://ab/resolve"
	park(t, jobs, "wr_no_fallback", handoffWork())
	msgs, _ := runSync(t, b, hello())
	if firstOfType(msgs, protocol.MsgHelloAck) == nil || firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatalf("messages = %+v, want a hello_ack and no offer", msgs)
	}
}

// One poll moves a paper at most one route on: the publisher still comes
// before the library.
func TestUnframeableOpenAccessURLKeepsThePublisherRoute(t *testing.T) {
	b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(c *config.Config) { c.Browser.OpenAthensDomain = "example.edu" })
	ctx := context.Background()
	runSync(t, b, helloAs("0.12.0"))
	id := parkInstitutional(t, jobs, "wr_publisher_next", handoffWork(), "")
	if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.OABrowserHandoffActionDetail("https://oa_repository.example.org/paper.pdf"), job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.FocusHandoffs(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := runSync(t, b)
	more, _ := runSync(t, b)
	offer := firstOfType(append(msgs, more...), protocol.MsgJobOffer)
	if offer == nil || resolverHost(offer.Payload.(*protocol.JobOfferPayload).OpenURL) != app.OpenAthensRedirectorHost {
		t.Fatalf("offer = %+v, want the publisher route", offer)
	}
}

// The library cannot look up a work with no identifier, so its open-access URL
// is all it has. The operator can still open it.
func TestUnframeableOpenAccessURLWithoutIdentifierStaysOpen(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	ctx := context.Background()
	id := park(t, jobs, "wr_title_only", work.Work{Title: "Only a Title"})
	if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.OABrowserHandoffActionDetail("https://oa_repository.example.org/paper.pdf"), job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	runSync(t, b, hello())
	if row, err := jobs.Get(ctx, id); err != nil || row.State != job.StateAwaitingHuman {
		t.Fatalf("job = %+v, %v; want it still awaiting the operator", row, err)
	}
}

// A withheld paper takes no slot, sign-in or reoffer hold from its siblings.
func TestWithheldRouteDoesNotStarveASibling(t *testing.T) {
	for _, focus := range []bool{false, true} {
		t.Run(map[bool]string{false: "automatic", true: "focused"}[focus], func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			ctx := context.Background()
			runSync(t, b, materializationHello(t))
			bad := parkInstitutional(t, jobs, "wr_withheld", handoffWork(), "")
			if _, err := jobs.OpenHumanAction(ctx, bad, handoffActionKind, app.DocumentDeliveryRetrievalHandoffDetail+"\nhttps://ill_portal.example.edu/x", job.Access(false, "")); err != nil {
				t.Fatal(err)
			}
			explicitMaterializationCandidate(t, jobs, bad, "domain-withheld")
			sibling := parkInstitutional(t, jobs, "wr_sibling", work.Work{DOI: "10.1002/example.77", Title: "Sibling Paper"}, "")
			explicitMaterializationCandidate(t, jobs, sibling, "domain-sibling")
			if focus {
				if _, _, err := b.FocusHandoffs(ctx, []string{bad}); err != nil {
					t.Fatal(err)
				}
				b.reofferPending[sibling] = true
			}
			offers := 0
			for range 3 {
				msgs, _ := runSync(t, b)
				for _, msg := range msgs {
					if msg.JobID == bad {
						t.Fatalf("withheld paper was sent %s", msg.Type)
					}
					if msg.JobID == sibling && (msg.Type == protocol.MsgInstitutionalCandidateOffer || msg.Type == protocol.MsgJobOffer) {
						offers++
					}
				}
			}
			if offers == 0 {
				t.Fatal("the sibling was never offered")
			}
		})
	}
}
