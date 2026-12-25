// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"strings"
	"testing"

	"papio/internal/config"
)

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
		"link":          {func(c *config.Config) { c.Browser.LibKeyMode = config.LibKeyModeLink }, Pass},
		"api with key":  {func(c *config.Config) { source(c, func(s *config.Source) { s.APIKey = key }) }, Pass},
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
			checkLibKey(cfg, func(name, status, detail, remediation string) {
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
