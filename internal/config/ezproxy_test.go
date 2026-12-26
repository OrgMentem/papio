// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestEZproxyPrefixLoadsPerProfileAndIsNotInherited(t *testing.T) {
	cfg, err := loadConfigText(t, `access_mode = "conservative"
[browser]
openurl_base_url = "https://resolver.example.edu/openurl"
ezproxy_prefix = "https://ezproxy.example.edu/login?url="

[browser.resolvers.institute]
openurl_base_url = "https://resolver.example-institute.edu/openurl"
ezproxy_prefix = "https://login.proxy.example-institute.edu:2443/login?qurl="

[browser.resolvers.plain]
openurl_base_url = "https://plain.example.edu/openurl"
`)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"":          "https://ezproxy.example.edu/login?url=",
		"institute": "https://login.proxy.example-institute.edu:2443/login?qurl=",
		"plain":     "",
	} {
		inst, _ := cfg.InstitutionFor(name)
		if inst.EZproxyPrefix != want {
			t.Errorf("profile %q prefix = %q, want %q", name, inst.EZproxyPrefix, want)
		}
		if got := inst.HasInstitutionalLoginRoute(); got != (want != "") {
			t.Errorf("profile %q login route = %v", name, got)
		}
	}
	// A config written back keeps the key.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	saved, err := Load(path)
	if err != nil || saved.Browser.EZproxyPrefix != cfg.Browser.EZproxyPrefix {
		t.Fatalf("saved prefix = %q err=%v", saved.Browser.EZproxyPrefix, err)
	}
}

func TestEZproxyPrefixValidationFailsClosed(t *testing.T) {
	for _, prefix := range []string{
		"http://ezproxy.example.edu/login?url=",
		"https://ezproxy.example.edu/login",
		"https://ezproxy.example.edu/login?url",
		"https://ezproxy.example.edu/login?url=https://doi.org/",
		"https://ezproxy.example.edu/login?auth=&url=",
		"https://ezproxy.example.edu/login?auth=sso&auth=sso&url=",
		"https://ezproxy.example.edu/login?auth=a%26b&qurl=",
		"https://ezproxy.example.edu/login?token=x&url=",
		"https://ezproxy.example.edu/login?url=&auth=sso",
		"https://ezproxy.example.edu/login?URL=&qurl=",
		"https://ezproxy.example.edu/other?url=",
		"https://ezproxy.example.edu/%6cogin?url=",
		"https://ezproxy.example.edu/login?url=#frag",
		"https://user:pass@ezproxy.example.edu/login?url=",
		"https://ez_proxy.example.edu/login?url=",
		"https://[::1]/login?url=",
		"https://ezproxy.example.edu:99999/login?url=",
		"https:///login?url=",
		" https://ezproxy.example.edu/login?url=",
		"https://" + strings.Repeat("a.", 300) + "edu/login?url=",
	} {
		for field, table := range map[string]string{
			"browser.ezproxy_prefix":                   "[browser]\n",
			"browser.resolvers.example.ezproxy_prefix": "[browser.resolvers.example]\nopenurl_base_url = \"https://example.edu/openurl\"\n",
		} {
			_, err := loadConfigText(t, "access_mode = \"conservative\"\n"+table+"ezproxy_prefix = "+strconv.Quote(prefix)+"\n")
			if err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("%s %q error = %v, want a refusal that names the field", field, prefix, err)
			}
		}
		if (Institution{EZproxyPrefix: prefix}).HasInstitutionalLoginRoute() {
			t.Errorf("invalid prefix %q counts as a login route", prefix)
		}
	}
}

func TestEZproxyPrefixFromInput(t *testing.T) {
	for _, param := range []string{"URL", "qurl", "QURL", "Url"} {
		prefix := "https://proxy.example.edu:2443/login?auth=Sign_In-2&" + param + "="
		got, err := EZproxyPrefixFromInput(prefix + "https://other.example/login?url=target")
		if err != nil || got != prefix || EZproxyUsesQURL(got) != strings.EqualFold(param, "qurl") {
			t.Errorf("prefix %q became %q, error %v", prefix, got, err)
		}
	}
	if _, err := loadConfigText(t, "access_mode = \"assisted\"\n[browser]\nezproxy_prefix = \"https://proxy.example.edu/login?URL=\""); err == nil || !strings.Contains(err.Error(), "openurl_base_url") {
		t.Errorf("proxy without resolver: %v", err)
	}
	for input, want := range map[string]string{
		"  ": "",
		" https://ezproxy.example.edu/login?url= ":                                      "https://ezproxy.example.edu/login?url=",
		"https://ezproxy.example.edu/login?url=https://www.example.com/journal?a=1&b=2": "https://ezproxy.example.edu/login?url=",
		"https://ezproxy.example.edu/login?qurl=https%3A%2F%2Fwww.example.com":          "https://ezproxy.example.edu/login?qurl=",
	} {
		if got, err := EZproxyPrefixFromInput(input); err != nil || got != want {
			t.Errorf("EZproxyPrefixFromInput(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"ezproxy.example.edu", "https://www-example-com.ezproxy.example.edu/journal", "http://ezproxy.example.edu/login?url=https://www.example.com"} {
		if got, err := EZproxyPrefixFromInput(input); err == nil {
			t.Errorf("EZproxyPrefixFromInput(%q) = %q, want an error", input, got)
		}
	}
}
