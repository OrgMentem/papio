// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestPortableRemovesEveryLiteralCredential fills every string field whose key
// names a credential, so a credential field added later fails here until
// Portable knows it.
func TestPortableRemovesEveryLiteralCredential(t *testing.T) {
	const secret = "SECRET"
	filled := 0
	var fill func(v reflect.Value)
	fill = func(v reflect.Value) {
		for i := range v.NumField() {
			field, key := v.Field(i), strings.Split(v.Type().Field(i).Tag.Get("toml"), ",")[0]
			switch field.Kind() {
			case reflect.Struct:
				fill(field)
			case reflect.String:
				if strings.HasSuffix(key, "_ref") || key == "libkey_mode" {
					continue
				}
				for _, word := range []string{"key", "secret", "token", "password", "client_id", "webhook_url"} {
					if strings.Contains(key, word) {
						field.SetString(secret)
						filled++
						break
					}
				}
			}
		}
	}
	source, delivery, nested := Source{}, DocumentDelivery{}, DocumentDelivery{}
	cfg := Default()
	fill(reflect.ValueOf(&source).Elem())
	fill(reflect.ValueOf(&delivery).Elem())
	fill(reflect.ValueOf(&nested).Elem())
	cfg.Agent = &Agent{}
	fill(reflect.ValueOf(cfg.Agent).Elem())
	fill(reflect.ValueOf(&cfg).Elem())
	cfg.Sources[SourceOpenAIRE] = source
	cfg.Browser.DocumentDelivery = &delivery
	cfg.Browser.Resolvers = map[string]Institution{"second": {DocumentDelivery: &nested}}
	if filled != 7 {
		t.Fatalf("filled %d credential fields, want 7; teach Portable the new one", filled)
	}
	out, removed := cfg.Portable(true)
	if text := fmt.Sprintf("%+v %+v %+v", out, *out.Browser.DocumentDelivery, *out.Browser.Resolvers["second"].DocumentDelivery); strings.Contains(text, secret) {
		t.Fatalf("portable config holds a secret: %s", text)
	}
	if len(removed) != 4 {
		t.Fatalf("removed = %v", removed)
	}
	if cfg.Notify.WebhookSecret != secret || cfg.Browser.DocumentDelivery.APIKey != secret {
		t.Fatal("Portable changed its receiver")
	}
}

func TestPortableRemovesCommands(t *testing.T) {
	cfg := Default()
	cfg.AccessMode = ModeConservative
	cfg.Hooks.OnReady = "true"
	cfg.Agent = &Agent{Backend: AgentBackendCommand, Command: []string{"/bin/agent"}}
	cfg.Library.Sources = []LibrarySource{
		{Name: "cmd", Kind: LibraryKindCommand, Argv: []string{"/bin/list"}, Claim: LibraryClaimRecordPresent},
		{Name: "file", Kind: LibraryKindFile, Path: filepath.Join(t.TempDir(), "refs.bib"), Claim: LibraryClaimRecordPresent},
	}
	out, removed := cfg.Portable(false)
	if out.Hooks.OnReady != "" || out.Agent != nil || len(out.Library.Sources) != 1 || out.Library.Sources[0].Name != "file" || len(removed) != 3 {
		t.Fatalf("removed %v, left %+v", removed, out.Library)
	}
	if len(cfg.Library.Sources) != 2 || cfg.Library.Sources[0].Name != "cmd" {
		t.Fatal("Portable changed its receiver")
	}
	if _, err := out.Encode(); err != nil {
		t.Fatal(err)
	}
	if kept, removed := cfg.Portable(true); kept.Agent == nil || len(removed) != 0 {
		t.Fatalf("keepCommands removed %v", removed)
	}
}
