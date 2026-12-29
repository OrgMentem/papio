// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package unpaywall

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Only public Unpaywall metadata, scoped to one configured resolver. Never
// retain a caller's context, venue sink, candidate slices or PDF bytes.
const (
	maxRecords = 64
	missTTL    = time.Minute
)

type lookupCache struct {
	sync.Mutex
	records map[string]*entry
	pending map[string]*flight
}

type entry struct {
	record    *response
	etag      string
	until     time.Time
	shareable bool
}

func newEntry(record *response, h http.Header, validator string) *entry {
	e := &entry{record: record}
	// Do not implement a general HTTP cache. Leave explicit freshness rules,
	// private responses and varying representations to the transport.
	if h.Get("Vary") != "" {
		return e
	}
	explicit := h.Get("Expires") != "" || h.Get("Age") != ""
	for _, line := range h.Values("Cache-Control") {
		for directive := range strings.SplitSeq(line, ",") {
			name, _, _ := strings.Cut(directive, "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "private", "no-store", "no-cache":
				return e
			case "public":
			default:
				explicit = true
			}
		}
	}
	// Concurrent callers can share one public response without retaining
	// it for future lookups under freshness rules we do not implement.
	e.shareable = true
	if explicit {
		return e
	}
	if record == nil {
		e.until = time.Now().Add(missTTL)
	} else {
		// Even a recent PDF link may have expired. Always revalidate it.
		e.etag = h.Get("ETag")
		if e.etag == "" {
			e.etag = validator
		}
		tag := strings.TrimPrefix(e.etag, "W/")
		if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' || strings.ContainsAny(tag[1:len(tag)-1], "\"\r\n") {
			e.etag = ""
		}
	}
	return e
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
		if prior != nil && time.Now().Before(prior.until) {
			c.Unlock()
			return prior.record, nil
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
					return e.record, err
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

		e, err := r.fetch(ctx, doi, prior)
		c.Lock()
		delete(c.pending, doi)
		delete(c.records, doi)
		f.err = err
		f.cancelled = ctx.Err() != nil
		if f.cancelled {
			f.err = ctx.Err()
		} else if e != nil {
			f.record = e.record
			f.private = !e.shareable
			if e.etag != "" || !e.until.IsZero() {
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
