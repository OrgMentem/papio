// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package sourcegate

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

type fakeQuotaFloor struct {
	*fakeDeferrer
	latches map[string]time.Time
	now     func() time.Time
}

func (f *fakeQuotaFloor) latchKey(source, identity string) string {
	return source + "\x00" + identity
}

func (f *fakeQuotaFloor) LatchQuota(source, identity string, until time.Time) {
	if f.latches == nil {
		f.latches = make(map[string]time.Time)
	}
	f.latches[f.latchKey(source, identity)] = until.UTC()
}

func (f *fakeQuotaFloor) QuotaLatchedUntil(source, identity string) (time.Time, bool) {
	if f.latches == nil {
		return time.Time{}, false
	}
	until, ok := f.latches[f.latchKey(source, identity)]
	now := observerNow
	if f.now != nil {
		now = f.now()
	}
	if !ok || !until.After(now) {
		return time.Time{}, false
	}
	return until, true
}

type deferCall struct {
	source string
	policy config.Source
	until  time.Time
}

type fakeDeferrer struct {
	calls       []deferCall
	err         error
	deferCtxErr error
}

func (f *fakeDeferrer) Defer(ctx context.Context, source string, policy config.Source, until time.Time) error {
	f.deferCtxErr = ctx.Err()
	f.calls = append(f.calls, deferCall{source: source, policy: policy, until: until})
	return f.err
}

type headerClient struct {
	status  int
	headers map[string]string
	calls   int
}

func (c *headerClient) Do(*http.Request) (*http.Response, error) {
	c.calls++
	h := make(http.Header)
	for k, v := range c.headers {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: c.status, Header: h, Body: http.NoBody}, nil
}

var observerNow = time.Date(2026, 8, 15, 3, 0, 0, 0, time.UTC)

func testObserver(t *testing.T, status int, headers map[string]string) (*Observer, *fakeQuotaFloor, *headerClient) {
	t.Helper()
	deferrer := &fakeDeferrer{}
	now := func() time.Time { return observerNow }
	floor := &fakeQuotaFloor{fakeDeferrer: deferrer, now: now}
	inner := &headerClient{status: status, headers: headers}
	observer, err := NewObserver(floor, nil, "openalex", config.Source{Enabled: true, APIKey: "private-key"}, inner)
	if err != nil {
		t.Fatal(err)
	}
	observer.now = now
	floor.now = now
	return observer, floor, inner
}

func observerRequest(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Request{Method: http.MethodGet, URL: parsed}
}

func TestObserverDefersAtFloor(t *testing.T) {
	observer, floor, inner := testObserver(t, http.StatusOK, map[string]string{
		"X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "400", "X-RateLimit-Reset": "3600",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want the request forwarded", inner.calls)
	}
	if len(floor.calls) != 1 {
		t.Fatalf("Defer calls = %#v, want exactly one floor deferral", floor.calls)
	}
	got := floor.calls[0]
	if got.source != "openalex_quota" {
		t.Fatalf("source = %q, want openalex_quota: only the header signal writes that row", got.source)
	}
	if got.policy.APIKey != "private-key" {
		t.Fatalf("policy = %+v, want the keyed identity the request was served under", got.policy)
	}
	if want := observerNow.Add(time.Hour); !got.until.Equal(want) {
		t.Fatalf("until = %v, want the reported reset %v", got.until, want)
	}
}

func TestObserverIgnoresHealthyRemaining(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
		"X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "9000", "X-RateLimit-Reset": "3600",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 0 {
		t.Fatalf("Defer calls = %#v, want none with the budget healthy", floor.calls)
	}
}

// The floor is 1/20th of the reported budget, but never below one credit: a
// small limit (floor 0 by integer division) must still gate when one credit
// remains, and must not gate while two do.
func TestObserverFloorBoundaryAndMinimumClamp(t *testing.T) {
	for _, test := range []struct {
		name      string
		limit     string
		remaining string
		gated     bool
	}{
		{name: "at the 5% floor", limit: "10000", remaining: "500", gated: true},
		{name: "just above the 5% floor", limit: "10000", remaining: "501", gated: false},
		{name: "clamped floor of one, one left", limit: "10", remaining: "1", gated: true},
		{name: "clamped floor of one, two left", limit: "10", remaining: "2", gated: false},
		{name: "integer division truncates to zero, one left", limit: "19", remaining: "1", gated: true},
		{name: "integer division truncates to zero, two left", limit: "19", remaining: "2", gated: false},
		{name: "exactly one credit of floor, one left", limit: "20", remaining: "1", gated: true},
		{name: "exactly one credit of floor, two left", limit: "20", remaining: "2", gated: false},
		{name: "nothing left of a tiny budget", limit: "1", remaining: "0", gated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
				"X-RateLimit-Limit": test.limit, "X-RateLimit-Remaining": test.remaining, "X-RateLimit-Reset": "3600",
			})
			if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
				t.Fatal(err)
			}
			_, latched := floor.QuotaLatchedUntil("openalex", budget.IdentityFor(config.Source{Enabled: true, APIKey: "private-key"}))
			if test.gated {
				if len(floor.calls) != 1 || !latched {
					t.Fatalf("Defer calls = %#v, latched = %v, want one deferral and a latch", floor.calls, latched)
				}
				return
			}
			if len(floor.calls) != 0 || latched {
				t.Fatalf("Defer calls = %#v, latched = %v, want no gate above the floor", floor.calls, latched)
			}
		})
	}
}

// A 429 alone is ambiguous: OpenAlex answers both an exhausted daily budget and
// a burst past its per-second ceiling that way. Only the daily-budget headers
// may trigger the quota floor.
func TestObserverDefersRateCeiling429WithoutQuotaFallback(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusTooManyRequests, map[string]string{
		"Retry-After": "120", "X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "9000", "X-RateLimit-Reset": "3600",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 1 || floor.calls[0].source != "openalex" || !floor.calls[0].until.Equal(observerNow.Add(120*time.Second)) {
		t.Fatalf("Defer calls = %#v, want ordinary cooldown only", floor.calls)
	}
}

func TestSharedRetryAfterSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *budget.Manager {
		s, err := store.Open(t.Context(), storetest.DataDir(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		m, err := budget.Open(t.Context(), s, dir, budget.WithNow(func() time.Time { return observerNow }))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	m := open()
	policy := config.Source{Enabled: true, APIKey: "test-key"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, value := range map[string]string{
		"seconds": "120", "date": observerNow.Add(2 * time.Hour).Format(http.TimeFormat),
		"overflow": "18446744073709551615", "invalid": "-1", "past": observerNow.Add(-time.Hour).Format(http.TimeFormat),
	} {
		observeRetryAfter(ctx, m, name, policy, 503, http.Header{"Retry-After": {value}}, observerNow)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := open()
	for name, wait := range map[string]time.Duration{
		"seconds": 120 * time.Second, "date": 2 * time.Hour, "overflow": budget.MaxDeferHorizon, "invalid": 0, "past": 0,
	} {
		_, err := restarted.AcquireAny(t.Context(), name, []config.Source{policy, {Enabled: true}}, 0)
		if wait == 0 && err == nil {
			continue
		}
		var deferred *budget.ErrDeferred
		if !errors.As(err, &deferred) || deferred.Quota || !deferred.Until.Equal(observerNow.Add(wait)) {
			t.Errorf("%s: got %v, want ordinary cooldown %s", name, err, wait)
		}
	}
}

func TestObserverLowRemaining429(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusTooManyRequests, map[string]string{
		"Retry-After": "120", "X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "3", "X-RateLimit-Reset": "7200",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 2 || floor.calls[0].source != budget.QuotaSourceName("openalex") || floor.calls[1].source != "openalex" {
		t.Fatalf("Defer calls = %#v, want quota and ordinary cooldown separately", floor.calls)
	}
	if want := observerNow.Add(2 * time.Hour); !floor.calls[0].until.Equal(want) {
		t.Fatalf("until = %v, want the reported reset %v, never Retry-After", floor.calls[0].until, want)
	}
}

func TestObserverAnonymousIdentity(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
		"X-RateLimit-Limit": "1000", "X-RateLimit-Remaining": "10", "X-RateLimit-Reset": "600",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?mailto=reader@example.org")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 1 {
		t.Fatalf("Defer calls = %#v, want one", floor.calls)
	}
	if floor.calls[0].policy.APIKey != "" {
		t.Fatalf("policy = %+v, want the anonymous identity: the request carried no api_key", floor.calls[0].policy)
	}
}

func TestObserverMissingRemainingDoesNotGate(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
		"X-RateLimit-Limit": "100000", "X-RateLimit-Reset": "3600",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 0 {
		t.Fatalf("Defer calls = %#v, want none without a remaining balance", floor.calls)
	}
	if len(floor.latches) != 0 {
		t.Fatalf("quota latches = %#v, want none without a remaining balance", floor.latches)
	}
}

func TestObserverRejectsMalformedReset(t *testing.T) {
	for _, reset := range []string{"-5", "10000000", "soon"} {
		t.Run(reset, func(t *testing.T) {
			observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
				"X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "1", "X-RateLimit-Reset": reset,
			})
			if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
				t.Fatal(err)
			}
			if len(floor.calls) != 0 {
				t.Fatalf("Defer calls = %#v, want none: a malformed reset cannot write an honest gate", floor.calls)
			}
		})
	}
}

// The provider has already spoken by the time the floor is written, so a
// request context cancelled by a racing shutdown must not discard the only
// durable record that this identity has to stop.
func TestObserverFloorSurvivesRequestCancellation(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
		"X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "12", "X-RateLimit-Reset": "3600",
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := observerRequest(t, "https://api.openalex.org/works?api_key=private-key").WithContext(ctx)
	if err := doAndClose(observer, req); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 1 {
		t.Fatalf("Defer calls = %#v, want the floor recorded despite the cancelled request", floor.calls)
	}
	if err := floor.deferCtxErr; err != nil {
		t.Fatalf("Defer context error = %v, want a live context detached from the request", err)
	}
}

// A request bearing some third credential was served under an identity this
// observer cannot name. Attributing it to the configured key would gate the
// wrong pool, which is worse than gating none.
func TestObserverIgnoresUnknownCredential(t *testing.T) {
	observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
		"X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "12", "X-RateLimit-Reset": "3600",
	})
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=someone-elses-key")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 0 {
		t.Fatalf("Defer calls = %#v, want none for an unrecognised credential", floor.calls)
	}
}

// A budget must be positive and a balance must lie inside it, or the floor's
// own one-credit minimum gates a healthy identity on a malformed response.
func TestObserverRejectsSelfInconsistentBudget(t *testing.T) {
	for _, test := range []struct {
		name      string
		limit     string
		remaining string
	}{
		{name: "zero limit", limit: "0", remaining: "0"},
		{name: "negative limit", limit: "-1", remaining: "0"},
		{name: "negative remaining", limit: "10000", remaining: "-5"},
		{name: "remaining exceeds limit", limit: "10", remaining: "99"},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer, floor, _ := testObserver(t, http.StatusOK, map[string]string{
				"X-RateLimit-Limit": test.limit, "X-RateLimit-Remaining": test.remaining, "X-RateLimit-Reset": "3600",
			})
			if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
				t.Fatal(err)
			}
			if len(floor.calls) != 0 {
				t.Fatalf("Defer calls = %#v, want none: the reported budget is not self-consistent", floor.calls)
			}
		})
	}
}

// The resolver trims the configured key before putting it on the wire and
// budget.identityFor trims it before deriving the identity, so a configured
// " key " must not read as a credential this observer cannot name. It used to:
// the untrimmed comparison matched neither arm and silently dropped the floor.
func TestObserverCanonicalizesTheConfiguredCredential(t *testing.T) {
	deferrer := &fakeDeferrer{}
	inner := &headerClient{status: http.StatusOK, headers: map[string]string{
		"X-RateLimit-Limit": "10000", "X-RateLimit-Remaining": "12", "X-RateLimit-Reset": "3600",
	}}
	observer, err := NewObserver(&fakeQuotaFloor{fakeDeferrer: deferrer}, nil, "openalex", config.Source{Enabled: true, APIKey: "  private-key\t"}, inner)
	if err != nil {
		t.Fatal(err)
	}
	observer.now = func() time.Time { return observerNow }
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if len(deferrer.calls) != 1 {
		t.Fatalf("Defer calls = %#v, want the floor recorded for the trimmed credential", deferrer.calls)
	}
	if got := deferrer.calls[0].policy.APIKey; got != "private-key" {
		t.Fatalf("floor identity key = %q, want the canonical %q", got, "private-key")
	}
}

// A failed floor write must not hand back permission. The provider has already
// said this identity is nearly spent; losing the durable record is a reason to
// stop, not a reason to keep sending.
func TestFailedFloorWriteLatchesEgressClosed(t *testing.T) {
	headers := map[string]string{
		"X-RateLimit-Remaining": "100",
		"X-RateLimit-Limit":     "10000",
		"X-RateLimit-Reset":     "3600",
	}
	observer, floor, inner := testObserver(t, 200, headers)
	floor.err = errors.New("database is locked")

	// The response that carried the news is served: it already happened.
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatalf("first call = %v, want the already-served response", err)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want 1", inner.calls)
	}

	// The next one is refused here, before the wire.
	resp, err := observer.Do(observerRequest(t, "https://api.openalex.org/works?api_key=private-key"))
	if resp != nil {
		_ = resp.Body.Close()
	}
	var latched *ErrQuotaLatched
	if !errors.As(err, &latched) {
		t.Fatalf("second call = %v, want *ErrQuotaLatched", err)
	}
	if want := observerNow.Add(time.Hour); !latched.Until.Equal(want) {
		t.Fatalf("latched until %s, want the provider's own reset %s", latched.Until, want)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want no second request", inner.calls)
	}
}

// The two pools are separately budgeted, so a keyed latch must not close the
// keyless tier that the fallback path exists to reach.
func TestLatchIsPerIdentity(t *testing.T) {
	headers := map[string]string{
		"X-RateLimit-Remaining": "100",
		"X-RateLimit-Limit":     "10000",
		"X-RateLimit-Reset":     "3600",
	}
	observer, floor, inner := testObserver(t, 200, headers)
	floor.err = errors.New("disk full")
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works")); err != nil {
		t.Fatalf("keyless call = %v, want it unaffected by the keyed latch", err)
	}
	if inner.calls != 2 {
		t.Fatalf("inner calls = %d, want the keyless request forwarded", inner.calls)
	}
}

// A latch expires at the provider's reset, not at process exit: a stale past
// instant read as "still latched" would close egress forever.
func TestLatchExpiresAtReset(t *testing.T) {
	headers := map[string]string{
		"X-RateLimit-Remaining": "100",
		"X-RateLimit-Limit":     "10000",
		"X-RateLimit-Reset":     "3600",
	}
	observer, floor, inner := testObserver(t, 200, headers)
	floor.err = errors.New("database is locked")
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	observer.now = func() time.Time { return observerNow.Add(2 * time.Hour) }
	floor.now = observer.now
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatalf("post-reset call = %v, want the latch expired", err)
	}
	if inner.calls != 2 {
		t.Fatalf("inner calls = %d, want the post-reset request forwarded", inner.calls)
	}
}

// An unnameable third credential is neither latched nor governed by a latch:
// the observer refuses to attribute it, and attributing it either way is wrong.
func TestLatchIgnoresUnnameableCredential(t *testing.T) {
	headers := map[string]string{
		"X-RateLimit-Remaining": "100",
		"X-RateLimit-Limit":     "10000",
		"X-RateLimit-Reset":     "3600",
	}
	observer, floor, inner := testObserver(t, 200, headers)
	floor.err = errors.New("database is locked")
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=someone-elses")); err != nil {
		t.Fatalf("third-credential call = %v, want no latch applied to an identity we cannot name", err)
	}
	if inner.calls != 2 {
		t.Fatalf("inner calls = %d, want the unnameable request forwarded", inner.calls)
	}
}

// The latch must not be conditional on the write FAILING. A successful durable
// write and a slow one are indistinguishable to the caller that arrives during
// it, so the process-local stop is set from the parsed header. Here Defer
// succeeds, and the next request is still refused before the wire.
func TestFloorLatchesOnTheParsedHeaderNotOnAFailedWrite(t *testing.T) {
	headers := map[string]string{
		"X-RateLimit-Remaining": "100",
		"X-RateLimit-Limit":     "10000",
		"X-RateLimit-Reset":     "3600",
	}
	observer, floor, inner := testObserver(t, 200, headers)
	if err := doAndClose(observer, observerRequest(t, "https://api.openalex.org/works?api_key=private-key")); err != nil {
		t.Fatal(err)
	}
	if len(floor.calls) != 1 {
		t.Fatalf("Defer calls = %d, want the durable floor written too", len(floor.calls))
	}
	resp, err := observer.Do(observerRequest(t, "https://api.openalex.org/works?api_key=private-key"))
	if resp != nil {
		_ = resp.Body.Close()
	}
	var latched *ErrQuotaLatched
	if !errors.As(err, &latched) {
		t.Fatalf("second call = %v, want *ErrQuotaLatched even though the write succeeded", err)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want no second request", inner.calls)
	}
}
