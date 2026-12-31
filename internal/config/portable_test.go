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
	second := Institution{DocumentDelivery: &nested}
	fill(reflect.ValueOf(&second).Elem())
	cfg.Browser.Resolvers = map[string]Institution{"second": second}
	if filled != 9 {
		t.Fatalf("filled %d credential fields, want 9; teach Portable the new one", filled)
	}
	out, removed := cfg.Portable(true)
	if text := fmt.Sprintf("%+v %+v %+v", out, *out.Browser.DocumentDelivery, *out.Browser.Resolvers["second"].DocumentDelivery); strings.Contains(text, secret) {
		t.Fatalf("portable config holds a secret: %s", text)
	}
	if len(removed) != 6 {
		t.Fatalf("removed = %v", removed)
	}
	if cfg.Notify.WebhookSecret != secret || cfg.Browser.DocumentDelivery.APIKey != secret {
		t.Fatal("Portable changed its receiver")
	}
}

func TestPortableLibKeyPreservesOnlyOriginalIdentities(t *testing.T) {
	cfg := Default()
	cfg.AccessMode = ModeAssisted
	cfg.Browser.OpenURLBase = "https://primary.example.test/openurl"
	cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = LibKeyModeAPI, 11
	cfg.Browser.Resolvers = map[string]Institution{
		"literal":   {OpenURLBase: "https://a.example.test/", LibKeyMode: LibKeyModeAPI, LibKeyLibraryID: 22, LibKeyAPIKey: "SECRET-local"},
		"reference": {OpenURLBase: "https://b.example.test/", LibKeyMode: LibKeyModeAPI, LibKeyLibraryID: 33, LibKeyCredentialRef: "env:LOCAL_LIBKEY"},
	}
	for _, shared := range []Source{{Enabled: true, CredentialRef: "env:SHARED_LIBKEY"}, {Enabled: true, APIKey: "SECRET-global"}} {
		cfg.Sources[SourceLibKey] = shared
		out, removed := cfg.Portable(false)
		data, err := out.Encode()
		if err != nil || strings.Contains(string(data), "SECRET") {
			t.Fatalf("invalid portable config or exposed secret: %v", err)
		}
		if (out.Browser.LibKeyMode == LibKeyModeAPI) != (shared.CredentialRef != "") ||
			out.Browser.Resolvers["literal"].LibKeyMode != LibKeyModeLink ||
			out.Browser.Resolvers["reference"] != cfg.Browser.Resolvers["reference"] {
			t.Fatalf("export changed the credential identity: %v", removed)
		}
		if _, again := out.Portable(true); len(again) != 0 {
			t.Fatalf("snapshot verifier would refuse removed settings: %v", again)
		}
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
