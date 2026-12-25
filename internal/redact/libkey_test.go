// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package redact

import "testing"

func TestURLMasksThirdIronArticleIDs(t *testing.T) {
	for raw, want := range map[string]string{
		"https://libkey.io/libraries/1234/articles/987/full-text-file?utm_source=x": "https://libkey.io/libraries/1234/articles/<redacted>/full-text-file?<redacted>",
		"https://browzine.com/libraries/1234/articles/987":                          "https://browzine.com/libraries/1234/articles/<redacted>",
		"https://libkey.io/libraries/1234/10.1000/example":                          "https://libkey.io/libraries/1234/10.1000/example",
		"https://journal.example/libraries/1/articles/987":                          "https://journal.example/libraries/1/articles/987",
	} {
		if got := URL(raw); got != want {
			t.Errorf("URL(%q) = %q, want %q", raw, got, want)
		}
	}
}
