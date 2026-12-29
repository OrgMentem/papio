// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package sourcegate

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
)

// CreditCost classifies a request shape's conservative credit debit. OpenAlex
// supplies OpenAlexCreditCost; pure-rate sources can use UnitCreditCost so the
// fuse vocabulary never leaks into their wiring.
type CreditCost func(req *http.Request) int

// UnitCreditCost charges one unit per request for sources whose provider limit
// is a rate rather than a depletable credit balance.
func UnitCreditCost(*http.Request) int { return 1 }

// OpenAlexCreditCost maps OpenAlex works lookups to provider credits: singleton
// entity GET = 1, any search query = 10. A filter carrying a `.search:` clause
// (title.search, abstract.search, default.search, …) is a search even without
// a `search=` parameter: the provider prices the enricher's
// `filter=title.search:` shape at 10 (x-ratelimit-credits-used, measured live).
func OpenAlexCreditCost(req *http.Request) int {
	if req == nil || req.URL == nil {
		return 1
	}
	if req.URL.Query().Get("search") != "" {
		return 10
	}
	for _, clause := range strings.Split(req.URL.Query().Get("filter"), ",") {
		if strings.Contains(clause, ".search:") {
			return 10
		}
	}
	return 1
}

// EgressAuthority is the narrow budget capability the guarded client needs at
// the wire.
type EgressAuthority interface {
	CommitEgress(ctx context.Context, req budget.EgressRequest) error
}

// EgressRefunder is the optional capability to credit back a commit whose
// request never reached the provider. Implemented by budget.Manager.
type EgressRefunder interface {
	RefundEgress(ctx context.Context, req budget.EgressRequest) error
}

// QuotaFloorController records durable quota floors and the process-local latch
// shared with CommitEgress.
type QuotaFloorController interface {
	Deferrer
	LatchQuota(source, identity string, until time.Time)
	QuotaLatchedUntil(source, identity string) (time.Time, bool)
}

// CreditObserver records provider-reported fuse inputs from response headers.
// Implemented by budget.Manager; kept narrow so Observer stays one-way on budget.
type CreditObserver interface {
	ObserveLimit(ctx context.Context, source, identity string, limit int, primary bool) error
	ObserveCreditsUsed(ctx context.Context, source string, used int) error
	ObservePrepaidRemaining(ctx context.Context, source string, remainingUSD float64) error
}

type egressCommitted struct{}

// A secure client may return at its header deadline while the transport is
// still writing. Only the transport can then decide whether a refund is due.
type creditHop struct {
	served    config.Source
	credits   int
	sent      func()
	refund    func()
	handedOff bool
}

func creditObserver(observer *Observer) fetch.HopObserver {
	return func(ctx context.Context) (fetch.Hop, error) {
		hop, _ := ctx.Value(egressCommitted{}).(*creditHop)
		if hop == nil || hop.handedOff {
			return fetch.Hop{}, ErrUncommittedEgress
		}
		// Runs synchronously before the transport starts. Only the completion
		// below may refund this commit or observe its response from now on.
		hop.handedOff = true
		return fetch.Hop{Sent: hop.sent, Finish: func(possible bool, status int, header http.Header) {
			if !possible {
				hop.refund()
			} else if observer != nil && status != 0 {
				observer.observe(ctx, hop.served, hop.credits, &http.Response{StatusCode: status, Header: header})
			}
		}}, nil
	}
}

// ErrUncommittedEgress means a physical OpenAlex request reached the transport
// without a successful CommitEgress on this stack.
var ErrUncommittedEgress = errors.New("sourcegate: HTTP egress without credit commit")

// GuardedClient commits egress authority, then performs exactly one inner Do.
// It never follows redirects, retries, or blocks after a successful commit.
type GuardedClient struct {
	inner     HTTPClient
	authority EgressAuthority
	source    string
	keyed     config.Source
	credits   CreditCost
}

// NewGuarded wraps inner so each request commits at the wire before one
// physical call. A nil authority or inner client is a wiring error.
func NewGuarded(authority EgressAuthority, source string, keyed config.Source, credits CreditCost, inner HTTPClient) (*GuardedClient, error) {
	if authority == nil {
		return nil, fmt.Errorf("sourcegate: %s guarded client has no egress authority", source)
	}
	if inner == nil {
		return nil, fmt.Errorf("sourcegate: %s guarded client has no inner client", source)
	}
	if credits == nil {
		credits = UnitCreditCost
	}
	keyed.APIKey = trimAPIKey(keyed.APIKey)
	if secure, ok := inner.(*fetch.SecureHTTPClient); ok {
		inner = secure.WithHopObserver(creditObserver(nil))
	}
	return &GuardedClient{inner: inner, authority: authority, source: source, keyed: keyed, credits: credits}, nil
}

// MustGuarded panics on a wiring error. Every caller is a test constructing a
// guarded client from literals it controls, where a wiring error is a bug in the
// test rather than a condition to handle.
func MustGuarded(authority EgressAuthority, source string, keyed config.Source, credits CreditCost, inner HTTPClient) *GuardedClient {
	g, err := NewGuarded(authority, source, keyed, credits, inner)
	if err != nil {
		panic(err)
	}
	return g
}

// Do derives identity from the outgoing request, commits egress, then forwards
// once. No blocking wait may follow a nil commit error.
func (g *GuardedClient) Do(req *http.Request) (*http.Response, error) {
	served, known := ServedIdentity(req, g.keyed)
	if !known {
		return nil, fmt.Errorf("sourcegate: %s request bears an unknown credential", g.source)
	}
	identity := budget.IdentityFor(served)
	credits := g.credits(req)
	if credits < 1 {
		credits = 1
	}
	egress := budget.EgressRequest{
		Source:   g.source,
		Identity: identity,
		Credits:  credits,
		JobID:    budget.JobIDFrom(req.Context()),
		Receipt:  &budget.EgressReceipt{},
	}
	if err := g.authority.CommitEgress(req.Context(), egress); err != nil {
		return nil, err
	}
	// A transport failure with no response and no request write (dial, DNS,
	// TLS handshake) reached nothing: the provider counted no credits, so the
	// commit is credited back. Any write, even a failed one, stays charged.
	parent := req.Context()
	hop := &creditHop{served: served, credits: credits}
	if m, ok := g.authority.(*budget.Manager); ok && m.SharedDigest() != "" {
		hop.sent = countSend(m, g.source, identity)
	}
	hop.refund = func() {
		if refunder, ok := g.authority.(EgressRefunder); ok {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), quotaDeferTimeout)
			defer cancel()
			if err := refunder.RefundEgress(ctx, egress); err != nil {
				log.Printf("papio: %s could not refund unsent credit request: %v", g.source, err)
			}
		}
	}
	var wrote, sent atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		wrote.Store(true)
		if info.Err == nil {
			sent.Store(true)
		}
	}}
	ctx := context.WithValue(httptrace.WithClientTrace(parent, trace), egressCommitted{}, hop)
	resp, err := g.inner.Do(req.WithContext(ctx))
	if !hop.handedOff {
		if err != nil && resp == nil && !wrote.Load() {
			hop.refund()
		} else if hop.sent != nil && (resp != nil || sent.Load()) {
			hop.sent()
		}
	}
	return resp, err
}

// RequireEgressCommit is the innermost tripwire on an OpenAlex stack. It fails
// loudly when a request would reach the transport without a prior commit.
type RequireEgressCommit struct {
	inner HTTPClient
}

// NewRequireEgressCommit wraps inner with an egress-commit tripwire.
func NewRequireEgressCommit(inner HTTPClient) (*RequireEgressCommit, error) {
	if inner == nil {
		return nil, errors.New("sourcegate: egress commit guard has no inner client")
	}
	return &RequireEgressCommit{inner: inner}, nil
}

// Do refuses requests that did not pass through GuardedClient.Do.
func (c *RequireEgressCommit) Do(req *http.Request) (*http.Response, error) {
	if req == nil || req.Context().Value(egressCommitted{}) == nil {
		return nil, ErrUncommittedEgress
	}
	return c.inner.Do(req)
}

// PacingClient paces OpenAlex discovery through the budget before the guarded
// stack commits it. It carries the configured policy unchanged so admission
// uses the identity the wire actually sends: discovery always presents the
// configured key (it has no anonymous fallback), and the same keyed identity
// is enforced again at the wire by CommitEgress. Stripping the key here
// admitted keyed discovery under the anonymous identity, so an anonymous gate
// refused keyed requests for up to a day while the key stayed healthy.
type PacingClient struct {
	inner    HTTPClient
	reserve  Reserver
	source   string
	pacing   config.Source
	costEach float64
}

// NewPacingOnly wraps inner with pacing from policy's rate/burst, keeping the
// policy's API key so admission identity matches the outgoing request.
func NewPacingOnly(reserve Reserver, source string, policy config.Source, costEach float64, inner HTTPClient) (*PacingClient, error) {
	if reserve == nil {
		return nil, fmt.Errorf("sourcegate: %s pacing client has no reserver", source)
	}
	if inner == nil {
		return nil, fmt.Errorf("sourcegate: %s pacing client has no inner client", source)
	}
	return &PacingClient{inner: inner, reserve: reserve, source: source, pacing: policy, costEach: costEach}, nil
}

// Do paces, then forwards without re-reserving per identity.
func (c *PacingClient) Do(req *http.Request) (*http.Response, error) {
	if err := c.reserve.Acquire(req.Context(), c.source, c.pacing, c.costEach); err != nil {
		return nil, err
	}
	return c.inner.Do(req)
}

// WrapOpenAlex builds the production OpenAlex HTTP stack:
// GuardedClient → Observer → RequireEgressCommit → inner transport.
//
// OpenAlex discovery deliberately does NOT use sourcegate.Client: its
// construction-time policy would race the wire-derived identity that
// GuardedClient commits. Token-bucket pacing for discovery is applied outside
// this helper via NewPacingOnly. resolverEntries injects the returned client
// without a second Client wrapper for the same reason.
func WrapOpenAlex(authority EgressAuthority, floor QuotaFloorController, source string, keyed config.Source, inner HTTPClient) (HTTPClient, error) {
	tripwire, err := NewRequireEgressCommit(inner)
	if err != nil {
		return nil, err
	}
	var credit CreditObserver
	if c, ok := authority.(CreditObserver); ok {
		credit = c
	}
	observer, err := NewObserver(floor, credit, source, keyed, tripwire)
	if err != nil {
		return nil, err
	}
	if secure, ok := inner.(*fetch.SecureHTTPClient); ok {
		tripwire.inner = secure.WithHopObserver(creditObserver(observer))
	}
	return NewGuarded(authority, source, keyed, OpenAlexCreditCost, observer)
}
