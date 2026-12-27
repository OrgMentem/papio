// Copyright 2026 OrgMentem. Licensed under MIT.

package notify

import "context"

// Routing is the replaceable part of a Router: the policy and the channels
// built from one configuration.
type Routing struct {
	Policy  Policy
	Desktop Sender
	Webhook Sender
}

// SetRouting replaces the policy and channels together. A Route, drain or test
// already running finishes under the routing it started with. Rows already
// queued are judged by the new policy when they fall due, but keep the due
// time they were stored with.
func (r *Router) SetRouting(next Routing) {
	if r == nil {
		return
	}
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	r.policy, r.desktop, r.webhook = next.Policy, next.Desktop, next.Webhook
	r.eventSync = eventSync{}
	r.eventSync.err = r.configureEvents(context.Background())
}

// pinned returns a router that shares every dependency and keeps the current
// routing, so one operation never mixes two configurations.
func (r *Router) pinned() *Router {
	if r == nil {
		return nil
	}
	r.presenceMu.RLock()
	presence := r.presence
	r.presenceMu.RUnlock()
	r.routingMu.RLock()
	defer r.routingMu.RUnlock()
	return &Router{
		ledger: r.ledger, desktop: r.desktop, webhook: r.webhook, policy: r.policy,
		presence: presence, activity: r.activity, now: r.now, revalidate: r.revalidate,
	}
}
