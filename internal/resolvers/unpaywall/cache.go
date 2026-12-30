// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package unpaywall

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Retain only public metadata, never a caller's context, venue sink,
// candidate slices or PDF bytes.
const (
	maxRecords   = 64
	missTTL      = time.Minute
	metadataTTL  = time.Hour
	validatorTTL = 24 * time.Hour
)

type lookupCache struct {
	sync.Mutex
	records map[string]*entry
	pending map[string]*flight
}

type entry struct {
	Record    *response     `json:"record"` // nil for a clean 404
	ETag      string        `json:"etag,omitempty"`
	Stored    int64         `json:"stored_ns"`
	TTL       time.Duration `json:"ttl_ns"`
	shareable bool
}

func (e *entry) fresh() bool {
	age := time.Since(time.Unix(0, e.Stored))
	return age >= 0 && age < e.TTL
}

func (e *entry) reusable() bool {
	if e == nil || !e.shareable {
		return false
	}
	age := time.Since(time.Unix(0, e.Stored))
	return age >= 0 && (age < e.TTL || (e.ETag != "" && age < validatorTTL))
}

func newEntry(record *response, h http.Header, prior *entry) *entry {
	e := &entry{Record: record}
	for _, name := range []string{"Vary", "Set-Cookie", "Retry-After", "WWW-Authenticate", "Cf-Mitigated", "Pragma"} {
		if len(h.Values(name)) != 0 {
			return e
		}
	}
	ttl, ok := recordTTL(record)
	if !ok {
		return e
	}
	// A 304 without freshness directives must not extend a shorter lifetime.
	if prior != nil {
		ttl = min(ttl, prior.TTL)
	}
	now := time.Now()
	ttl, ok = freshness(h, now, ttl)
	if !ok {
		return e
	}
	e.shareable = true
	e.Stored = now.UnixNano()
	e.TTL = ttl
	if record != nil {
		if tag := h.Get("ETag"); len(h.Values("ETag")) == 1 && validTag(tag) {
			e.ETag = tag
		} else if prior != nil && len(h.Values("ETag")) == 0 {
			e.ETag = prior.ETag
		}
	}
	return e
}

// Handle only simple public responses. A source can shorten our local
// lifetime, never extend it. Unknown cache rules disable reuse.
func freshness(h http.Header, now time.Time, ttl time.Duration) (time.Duration, bool) {
	hasMaxAge := false
	for _, line := range h.Values("Cache-Control") {
		for directive := range strings.SplitSeq(line, ",") {
			name, value, _ := strings.Cut(directive, "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "public":
			case "max-age":
				seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32)
				if err != nil || hasMaxAge {
					return 0, false
				}
				hasMaxAge = true
				ttl = min(ttl, time.Duration(seconds)*time.Second)
			default:
				return 0, false
			}
		}
	}
	var age time.Duration
	if values := h.Values("Age"); len(values) > 0 {
		seconds, err := strconv.ParseUint(values[0], 10, 32)
		if err != nil || len(values) != 1 {
			return 0, false
		}
		age = time.Duration(seconds) * time.Second
	}
	date := now
	if values := h.Values("Date"); len(values) > 0 {
		parsed, err := http.ParseTime(values[0])
		if err != nil || len(values) != 1 {
			return 0, false
		}
		date = parsed
		age = max(age, now.Sub(date))
	}
	if values := h.Values("Expires"); len(values) > 0 {
		expiry, err := http.ParseTime(values[0])
		if err != nil || len(values) != 1 || !expiry.After(date) || !expiry.After(now) {
			return 0, false
		}
		ttl = min(ttl, expiry.Sub(date))
	}
	return max(0, ttl-age), true
}

func validTag(tag string) bool {
	tag = strings.TrimPrefix(tag, "W/")
	if len(tag) < 2 || len(tag) > 512 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for _, c := range tag[1 : len(tag)-1] {
		if c < '!' || c > '~' || c == '"' {
			return false
		}
	}
	return true
}

// Never retain potential signed links, including in unused alternatives.
// A PDF link always needs an origin check, even in a recent representation.
func recordTTL(record *response) (time.Duration, bool) {
	if record == nil {
		return missTTL, true
	}
	if record.IsOA == nil || strings.ContainsAny(record.DOI, "?#") || !publicURL(record.DOIURL) {
		return 0, false
	}
	ttl := metadataTTL
	check := func(loc *location) bool {
		if loc.URLForPDF != "" || strings.HasSuffix(strings.ToLower(loc.URL), ".pdf") ||
			strings.HasSuffix(strings.ToLower(loc.URLForLandingPage), ".pdf") {
			ttl = 0
		}
		return publicURL(loc.URLForPDF) && publicURL(loc.URLForLandingPage) && publicURL(loc.URL)
	}
	if record.BestOALocation != nil && !check(record.BestOALocation) {
		return 0, false
	}
	for i := range record.OALocations {
		if !check(&record.OALocations[i]) {
			return 0, false
		}
	}
	return ttl, true
}

func publicURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

type flight struct {
	done      chan struct{}
	record    *response
	err       error
	cancelled bool
	private   bool
}

func (r *Resolver) lookup(ctx context.Context, doi string) (*response, error) {
	c := &r.lookups
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.Lock()
		prior := c.records[doi]
		if prior != nil && prior.fresh() {
			c.Unlock()
			return prior.Record, nil
		}
		if f := c.pending[doi]; f != nil {
			c.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-f.done:
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				// A cancelled owner must not cancel an independent caller.
				if f.cancelled {
					continue
				}
				if f.private {
					// A no-store or varying response belongs to the owner
					// alone. Do not queue all waiters behind one another.
					e, err := r.fetch(ctx, doi, nil)
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if e == nil {
						return nil, err
					}
					return e.Record, err
				}
				return f.record, f.err
			}
		}
		if c.pending == nil {
			c.pending = make(map[string]*flight)
			c.records = make(map[string]*entry)
		}
		f := &flight{done: make(chan struct{})}
		c.pending[doi] = f
		c.Unlock()

		e, err := r.cachedFetch(ctx, doi, prior)
		c.Lock()
		delete(c.pending, doi)
		delete(c.records, doi)
		f.err = err
		f.cancelled = ctx.Err() != nil
		if f.cancelled {
			f.err = ctx.Err()
		} else if e != nil {
			f.record = e.Record
			f.private = !e.shareable
			if e.reusable() {
				if len(c.records) >= maxRecords {
					for key := range c.records {
						delete(c.records, key)
						break
					}
				}
				c.records[doi] = e
			}
		}
		close(f.done)
		c.Unlock()
		return f.record, f.err
	}
}
