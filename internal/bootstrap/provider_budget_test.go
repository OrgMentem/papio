// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/sourcegate"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

type syntheticProvider struct{}

func (syntheticProvider) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
}

func (syntheticProvider) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case "/start":
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/limit"}}, Body: http.NoBody}, nil
	case "/limit":
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"3600"}}, Body: http.NoBody}, nil
	case "/written":
		httptrace.ContextClientTrace(r.Context()).WroteRequest(httptrace.WroteRequestInfo{})
	}
	return nil, errors.New("transport failure")
}

type providerRoundTrip func(*http.Request) (*http.Response, error)

func (rt providerRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	return rt(r)
}

type lateProviderBody struct {
	closed chan struct{}
}

func (b lateProviderBody) Read(p []byte) (int, error) { return http.NoBody.Read(p) }
func (b lateProviderBody) Close() error {
	close(b.closed)
	return nil
}

func TestProviderBudgetLateResponseRetainsDebitAndCooldown(t *testing.T) {
	for _, source := range []string{config.SourceOpenAlex, config.SourceUnpaywall, config.SourceArXiv} {
		t.Run(source, func(t *testing.T) {
			ctx := t.Context()
			s, err := store.Open(ctx, storetest.DataDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			dir := t.TempDir()
			m, err := budget.Open(ctx, s, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			db, err := sql.Open("sqlite", store.FileDSN(filepath.Join(dir, "provider-budget.db"), "mode=ro"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			checkCounters := func(want int) {
				t.Helper()
				var reserved, sent int
				if err := db.QueryRowContext(ctx, `SELECT sum(reservations), sum(sent) FROM provider_traffic WHERE source=?`, source).Scan(&reserved, &sent); err != nil || reserved != 1 || sent != want {
					t.Errorf("reservations=%d, sent=%d, %v; want 1, %d", reserved, sent, err, want)
				}
			}
			beforeWrite := make(chan struct{})
			release := make(chan struct{})
			afterWrite := make(chan struct{})
			respond := make(chan struct{})
			body := lateProviderBody{closed: make(chan struct{})}
			rt := providerRoundTrip(func(r *http.Request) (*http.Response, error) {
				trace := httptrace.ContextClientTrace(r.Context())
				trace.GotConn(httptrace.GotConnInfo{})
				close(beforeWrite)
				<-release
				trace.WroteRequest(httptrace.WroteRequestInfo{})
				close(afterWrite)
				<-respond
				return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"120"}}, Body: body}, nil
			})
			inner, err := fetch.NewSecureHTTPClientNoRedirect(fetch.DefaultPolicy(), syntheticProvider{}, rt)
			if err != nil {
				t.Fatal(err)
			}
			p := config.Source{Enabled: true}
			var client sourcegate.HTTPClient
			switch source {
			case config.SourceOpenAlex:
				client, err = sourcegate.WrapOpenAlex(m, m, source, p, inner)
			case config.SourceArXiv:
				client, err = sourcegate.New(m, source, p, 0, inner)
			default:
				client = providerClient(inner, m, source, p)
			}
			if err != nil {
				t.Fatal(err)
			}
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			req, err := http.NewRequestWithContext(callCtx, "GET", "https://provider.test/works", nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				done <- err
			}()
			select {
			case <-beforeWrite:
			case err := <-done:
				t.Fatalf("request did not reach transport: %v", err)
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Error("caller received success after cancellation")
				}
			case <-time.After(time.Second):
				close(release)
				close(respond)
				t.Fatal("transport held the cancelled caller")
			}
			checkCounters(0) // A reservation and a connection are not a send.
			close(release)
			<-afterWrite
			checkCounters(1) // A write counts before a response arrives.
			close(respond)
			select {
			case <-body.closed:
			case <-time.After(time.Second):
				t.Fatal("late response body not closed")
			}
			var deferred *budget.ErrDeferred
			if err := m.Acquire(ctx, source, p, 0); !errors.As(err, &deferred) || deferred.Quota {
				t.Fatalf("lost late Retry-After: %v", err)
			}
			if source == config.SourceOpenAlex {
				status, err := m.CreditStatus(ctx, source)
				if err != nil || status.Committed != 1 {
					t.Fatalf("late write incorrectly refunded: %+v, %v", status, err)
				}
			}
			checkCounters(1) // The response must not count the same send again.
		})
	}
}

func TestProviderBudgetRefusesUnrecordableHops(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := budget.Open(ctx, s, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var calls atomic.Int32
	inner, err := fetch.NewSecureHTTPClient(fetch.DefaultPolicy(), syntheticProvider{}, providerRoundTrip(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := config.Source{Enabled: true}
	client := providerClient(inner, m, "test", p)
	if err := m.Defer(ctx, "test", p, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"cooldown", "closed ledger"} {
		if reason == "closed ledger" {
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "https://provider.test/data", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil || calls.Load() != 0 {
			t.Fatalf("%s: sent %d requests, error %v", reason, calls.Load(), err)
		}
	}
}

func TestProviderBudgetLostCounterWriteMarksTheWindow(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := budget.Open(ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	path := filepath.Join(dir, "provider-budget.db")
	db, err := sql.Open("sqlite", store.FileDSN(path, "mode=rw"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Allow admission, but fail the write made after the transport sends.
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_send BEFORE UPDATE OF sent ON provider_traffic
		BEGIN SELECT RAISE(ABORT, 'lost send'); END`); err != nil {
		t.Fatal(err)
	}
	inner, err := fetch.NewSecureHTTPClient(fetch.DefaultPolicy(), syntheticProvider{}, syntheticProvider{})
	if err != nil {
		t.Fatal(err)
	}
	client := providerClient(inner, m, "test", config.Source{Enabled: true})
	for i := range 2 {
		req, err := http.NewRequestWithContext(ctx, "GET", "https://provider.test/written", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatal("expected a transport error after the write")
		}
		marker, err := os.Stat(path + ".send-failures")
		if err != nil || marker.Size() != 1 {
			t.Fatalf("send %d: failure marker %v, %v", i, marker, err)
		}
		var sent int
		if err := db.QueryRowContext(ctx, `SELECT sent FROM provider_traffic WHERE source='test'`).Scan(&sent); err != nil || sent != i {
			t.Fatalf("send %d: recorded %d, %v", i, sent, err)
		}
		if i == 0 {
			if _, err := db.ExecContext(ctx, `DROP TRIGGER fail_send`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestProviderBudgetCountsOnlyPhysicalHops(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	m, err := budget.Open(ctx, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	inner, err := fetch.NewSecureHTTPClient(fetch.DefaultPolicy(), syntheticProvider{}, syntheticProvider{})
	if err != nil {
		t.Fatal(err)
	}
	p := config.Source{Enabled: true}
	client := providerClient(inner, m, "test", p)
	for _, path := range []string{"/dial", "/written", "/start"} {
		req, err := http.NewRequestWithContext(ctx, "GET", "https://provider.test"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if (path == "/start") != (err == nil) {
			t.Fatalf("%s: %v", path, err)
		}
	}
	var deferred *budget.ErrDeferred
	if err := m.Acquire(ctx, "test", p, 0); !errors.As(err, &deferred) {
		t.Fatalf("429 did not close admission: %v", err)
	}
	db, err := sql.Open("sqlite", store.FileDSN(filepath.Join(dir, "provider-budget.db"), "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests int
	if err := db.QueryRowContext(ctx, `SELECT sum(sent) FROM provider_traffic WHERE source='test'`).Scan(&requests); err != nil || requests != 3 {
		t.Fatalf("physical requests = %d, %v; want written failure, redirect and 429", requests, err)
	}
}
