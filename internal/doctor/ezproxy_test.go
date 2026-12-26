// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"strings"
	"testing"

	"papio/internal/config"
)

func TestEZproxyDoctorPrecedence(t *testing.T) {
	cfg := config.Default()
	cfg.Browser.OpenURLBase = "https://resolver.example.edu"
	cfg.Browser.EZproxyPrefix = "https://private.example.edu/login?qurl="
	cfg.Browser.Resolvers = map[string]config.Institution{"alternate": {OpenURLBase: cfg.Browser.OpenURLBase, EZproxyPrefix: cfg.Browser.EZproxyPrefix, OpenAthensDomain: "example.edu"}}
	checks := map[string]string{}
	checkEZproxy(cfg, func(name, status, detail, fix string) {
		if strings.Contains(detail+fix, "private.example.edu") {
			t.Fatal("doctor printed the proxy host")
		}
		if name == "ezproxy:alternate" && !strings.Contains(fix, "openathens_domain") {
			t.Fatal("no remedy for unused proxy")
		}
		checks[name] = status
	})
	if checks["ezproxy"] != Pass || checks["ezproxy:alternate"] != Warn {
		t.Fatal(checks)
	}
}
