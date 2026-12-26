// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package libkey

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/work"
)

const (
	defaultBaseURL  = "https://public-api.thirdiron.com/public/v1"
	maxResponseBody = int64(1 << 20)
	lookupTimeout   = 15 * time.Second
	// resolutionTTL bounds how long a route with a Third Iron article id is
	// trusted. The ids change, so a route is never kept across a restart.
	resolutionTTL = 24 * time.Hour
	// failureHold keeps one pass, which asks at several points, from repeating
	// a failed request.
	failureHold = 10 * time.Minute
	// defaultRateLimitWait applies to a 429 without a usable Retry-After.
	defaultRateLimitWait = time.Minute
	maxRateLimitWait     = 24 * time.Hour
	maxCacheEntries      = 2000
)

// Outcome classifies one lookup. Every outcome except OutcomeResolved means
// "continue with the profile's OpenURL" (ADR-0016 Decision 6).
type Outcome string

const (
	OutcomeOff                Outcome = "off"                 // this profile does not use the lookup
	OutcomeNoIdentifier       Outcome = "no_identifier"       // no DOI or PMID to look up
	OutcomeNoKey              Outcome = "no_key"              // the declared key did not resolve
	OutcomeResolved           Outcome = "resolved"            // Third Iron described the work
	OutcomeNotFound           Outcome = "not_found"           // Third Iron does not know the work
	OutcomeCredentialRejected Outcome = "credential_rejected" // 401 or 403; latched for this key
	OutcomeRateLimited        Outcome = "rate_limited"        // 429, or papio's own source budget
	OutcomeUnavailable        Outcome = "unavailable"         // timeout, 5xx or another refusal
	OutcomeInvalidResponse    Outcome = "invalid_response"    // not an article record for this work
)

// Lookup is one answer about a work at one institution profile.
type Lookup struct {
	Outcome    Outcome
	Resolution InstitutionResolution
	// Fresh reports that this call asked Third Iron, rather than reusing an
	// answer, so a caller can record each request once.
	Fresh bool
}

// HTTPClient sends the lookup. Production passes a client that never follows a
// redirect. The credential belongs only on the original request.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Budgets paces the source per credential.
type Budgets interface {
	Acquire(context.Context, string, config.Source, float64) error
	Defer(context.Context, string, config.Source, time.Time) error
}

// Credentials supplies the resolved profile and source policy.
type Credentials interface {
	SourcePolicy(string) config.Source
	InstitutionFor(string) (config.Institution, bool)
}

// Options configures a Router.
type Options struct {
	Client      HTTPClient
	Budgets     Budgets
	Credentials Credentials
	Now         func() time.Time
}

// Router answers lookups for every configured institution profile. It is safe
// for concurrent use.
type Router struct {
	client      HTTPClient
	budgets     Budgets
	credentials Credentials
	now         func() time.Time

	mu       sync.Mutex
	entries  map[string]entry
	rejected map[string]bool // 401: credential; 403: credential and library
	pending  map[string]*flight
}

type flight struct {
	done   chan struct{}
	result Lookup
}

type entry struct {
	lookup  Lookup
	expires time.Time
}

// NewRouter constructs a router with injected dependencies.
func NewRouter(opts Options) *Router {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Router{
		client: opts.Client, budgets: opts.Budgets, credentials: opts.Credentials, now: now,
		entries: map[string]entry{}, rejected: map[string]bool{}, pending: map[string]*flight{},
	}
}

// identifier is the one identifier a lookup sends.
func identifier(w work.Work) (kind, value string, ok bool) {
	if doi, err := work.NormalizeDOI(w.DOI); err == nil {
		// A dot segment would be resolved to a different DOI by the server.
		if work.HasDotSegment(doi) {
			return "", "", false
		}
		return "doi", doi, true
	}
	if pmid, err := work.NormalizePMID(w.PMID); err == nil {
		return "pmid", pmid, true
	}
	return "", "", false
}

func profileKey(profile string) string {
	if profile == "" {
		return "default"
	}
	return profile
}

// selection is everything one lookup needs, or the outcome that rules it out.
func (r *Router) selection(profile string, w work.Work) (inst config.Institution, policy config.Source, key string, outcome Outcome) {
	inst, ok := r.credentials.InstitutionFor(profile)
	policy = r.credentials.SourcePolicy(config.SourceLibKey)
	if !ok || inst.LibKeyMode != config.LibKeyModeAPI || inst.LibKeyLibraryID <= 0 || !policy.Enabled {
		return inst, policy, "", OutcomeOff
	}
	kind, value, ok := identifier(w)
	if !ok {
		return inst, policy, "", OutcomeNoIdentifier
	}
	// The budget and the refusal latch are keyed by the credential in use.
	policy.APIKey = config.LibKeyKeyFor(inst, policy)
	if policy.APIKey == "" {
		return inst, policy, "", OutcomeNoKey
	}
	key = profileKey(profile) + "\x00" + libraryScope(inst, policy) + "\x00" + kind + "\x00" + value
	if kind == "doi" && w.PMID != "" {
		// Do not share an unchecked DOI hit with a request naming both IDs.
		pmid, _ := work.NormalizePMID(w.PMID)
		key += "\x00" + pmid
	}
	return inst, policy, key, ""
}

func libraryScope(inst config.Institution, policy config.Source) string {
	return budget.IdentityFor(policy) + ":" + strconv.FormatInt(inst.LibKeyLibraryID, 10)
}

// Cached returns the current answer without any request.
func (r *Router) Cached(profile string, w work.Work) (Lookup, bool) {
	if r == nil {
		return Lookup{}, false
	}
	_, _, key, outcome := r.selection(profile, w)
	if outcome != "" {
		return Lookup{Outcome: outcome}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cachedLocked(key)
}

func (r *Router) cachedLocked(key string) (Lookup, bool) {
	found, ok := r.entries[key]
	if !ok || !r.now().Before(found.expires) {
		return Lookup{}, false
	}
	return found.lookup, true
}

// Resolve answers from memory or asks Third Iron once. It never fails the job:
// every problem is an Outcome that sends the caller to the OpenURL route.
func (r *Router) Resolve(ctx context.Context, profile string, w work.Work) Lookup {
	if r == nil {
		return Lookup{Outcome: OutcomeOff}
	}
	inst, policy, key, outcome := r.selection(profile, w)
	if outcome != "" {
		return Lookup{Outcome: outcome}
	}
	r.mu.Lock()
	if found, ok := r.cachedLocked(key); ok {
		r.mu.Unlock()
		return found
	}
	if r.refusedLocked(inst, policy) {
		r.mu.Unlock()
		return Lookup{Outcome: OutcomeCredentialRejected}
	}
	if f := r.pending[key]; f != nil {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return Lookup{Outcome: OutcomeUnavailable}
		case <-f.done:
			return f.result
		}
	}
	f := &flight{done: make(chan struct{})}
	r.pending[key] = f
	r.mu.Unlock()

	result := r.resolve(ctx, inst, policy, w, key)
	r.mu.Lock()
	delete(r.pending, key)
	f.result = result
	f.result.Fresh = false
	close(f.done)
	r.mu.Unlock()
	return result
}

func (r *Router) refusedLocked(inst config.Institution, policy config.Source) bool {
	return r.rejected[budget.IdentityFor(policy)] || r.rejected[libraryScope(inst, policy)]
}

func (r *Router) resolve(ctx context.Context, inst config.Institution, policy config.Source, w work.Work, key string) Lookup {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	if err := r.budgets.Acquire(ctx, config.SourceLibKey, policy, 0); err != nil {
		var deferred *budget.ErrDeferred
		var exceeded *budget.ErrExceeded
		if errors.As(err, &deferred) || errors.As(err, &exceeded) {
			return Lookup{Outcome: OutcomeRateLimited}
		}
		return Lookup{Outcome: OutcomeUnavailable}
	}
	// Another lookup may have discovered a refusal while this one waited.
	r.mu.Lock()
	refused := r.refusedLocked(inst, policy)
	r.mu.Unlock()
	if refused {
		return Lookup{Outcome: OutcomeCredentialRejected}
	}
	lookup := r.request(ctx, inst, policy, w)
	lookup.Fresh = true
	hold := resolutionTTL
	switch lookup.Outcome {
	case OutcomeResolved, OutcomeNotFound:
	case OutcomeRateLimited, OutcomeCredentialRejected:
		return lookup // the source budget or refusal latch holds the next request
	default:
		if errors.Is(ctx.Err(), context.Canceled) {
			return lookup // a daemon stop says nothing about Third Iron
		}
		hold = failureHold
	}
	r.store(key, lookup, hold)
	return lookup
}

func (r *Router) store(key string, lookup Lookup, hold time.Duration) {
	lookup.Fresh = false
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= maxCacheEntries {
		oldest := ""
		for candidate, e := range r.entries {
			if !now.Before(e.expires) {
				delete(r.entries, candidate)
			} else if oldest == "" || e.expires.Before(r.entries[oldest].expires) {
				oldest = candidate
			}
		}
		if len(r.entries) >= maxCacheEntries {
			delete(r.entries, oldest)
		}
	}
	r.entries[key] = entry{lookup: lookup, expires: now.Add(hold)}
}

// request performs one HTTP request. Never expose transport errors or bodies.
func (r *Router) request(ctx context.Context, inst config.Institution, policy config.Source, w work.Work) Lookup {
	endpoint, ok := lookupURL(policy.BaseURLForDev, inst.LibKeyLibraryID, w)
	if !ok {
		return Lookup{Outcome: OutcomeNoIdentifier}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Lookup{Outcome: OutcomeUnavailable}
	}
	req.Header.Set("Accept", "application/json")
	// Third Iron Public API Overview: use the header rather than a URL secret.
	req.Header.Set("Authorization", "Bearer "+policy.APIKey)
	resp, err := r.client.Do(req)
	if err != nil || resp == nil || resp.Body == nil {
		return Lookup{Outcome: OutcomeUnavailable}
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound:
		return Lookup{Outcome: OutcomeNotFound}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		scope := budget.IdentityFor(policy)
		if resp.StatusCode == http.StatusForbidden {
			// insufficient_scope can name one library on a valid universal key.
			scope = libraryScope(inst, policy)
		}
		r.mu.Lock()
		r.rejected[scope] = true
		r.mu.Unlock()
		return Lookup{Outcome: OutcomeCredentialRejected}
	case resp.StatusCode == http.StatusTooManyRequests:
		until := r.now().Add(rateLimitWait(resp.Header.Get("Retry-After"), r.now()))
		// A failed write leaves the ordinary pacing in force.
		_ = r.budgets.Defer(context.WithoutCancel(ctx), config.SourceLibKey, policy, until)
		return Lookup{Outcome: OutcomeRateLimited}
	default:
		return Lookup{Outcome: OutcomeUnavailable}
	}
	res, err := decode(resp.Body, maxResponseBody, w, inst, policy.APIKey)
	if err != nil {
		return Lookup{Outcome: OutcomeInvalidResponse}
	}
	return Lookup{Outcome: OutcomeResolved, Resolution: res}
}

func lookupURL(base string, library int64, w work.Work) (string, bool) {
	kind, value, ok := identifier(w)
	if !ok {
		return "", false
	}
	if base == "" {
		base = defaultBaseURL
	}
	return fmt.Sprintf("%s/libraries/%d/articles/%s/%s",
		strings.TrimRight(base, "/"), library, kind, url.PathEscape(value)), true
}

func rateLimitWait(header string, now time.Time) time.Duration {
	wait := defaultRateLimitWait
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseInt(header, 10, 64); err == nil && seconds > 0 {
		wait = maxRateLimitWait
		if seconds < int64(maxRateLimitWait/time.Second) {
			wait = time.Duration(seconds) * time.Second
		}
	} else if at, err := http.ParseTime(header); err == nil && at.After(now) {
		wait = min(at.Sub(now), maxRateLimitWait)
	}
	return wait
}
