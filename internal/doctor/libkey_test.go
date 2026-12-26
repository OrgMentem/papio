// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func TestLibKeyDoctorIntegration(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = storetest.DataDir(t)
	cfg.Fetch.AllowHTTPLoopback = true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/libraries":
			fmt.Fprint(w, `{"data":[{"id":8,"name":"Example"}]}`)
		case "/libraries/8/10.1038/nature12373":
			http.Redirect(w, r, "/trap", http.StatusFound)
		case "/libraries/9/articles/doi/10.1038/nature12373":
			http.Error(w, "profile-secret", http.StatusForbidden)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	cfg.Sources[config.SourceLibKey] = config.Source{Enabled: true, APIKey: "partner-secret", BaseURLForDev: server.URL}
	cfg.Browser.OpenURLBase = "https://resolver.example.edu"
	cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = "api", 8
	cfg.Browser.Resolvers = map[string]config.Institution{
		"keyless": {LibKeyMode: "link", LibKeyLibraryID: 8},
		"profile": {LibKeyMode: "api", LibKeyLibraryID: 9, LibKeyAPIKey: "profile-secret"},
		"unknown": {LibKeyMode: "api", LibKeyLibraryID: 10},
	}
	db, err := store.Open(t.Context(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checks := map[string]Check{}
	checkLibKey(t.Context(), cfg, budget.New(db), func(name, status, detail, remediation string) {
		if strings.Contains(detail+remediation, "secret") {
			t.Error("doctor exposed a key")
		}
		checks[name] = Check{Status: status, Detail: detail}
	})
	for name, want := range map[string]Check{
		"libkey":         {Status: Pass, Detail: "Example"},
		"libkey:keyless": {Status: Warn, Detail: "cannot verify library identity"},
		"libkey:profile": {Status: Fail, Detail: "rejected"},
		"libkey:unknown": {Status: Fail, Detail: "not in the active library list"},
	} {
		if got := checks[name]; got.Status != want.Status || !strings.Contains(got.Detail, want.Detail) {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
}

func TestLibKeyChecks(t *testing.T) {
	const key = "synthetic-secret-key"
	base := func() config.Config {
		cfg := config.Default()
		cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
		cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 1234
		return cfg
	}
	source := func(cfg *config.Config, edit func(*config.Source)) {
		s := cfg.Sources[config.SourceLibKey]
		edit(&s)
		cfg.Sources[config.SourceLibKey] = s
	}
	for name, test := range map[string]struct {
		edit func(*config.Config)
		want string // empty: no check at all
	}{
		"off":           {func(c *config.Config) { c.Browser.LibKeyMode, c.Browser.LibKeyLibraryID = "", 0 }, ""},
		"link":          {func(c *config.Config) { c.Browser.LibKeyMode = config.LibKeyModeLink }, Warn},
		"api with key":  {func(c *config.Config) { source(c, func(s *config.Source) { s.APIKey = key }) }, Skip},
		"invalid mode":  {func(c *config.Config) { c.Browser.LibKeyMode = "other" }, Fail},
		"api no key":    {func(*config.Config) {}, Fail},
		"unchecked ref": {func(c *config.Config) { source(c, func(s *config.Source) { s.CredentialRef = "env:LIBKEY" }) }, Skip},
		"source off":    {func(c *config.Config) { source(c, func(s *config.Source) { s.APIKey, s.Enabled = key, false }) }, Warn},
		"no library":    {func(c *config.Config) { c.Browser.LibKeyLibraryID = 0 }, Fail},
		"key in a URL": {func(c *config.Config) {
			c.Browser.LibKeyAPIKey = key
			c.Browser.OpenURLBase += "?k=" + key
		}, Fail},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base()
			test.edit(&cfg)
			var got []Check
			checkLibKey(t.Context(), cfg, nil, func(name, status, detail, remediation string) {
				got = append(got, Check{Name: name, Status: status, Detail: detail, Remediation: remediation})
			})
			if test.want == "" {
				if len(got) != 0 {
					t.Fatalf("checks = %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || got[0].Name != "libkey" || got[0].Status != test.want {
				t.Fatalf("checks = %+v, want %s", got, test.want)
			}
			if strings.Contains(got[0].Detail+got[0].Remediation, key) {
				t.Fatal("the check prints the key")
			}
		})
	}
}
