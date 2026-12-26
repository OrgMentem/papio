// Copyright 2026 OrgMentem. Licensed under MIT.

package notify

import (
	"context"
	"testing"
	"time"

	"papio/internal/config"
)

// swappingSender replaces the router's routing from inside its first send.
type swappingSender struct {
	routerSender
	swap func()
}

func (s *swappingSender) Send(ctx context.Context, message string) {
	s.routerSender.Send(ctx, message)
	if s.swap != nil {
		s.swap()
		s.swap = nil
	}
}

func TestSetRoutingLeavesARunningDrainOnItsOwnRouting(t *testing.T) {
	policy, err := ResolvePolicy(config.Default().Notify)
	if err != nil {
		t.Fatal(err)
	}
	first, second := &swappingSender{}, &routerSender{}
	router := NewRouter(RouterOptions{Ledger: newRouterLedger(), Desktop: first, Policy: policy})
	first.swap = func() { router.SetRouting(Routing{Policy: policy, Desktop: second}) }
	now := time.Now().UTC()
	route := func(key string) {
		t.Helper()
		if err := router.Route(context.Background(), Intent{
			EventKind: "job.ready", Category: CategoryRequestOutcome, Phase: PhaseTerminal,
			AggregateKey: key, WindowStart: now, HappenedAt: now, Message: "done",
		}); err != nil {
			t.Fatal(err)
		}
	}
	route("a")
	route("b")
	if err := router.RunDueAt(context.Background(), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(first.messages) != 2 || len(second.messages) != 0 {
		t.Fatalf("the running drain sent %d by the old routing and %d by the new, want 2 and 0", len(first.messages), len(second.messages))
	}
	route("c")
	if err := router.RunDueAt(context.Background(), now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(first.messages) != 2 || len(second.messages) != 1 {
		t.Fatalf("after the swap: old %d, new %d, want 2 and 1", len(first.messages), len(second.messages))
	}
}
