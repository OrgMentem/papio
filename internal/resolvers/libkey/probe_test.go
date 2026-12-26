// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package libkey

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func TestMatchLibraries(t *testing.T) {
	libs := []Library{
		{1, "Example East", "https://east.example.ac.uk"},
		{2, "Éxample-West", "http://library.example.edu/catalog"},
		{3, "Example West Annex", "https://annex.example.ac.uk"},
	}
	for _, tc := range []struct {
		name, home string
		want       []Library
	}{
		{"example  WEST", "example.ac.uk", libs[1:2]},
		{"example", "https://login.EXAMPLE.edu/", libs[1:2]},
		{"", "example.ac.uk", []Library{libs[0], libs[2]}},
		{"example", "https://example.edu.evil.test", libs},
		{"", "", nil},
		{"", "ac.uk", nil},
	} {
		if got := MatchLibraries(libs, tc.name, tc.home); !slices.Equal(got, tc.want) {
			t.Errorf("%q/%q: got %v, want %v", tc.name, tc.home, got, tc.want)
		}
	}
}

func TestLibKeyDirectorySharedCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.URL.Path != "/libraries" || req.URL.Query().Get("filter[libkey_subscription_status]") != "active" || req.URL.Query().Has("access_token") || req.Header.Get("Authorization") != "Bearer partner-secret" {
			t.Error("unexpected library list request")
		}
		fmt.Fprint(w, `{"data":[{"id":4,"name":"Example","homepageUrl":"https://library.example.edu/catalog?private=value","imageUrl":"sensitive"},{"id":9,"name":"partner-secret"},{"id":10,"name":"bad\u001b[31m"}]}`)
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.DataDir = storetest.DataDir(t)
	cfg.Fetch.AllowHTTPLoopback = true
	policy := config.Source{Enabled: true, APIKey: "partner-secret", BaseURLForDev: srv.URL}
	libs, err := Libraries(t.Context(), cfg, policy)
	if err != nil || len(libs) != 1 || libs[0].Homepage != "https://library.example.edu" {
		t.Fatalf("directory = %v, %v", libs, err)
	}
	db, err := store.Open(t.Context(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager := budget.New(db)
	check := func(id int64, want Outcome, name string) {
		t.Helper()
		got, library := Probe(t.Context(), cfg, manager, policy, config.Institution{LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: id})
		if got != want || library != name {
			t.Fatalf("got %q, %q", got, library)
		}
	}
	check(4, OutcomeResolved, "Example")
	check(9, OutcomeNotFound, "")
	snap, err := manager.Snapshot(t.Context(), config.SourceLibKey, policy)
	if err != nil || snap.RequestsInWindow != 1 || calls.Load() != 1 {
		t.Fatalf("budget = %+v, %v; requests = %d", snap, err, calls.Load())
	}
	files, err := filepath.Glob(filepath.Join(cfg.DataDir, "libkey-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("cache: %v, %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil || strings.Contains(string(data), "partner-secret") || strings.Contains(string(data), "sensitive") || strings.Contains(string(data), "private") {
		t.Fatal("unsafe cache")
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(files[0], old, old); err != nil {
		t.Fatal(err)
	}
	check(4, OutcomeResolved, "Example")
	if calls.Load() != 2 {
		t.Fatal("did not refresh expired directory")
	}
}

func TestLibKeyProbeIsolation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Header.Get("Cookie") != "" || req.URL.RawQuery != "" {
			t.Error("unexpected cookie or query")
		}
		switch req.URL.Path {
		case "/libraries/4/" + probeDOI:
			if req.Header.Get("Authorization") != "" {
				t.Error("link carries a credential")
			}
			http.Redirect(w, req, "/trap", http.StatusFound)
		case "/libraries/4/articles/doi/" + probeDOI:
			switch req.Header.Get("Authorization") {
			case "Bearer individual-secret":
				fmt.Fprintf(w, `{"data":{"doi":%q,"fullTextFile":"https://example.test/trap"}}`, probeDOI)
			case "Bearer replacement":
				w.WriteHeader(http.StatusUnauthorized)
			case "Bearer limited":
				w.Header().Set("Retry-After", "3600")
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				t.Error("wrong credential")
			}
		default:
			t.Error("followed a redirect or sent an unexpected request")
		}
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Fetch.AllowHTTPLoopback = true
	policy := config.Source{Enabled: true, APIKey: "partner-secret", BaseURLForDev: srv.URL}
	budgets := new(fakeBudgets)
	check := func(mode, key string, want Outcome) {
		t.Helper()
		inst := config.Institution{LibKeyMode: mode, LibKeyLibraryID: 4, LibKeyAPIKey: key}
		got, name := Probe(t.Context(), cfg, budgets, policy, inst)
		if got != want || name != "" {
			t.Fatalf("got %q, %q, want %q", got, name, want)
		}
	}
	for range 2 {
		check("link", "individual-secret", OutcomeResolved)
		check("api", "individual-secret", OutcomeResolved)
	}
	check("api", "replacement", OutcomeCredentialRejected)
	check("api", "limited", OutcomeRateLimited)
	if calls.Load() != 4 || len(budgets.acquired) != 4 || budgets.acquired[0] != "libkey anonymous" || len(budgets.deferred) != 1 {
		t.Fatalf("requests: %d, budget: %+v", calls.Load(), budgets)
	}
}
