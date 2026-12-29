// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"path/filepath"
	"testing"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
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
	client := providerClient(inner, m, "test", p, true)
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
	if err := db.QueryRowContext(ctx, `SELECT sum(requests) FROM provider_requests WHERE source='test'`).Scan(&requests); err != nil || requests != 3 {
		t.Fatalf("physical requests = %d, %v; want written failure, redirect and 429", requests, err)
	}
}
