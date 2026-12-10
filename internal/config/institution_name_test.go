// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestInstitutionNameLoadsPerProfileAndIsNotInherited(t *testing.T) {
	cfg, err := loadConfigText(t, `access_mode = "conservative"
[browser]
openurl_base_url = "https://example.primo.exlibrisgroup.com/nde/openurl"
institution_name = "Example University"

[browser.resolvers.institute]
openurl_base_url = "https://onesearch.library.example-institute.edu/discovery/openurl"
institution_name = "Example Institute of Technology"

[browser.resolvers.plain]
openurl_base_url = "https://plain.example.edu/openurl"
`)
	if err != nil {
		t.Fatal(err)
	}
	def, _ := cfg.InstitutionFor("")
	institute, _ := cfg.InstitutionFor("institute")
	plain, _ := cfg.InstitutionFor("plain")
	if def.InstitutionName != "Example University" || institute.InstitutionName != "Example Institute of Technology" {
		t.Fatalf("default=%q institute=%q", def.InstitutionName, institute.InstitutionName)
	}
	if plain.InstitutionName != "" {
		t.Fatalf("a profile without the field inherited %q from the default institution", plain.InstitutionName)
	}
}

func TestInstitutionNameValidation(t *testing.T) {
	good := []string{"", "Example University", strings.Repeat("界", 200), "Université d'Exemple – Campus Nord"}
	bad := []string{strings.Repeat("界", 201), "Example\nUniversity", "Example\tUniversity", "Example\u0085University", "Example\u007fUniversity"}
	for _, name := range append(good, bad...) {
		wantOK := !strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r < 0xa0) }) && len([]rune(name)) <= 200
		for field, text := range map[string]string{
			"default": "access_mode = \"conservative\"\n[browser]\nopenurl_base_url = \"https://example.edu/openurl\"\ninstitution_name = " + tomlQuote(name) + "\n",
			"named":   "access_mode = \"conservative\"\n[browser.resolvers.campus]\nopenurl_base_url = \"https://example.edu/openurl\"\ninstitution_name = " + tomlQuote(name) + "\n",
		} {
			_, err := loadConfigText(t, text)
			if (err == nil) != wantOK {
				t.Fatalf("%s institution_name %q: err=%v, want ok=%v", field, name, err, wantOK)
			}
			if err != nil && !strings.Contains(err.Error(), "institution_name") {
				t.Fatalf("error does not name the field: %v", err)
			}
		}
	}
}

// tomlQuote writes a TOML basic string, escaping control characters as \uXXXX
// so the value, not the TOML parser, is what the loader rejects.
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || (r >= 0x7f && r < 0xa0):
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
