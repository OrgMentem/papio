// Package sourcegate binds an HTTP client to a source's budget, so that every
// request it makes is reserved and paced like any other call to that source.
//
// It exists because papio reached OpenAlex through two clients and only one of
// them was accounted for. The acquisition resolvers call budget.Acquire at the
// job level, but internal/discovery — used by search, MCP, watch digests and
// the DOI-only enrichment path — held a bare HTTP client and drew on the same
// provider quota invisibly. The budget manager therefore under-reported papio's
// own consumption by an unknown amount, and a durable next_allowed_at gate that
// paused acquisition did not pause discovery at all: it kept calling an API
// that had already said stop.
//
// The gate lives here rather than in internal/budget so that package stays
// free of net/http, and rather than in internal/discovery so it is not specific
// to one caller.
package sourcegate

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
)

// HTTPClient is the subset of an HTTP client this package wraps. It matches
// both *fetch.SecureHTTPClient and *http.Client.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Reserver is the budget manager's reservation call. Taking an interface keeps
// the dependency one-way and makes the failure modes testable without a store.
type Reserver interface {
	Acquire(ctx context.Context, source string, policy config.Source, estimatedCost float64) error
}

// Client reserves against a source budget before every request it forwards.
type Client struct {
	inner    HTTPClient
	reserve  Reserver
	floor    Deferrer
	source   string
	policy   config.Source
	costEach float64
}

// New wraps inner so each request reserves one call against source's budget.
//
// A nil reserver is a programming error, not a supported mode. Returning inner
// unwrapped would leave a provider client that works perfectly and is invisible
// to accounting — the exact defect this package was written to end — so letting
// a wiring mistake reproduce it silently would be self-defeating. Tests that
// genuinely want no reservation pass a no-op Reserver and say so.
func New(reserve Reserver, source string, policy config.Source, costEach float64, inner HTTPClient) (HTTPClient, error) {
	if reserve == nil {
		return nil, fmt.Errorf("sourcegate: %s has no reserver; every provider client must be accounted for", source)
	}
	if inner == nil {
		return nil, fmt.Errorf("sourcegate: %s has no inner client", source)
	}
	floor, _ := reserve.(Deferrer)
	if m, ok := reserve.(*budget.Manager); ok && m.SharedDigest() != "" {
		if secure, ok := inner.(*fetch.SecureHTTPClient); ok {
			// Observe even a response that the secure client rejects (e.g.
			// an oversized 429). Do not apply Retry-After again in Do.
			inner = secure.WithHopObserver(HopObserver(m, source, policy))
			floor = nil
		}
	}
	return &Client{inner: inner, reserve: reserve, floor: floor, source: source, policy: policy, costEach: costEach}, nil
}

// Do reserves, then forwards. A refused reservation is returned unwrapped so
// callers can recognise *budget.ErrDeferred and *budget.ErrExceeded with
// errors.As and report a rate limit as such rather than as a transport fault.
//
// Reserving per HTTP REQUEST rather than per logical call is deliberate: a
// discovery search that resolves a seed DOI first issues two requests, and the
// provider counts two. Accounting for one is the under-reporting this package
// exists to end. The same holds for redirects: when inner follows them itself
// (a redirect-following *fetch.SecureHTTPClient), each redirected hop is a
// further physical request and is reserved before it is sent.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	admit := func(ctx context.Context) error {
		return c.reserve.Acquire(ctx, c.source, c.policy, c.costEach)
	}
	if err := admit(req.Context()); err != nil {
		return nil, err
	}
	var resp *http.Response
	var err error
	if hops, ok := c.inner.(redirectAdmitter); ok {
		resp, err = hops.DoAdmittingRedirects(req, admit)
	} else {
		resp, err = c.inner.Do(req)
	}
	if c.floor != nil && resp != nil {
		observeRetryAfter(req.Context(), c.floor, c.source, c.policy, resp.StatusCode, resp.Header, time.Now())
	}
	return resp, err
}

// redirectAdmitter is an inner client that follows redirects itself and can
// run an admission check before each redirected hop. *fetch.SecureHTTPClient
// implements it; keeping it an interface leaves sourcegate free of net-policy
// code and testable with a fake.
type redirectAdmitter interface {
	DoAdmittingRedirects(req *http.Request, beforeRedirect func(context.Context) error) (*http.Response, error)
}

// Deferrer is the narrow capability NewObserver needs from a budget manager:
// durably push a source/identity's next-allowed-at forward. Kept as an
// interface for the same reason Reserver is one — one-way dependency,
// testable without a store.
type Deferrer interface {
	Defer(ctx context.Context, source string, policy config.Source, until time.Time) error
}

func countSend(m *budget.Manager, source, identity string) func() {
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), quotaDeferTimeout)
		defer cancel()
		if err := m.RecordSend(ctx, source, identity); err != nil {
			log.Printf("papio: %s could not record a physical send: %v", source, err)
		}
	}
}

// HopObserver accounts for physical resolver traffic, even when multiple
// logical operations share a request.
func HopObserver(m *budget.Manager, source string, policy config.Source) fetch.HopObserver {
	sent := countSend(m, source, budget.IdentityFor(policy))
	return func(ctx context.Context) (fetch.Hop, error) {
		day, err := m.ReserveRequest(ctx, source, policy)
		if err != nil {
			return fetch.Hop{}, err
		}
		return fetch.Hop{Sent: sent, Finish: func(possible bool, status int, header http.Header) {
			if !possible {
				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaDeferTimeout)
				defer cancel()
				if err := m.RefundRequest(writeCtx, source, policy, day); err != nil {
					log.Printf("papio: %s could not refund unsent request: %v", source, err)
				}
			} else {
				observeRetryAfter(ctx, m, source, policy, status, header, time.Now())
			}
		}}, nil
	}
}

// Retry-After is an ordinary credential cooldown, not evidence that a daily
// allowance ran out. In particular it must not authorize a credential switch.
func observeRetryAfter(ctx context.Context, floor Deferrer, source string, policy config.Source, status int, header http.Header, now time.Time) {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return
	}
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return
	}
	var until time.Time
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		until = now.Add(time.Duration(min(seconds, uint64(budget.MaxDeferHorizon/time.Second))) * time.Second)
	} else {
		until, _ = http.ParseTime(value)
	}
	if !until.After(now) {
		return
	}
	if local, ok := floor.(interface {
		LatchRetryAfter(string, string, time.Time)
	}); ok {
		local.LatchRetryAfter(source, budget.IdentityFor(policy), until)
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaDeferTimeout)
	defer cancel()
	if err := floor.Defer(writeCtx, source, policy, until); err != nil {
		log.Printf("papio: %s could not record Retry-After: %v", source, err)
	}
}

// Observer wraps an HTTP client and converts a provider's own daily-budget
// headers into a durable "<source>_quota" deferral, so a keyed identity lands
// softly at a floor instead of sprinting into a day-long block. Unlike Client
// it never refuses a request itself — only future ones.
//
// It reads OpenAlex X-RateLimit-* headers on every response. A
// 429 alone cannot distinguish quota exhaustion from a burst. Persist
// Retry-After separately under the bare source, including for discovery.
type Observer struct {
	inner           HTTPClient
	floor           QuotaFloorController
	credit          CreditObserver
	source          string
	keyed           config.Source
	primaryIdentity string
	now             func() time.Time
}

// ErrQuotaLatched refuses a request because the provider reported this
// identity's daily budget nearly spent and the durable floor could not be
// written. It is deliberately its own type rather than a budget error: the
// observer knows nothing about admission ledgers, and the seam between them is
// the narrow Deferrer interface.
type ErrQuotaLatched struct {
	Source   string
	Identity string
	Until    time.Time
}

func (e *ErrQuotaLatched) Error() string {
	return fmt.Sprintf("source %s (%s) quota floor is latched in this process until %s",
		e.Source, e.Identity, e.Until.UTC().Format(time.RFC3339))
}

// quotaFloorDivisor sets the floor at 1/20th (5%) of the reported daily
// budget. The reported quantity is CREDITS, not requests, and the two are
// priced an order of magnitude apart — a singleton entity GET costs 1 while a
// search costs 10 — so the floor leaves ~500 credits of headroom on a
// 10,000-credit day, which is between 50 and 500 requests depending on shape.
// That is what keeps requests already in flight when the gate lands from
// overrunning the budget.
const quotaFloorDivisor = 20

// maxQuotaResetSeconds range-guards X-RateLimit-Reset before it is multiplied
// into a Duration. No daily reset is ever two days out; a negative or absurd
// value is malformed, and converting it either overflows or yields a past
// instant that budget.Defer's clamp does not repair — writing no future gate
// at the exact moment the quota is lowest.
const maxQuotaResetSeconds = 48 * 3600

// quotaDeferTimeout bounds the floor write. It is generous for one local
// SQLite upsert and short enough that a shutdown is not held open by it.
const quotaDeferTimeout = 5 * time.Second

// NewObserver wraps inner so each response's daily-budget headers can defer
// future calls. A nil deferrer or inner client is a wiring error.
func NewObserver(floor QuotaFloorController, credit CreditObserver, source string, keyed config.Source, inner HTTPClient) (*Observer, error) {
	if floor == nil {
		return nil, fmt.Errorf("sourcegate: %s observer has no quota floor controller", source)
	}
	if inner == nil {
		return nil, fmt.Errorf("sourcegate: %s observer has no inner client", source)
	}
	// Canonicalize the credential once, here, because every other layer already
	// does: the OpenAlex resolver trims the configured key before putting it on
	// the wire, and budget.identityFor trims it before deriving the identity. An
	// untrimmed copy here compared an outgoing "key" against a configured
	// " key ", matched neither arm of observe's switch, and silently dropped the
	// low-quota floor — so a configuration the rest of the stack deliberately
	// treats as equivalent defeated the 5% stop entirely.
	keyed.APIKey = trimAPIKey(keyed.APIKey)
	return &Observer{
		inner:           inner,
		floor:           floor,
		credit:          credit,
		source:          source,
		keyed:           keyed,
		primaryIdentity: budget.IdentityFor(keyed),
		now:             time.Now,
	}, nil
}

// Do refuses a request whose identity is latched, forwards otherwise, then
// floor-defers the identity it was served under when the provider reports its
// daily budget nearly spent. Unparseable or self-inconsistent headers are a
// no-op: the observer never fails a request that already succeeded at the
// transport level. A failed Defer cannot fail that request either — it has
// already been served — but it latches this process closed for the identity so
// the NEXT one is refused here, before the wire, rather than being permitted by
// the absence of a record papio failed to write.
func (o *Observer) Do(req *http.Request) (*http.Response, error) {
	served, known := ServedIdentity(req, o.keyed)
	if known {
		if until, latched := o.floor.QuotaLatchedUntil(o.source, budget.IdentityFor(served)); latched {
			return nil, &ErrQuotaLatched{Source: o.source, Identity: poolName(served), Until: until}
		}
	}
	resp, err := o.inner.Do(req)
	hop, _ := req.Context().Value(egressCommitted{}).(*creditHop)
	if known && resp != nil && (hop == nil || !hop.handedOff) {
		o.observe(req.Context(), served, OpenAlexCreditCost(req), resp)
	}
	return resp, err
}

type openAlexRateLimit struct {
	remaining, limit, resetSeconds int
	remOK, limOK, resetOK          bool
	creditsUsed                    int
	creditsUsedOK                  bool
	prepaidUSD                     float64
	prepaidOK                      bool
}

func parseOpenAlexRateLimit(resp *http.Response) openAlexRateLimit {
	var h openAlexRateLimit
	if resp == nil {
		return h
	}
	if remaining, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); err == nil {
		h.remaining, h.remOK = remaining, true
	}
	if limit, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Limit")); err == nil {
		h.limit, h.limOK = limit, true
	}
	if resetSeconds, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Reset")); err == nil {
		h.resetSeconds, h.resetOK = resetSeconds, true
	}
	if used, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Credits-Used")); err == nil {
		h.creditsUsed, h.creditsUsedOK = used, true
	}
	if prepaid, err := strconv.ParseFloat(resp.Header.Get("X-RateLimit-Prepaid-Remaining-USD"), 64); err == nil {
		h.prepaidUSD, h.prepaidOK = prepaid, true
	}
	return h
}

func (o *Observer) observe(ctx context.Context, served config.Source, cost int, resp *http.Response) {
	identity := budget.IdentityFor(served)
	h := parseOpenAlexRateLimit(resp)
	// Close the quota gate before any blocking credit-observation write.
	o.observeQuotaFloor(ctx, served, identity, h)
	observeRetryAfter(ctx, o.floor, o.source, served, resp.StatusCode, resp.Header, o.now())
	o.observeCreditSignals(ctx, identity, cost, h)
}

// observeCreditSignals records fuse inputs from the provider. Permission-reducing
// observations (pricing drift via DriftClose, prepaid draw-down inside
// budget.ObservePrepaidRemaining) run before informational ones (denominator
// capture, credits-used seed) and never share their blocking writes: a slow
// informational write must not hold the deadline of the step that stops
// spending. DriftClose gets its own timeout and latches process-local closure
// before its durable write; informational observations log persistence
// failures and leave egress permission unchanged.
func (o *Observer) observeCreditSignals(parent context.Context, identity string, committed int, h openAlexRateLimit) {
	if o.credit == nil {
		return
	}
	// ADR-0024 §8: the provider reports the cost of this request. When it
	// exceeds the shape cost GuardedClient committed, the pricing schedule
	// drifted and every further request undercharges. Close egress durably
	// until an operator acknowledges a new schedule. Pricing is a property
	// of the operation, so the closure is source-wide, never per identity.
	// This runs first, on its own timeout, so a stalled informational write
	// can neither delay nor starve the permission-reducing step.
	if h.creditsUsedOK && h.creditsUsed >= 0 {
		if h.creditsUsed > committed {
			if closer, ok := o.credit.(interface {
				DriftClose(context.Context, string, string) error
			}); ok {
				reason := fmt.Sprintf("observed credits-used %d exceeds committed shape cost %d", h.creditsUsed, committed)
				ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), quotaDeferTimeout)
				err := closer.DriftClose(ctx, o.source, reason)
				cancel()
				if err != nil {
					log.Printf("papio: %s could not record pricing drift (%s): %v", o.source, reason, err)
				} else {
					log.Printf("papio: %s pricing drift (%s); egress closed until acknowledged", o.source, reason)
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), quotaDeferTimeout)
	defer cancel()
	if h.limOK && h.limit > 0 {
		primary := identity == o.primaryIdentity
		if err := o.credit.ObserveLimit(ctx, o.source, identity, h.limit, primary); err != nil {
			log.Printf("papio: %s could not record observed daily limit (%s pool, limit=%d): %v",
				o.source, poolNameFromIdentity(identity, o.primaryIdentity), h.limit, err)
		}
	}
	if h.creditsUsedOK && h.creditsUsed >= 0 {
		if err := o.credit.ObserveCreditsUsed(ctx, o.source, h.creditsUsed); err != nil {
			log.Printf("papio: %s could not seed credits-used (%d): %v", o.source, h.creditsUsed, err)
		}
	}
	if h.prepaidOK {
		if err := o.credit.ObservePrepaidRemaining(ctx, o.source, h.prepaidUSD); err != nil {
			log.Printf("papio: %s could not record prepaid balance (%.4f USD): %v; sticky closure latch remains if prepaid egress was already closed",
				o.source, h.prepaidUSD, err)
		}
	}
}

func (o *Observer) observeQuotaFloor(parent context.Context, served config.Source, identity string, h openAlexRateLimit) {
	if !h.remOK || !h.limOK || !h.resetOK {
		return
	}
	remaining, limit, resetSeconds := h.remaining, h.limit, h.resetSeconds
	if resetSeconds < 0 || resetSeconds > maxQuotaResetSeconds {
		return
	}
	// A budget must be positive and a balance must lie inside it. Without this
	// a malformed "limit: 0, remaining: 0" response satisfies the floor test
	// against the floor's own 1-credit minimum and gates a healthy identity
	// for a whole reset period.
	if limit <= 0 || remaining < 0 || remaining > limit {
		return
	}
	floor := limit / quotaFloorDivisor
	if floor < 1 {
		floor = 1
	}
	if remaining > floor {
		return
	}
	until := o.now().Add(time.Duration(resetSeconds) * time.Second)
	// Latch FIRST, on the parsed header, before attempting persistence. Latching
	// only after Defer fails leaves a window the width of the write — up to
	// quotaDeferTimeout — in which this process has already been told to stop and
	// keeps sending anyway, and "the durable write and the local state fail
	// together" is too narrow an assumption: a slow write blocks while a healthy
	// one commits. The latch is never cleared on success, because a successful
	// write and the latch say the same thing until the same instant, and the
	// conservative duplicate costs nothing.
	o.floor.LatchQuota(o.source, identity, until)
	// The provider has already spoken, so this write must not inherit the
	// cancellation of the request that carried the news: a shutdown racing a
	// low-quota response would otherwise drop the gate precisely when the
	// budget is lowest.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), quotaDeferTimeout)
	defer cancel()
	if err := o.floor.Defer(ctx, budget.QuotaSourceName(o.source), served, until); err != nil {
		// The durable row is what other processes and later restarts read, so
		// losing it matters — but it is not what makes THIS process stop, and the
		// earlier version of this code made exactly that mistake: it logged and
		// returned, converting a fact the process already possessed back into
		// permission, so a busy or full SQLite turned the safety floor into more
		// wire traffic at the moment the budget was lowest. No retry or
		// settlement machinery: losing availability for one reset period is the
		// safe side of this trade, and spending someone's prepaid balance is not.
		log.Printf("papio: %s quota low (%s pool, remaining=%d/%d) but the floor could not be recorded: %v; %s egress stays closed in this process until %s",
			o.source, poolName(served), remaining, limit, err, o.source, until.Format(time.RFC3339))
		return
	}
	log.Printf("papio: %s quota low (%s pool, remaining=%d/%d); deferred until %s",
		o.source, poolName(served), remaining, limit, until.Format(time.RFC3339))
}

func poolNameFromIdentity(identity, primaryIdentity string) string {
	if identity == primaryIdentity && identity != budget.IdentityFor(config.Source{}) {
		return "keyed"
	}
	if identity == budget.IdentityFor(config.Source{}) {
		return "anonymous"
	}
	return "unknown"
}

func poolName(served config.Source) string {
	if served.APIKey != "" {
		return "keyed"
	}
	return "anonymous"
}
