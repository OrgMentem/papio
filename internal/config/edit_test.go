// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var editFixture = `# a comment
access_mode = "assisted"
email = "reader@example.test"
data_dir = "~/papio-data"

[notify]
preset = "milestones"
webhook_url = "https://hooks.example.test/SECRET-hook"
webhook_secret = "SECRET-bearer"

[hooks]
on_ready = "curl -H SECRET-hook-token https://example.test"

[browser.resolvers.first]
openurl_base_url = "https://first.example.test/openurl"

[browser.resolvers.first.document_delivery]
kind = "illiad"
base_url = "https://illiad.example.test/api"
api_key = "SECRET-illiad"
patron_ref = "SECRET-patron"

[[library.sources]]
name = "tool"
kind = "command"
claim = "pdf_present"
argv = ["` + filepath.ToSlash(filepath.Join(os.TempDir(), "export")) + `", "SECRET-argv"]

[sources.openalex]
api_key = "SECRET-openalex"

[sources.openaire]
client_id = "SECRET-client-id"
client_secret = "SECRET-client"
`

func writeEditFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func openFixture(t *testing.T, path string) *Edit {
	t.Helper()
	edit, err := OpenEdit(path)
	if err != nil {
		t.Fatal(err)
	}
	return edit
}

func TestBrowserProfileResolversRoundTrip(t *testing.T) {
	path := writeEditFixture(t, `access_mode = "assisted"
[browser]
openurl_base_url = "https://default.example.test/"
[browser.resolvers.campus]
openurl_base_url = "https://campus.example.test/"
[browser.profile_resolvers]
p-17 = "campus"
9_a = "default"
`)
	edit := openFixture(t, path)
	proposal, err := edit.Propose(json.RawMessage(`{"browser":{"profile_resolvers":{"p-17":null,"p-18":"campus"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	running := edit.config.WithReloadable(proposal.next)
	if !reflect.DeepEqual(running.Browser.ProfileResolvers, map[string]string{"p-17": "campus", "9_a": "default"}) {
		t.Fatalf("staging or reload changed restart-only mappings: %v", running.Browser.ProfileResolvers)
	}
	if _, _, err := proposal.Publish(); err != nil {
		t.Fatal(err)
	}
	after := openFixture(t, path)
	if got := after.config.Browser.ProfileResolvers; !reflect.DeepEqual(got, map[string]string{"p-18": "campus", "9_a": "default"}) {
		t.Fatalf("wrong mappings after save: %v", got)
	}
	if _, err := after.Propose(json.RawMessage(`{"browser":{"resolvers":{"campus":null}}}`)); err == nil {
		t.Fatal("deleting a resolver left a dangling mapping")
	}
}

func TestBrowserProfileResolversValidation(t *testing.T) {
	const header = `[browser]
openurl_base_url = "https://default.example.test/"
[browser.profile_resolvers]
`
	for _, entry := range []string{
		`"" = "default"`, `"-abc" = "default"`, `_abc = "default"`, `ABC = "default"`,
		`"p.1" = "default"`, `" p" = "default"`, `"é" = "default"`, strings.Repeat("x", 65) + ` = "default"`,
		`p = ""`, `p = "unknown"`, `p = " default"`, `p = 1`, `p = { resolver = "default" }`,
	} {
		if _, err := loadConfigText(t, header+entry); err == nil {
			t.Errorf("accepted profile mapping %s", entry)
		}
	}
	if _, err := loadConfigText(t, `[browser.profile_resolvers]
p = "default"`); err == nil {
		t.Fatal("accepted default without a configured resolver")
	}
	key := strings.Repeat("x", 64)
	if cfg, err := loadConfigText(t, header+key+` = "default"`); err != nil || cfg.Browser.ProfileResolvers[key] != "default" {
		t.Fatalf("64-character profile mapping failed: %v", err)
	}
}

func TestInstitutionEditsKeepLibKeyPrivateUntilRestart(t *testing.T) {
	edit := openFixture(t, writeEditFixture(t, `access_mode = "assisted"
[browser]
openurl_base_url = "https://default.example.test/"
libkey_mode = "link"
libkey_library_id = 1
libkey_api_key = "SECRET-default"
[browser.resolvers.first]
openurl_base_url = "https://first.example.test/"
libkey_mode = "link"
libkey_library_id = 2
libkey_api_key = "SECRET-local"
`))
	proposal, err := edit.Propose(json.RawMessage(`{"browser":{"libkey_mode":"api","resolvers":{"first":{"libkey_mode":"api","ezproxy_prefix":"https://proxy.example.test/login?auth=a&qurl="}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	running := edit.config.WithReloadable(proposal.next)
	if len(ChangedFields(running, edit.config)) != 0 {
		t.Fatal("a restart-only setting changed during reload")
	}
	fields, err := json.Marshal(proposal.next.Fields())
	if err != nil || strings.Contains(string(fields), "SECRET") {
		t.Fatalf("snapshot failed or exposed credentials: %v", err)
	}
	if _, _, err := proposal.Publish(); err != nil {
		t.Fatal(err)
	}
	after := openFixture(t, edit.config.Path)
	for _, name := range []string{"default", "first"} {
		inst, _ := after.config.InstitutionFor(name)
		before, _ := edit.config.InstitutionFor(name)
		if inst.LibKeyMode != LibKeyModeAPI || inst.LibKeyAPIKey != before.LibKeyAPIKey || (name == "first") != (inst.EZproxyPrefix != "") {
			t.Errorf("profile %q lost its key, mode or prefix after publication", name)
		}
	}
}

func TestFieldsNeverCarrySecrets(t *testing.T) {
	edit := openFixture(t, writeEditFixture(t, editFixture))
	encoded, err := json.Marshal(edit.Config().Fields())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "SECRET") {
		t.Fatalf("a withheld value reached the snapshot: %s", encoded)
	}
	byPath := map[string]Field{}
	for _, field := range edit.Config().Fields() {
		byPath[field.Path] = field
	}
	for _, path := range []string{"notify.webhook_url", "sources.openalex.api_key", "browser.resolvers.first.document_delivery.patron_ref", "hooks.on_ready", "library.sources"} {
		if f := byPath[path]; !f.Redacted || !f.Set {
			t.Errorf("%s = %+v, want set and redacted", path, f)
		}
	}
	if f := byPath["notify.preset"]; f.Value != "milestones" || f.Applies != AppliesLive || !slices.Contains(f.Enum, "quiet") {
		t.Errorf("notify.preset = %+v", f)
	}
	if f := byPath["browser.resolvers.first.openurl_base_url"]; f.Applies != AppliesRestart {
		t.Errorf("institution profile = %+v, want restart", f)
	}
}

// A new credential-like key must be added to secretFields before it can ship.
func TestSecretLookingFieldsAreMarked(t *testing.T) {
	looksSecret := regexp.MustCompile(`(^|_)(key|secret|token|password|bearer|client_id)$`)
	fields := append(Default().Fields(), FieldTemplates()...)
	for _, field := range fields {
		last := field.Path[strings.LastIndex(field.Path, ".")+1:]
		if looksSecret.MatchString(last) && !field.Secret {
			t.Errorf("%s looks like a credential but is not in secretFields", field.Path)
		}
	}
}

// Every table key must name a real field, or the marking silently does nothing.
func TestFieldTablesNameRealFields(t *testing.T) {
	known := map[string]bool{}
	cfg := Default()
	cfg.Browser.Resolvers = map[string]Institution{"x": {}}
	cfg.Notify.Categories = map[string]NotifyCategory{"request_outcome": {}}
	walkFields(reflect.ValueOf(cfg), "", "", func(_, pattern string, _ reflect.Value) { known[pattern] = true })
	for name, table := range map[string]map[string]bool{"secret": secretFields, "private": privateFields, "read-only": readOnlyFields, "zero": zeroIsDefault} {
		for pattern := range table {
			if !known[pattern] {
				t.Errorf("%s table names unknown field %s", name, pattern)
			}
		}
	}
	for pattern := range enumFields {
		if !known[pattern] {
			t.Errorf("enum table names unknown field %s", pattern)
		}
	}
}

// Enum lists are advice for a settings form; the validator decides. Setting
// each value must never fail for being unknown, and another value always must.
func TestEnumsMatchValidator(t *testing.T) {
	refused := func(pattern, value string) string {
		cfg := Default()
		cfg.AccessMode = ModeAssisted
		path := strings.Replace(strings.Replace(pattern, "resolvers.*", "resolvers.x", 1), "categories.*", "categories.request_outcome", 1)
		cfg.Browser.Resolvers = map[string]Institution{"x": {OpenURLBase: "https://x.example.test/r", DocumentDelivery: &DocumentDelivery{Kind: "illiad"}}}
		cfg.Browser.DocumentDelivery = &DocumentDelivery{Kind: "illiad"}
		parts := strings.Split(path, ".")
		patch, _ := json.Marshal(value)
		for _, part := range slices.Backward(parts) {
			patch, _ = json.Marshal(map[string]json.RawMessage{part: patch})
		}
		if err := patchValue(reflect.ValueOf(&cfg).Elem(), reflect.ValueOf(Default()), patch, "", ""); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err := cfg.RequireAccessMode(); err != nil {
			return err.Error()
		}
		if err := cfg.validate(); err != nil {
			return err.Error()
		}
		return ""
	}
	// These values are known but need a companion key.
	needsCompanion := map[string]bool{LibKeyModeLink: true, LibKeyModeAPI: true, AgentBackendOpenAI: true, AgentBackendCommand: true}
	for pattern, values := range enumFields {
		for _, value := range values {
			if message := refused(pattern, value); message != "" && !needsCompanion[value] {
				t.Errorf("%s: validator refuses listed value %q: %s", pattern, value, message)
			}
		}
		if refused(pattern, "no-such-value") == "" {
			t.Errorf("%s: validator accepts an unlisted value", pattern)
		}
	}
}

// The classification and the overlay are two halves of one promise: a field
// reported live must be adopted, and no other field may be.
func TestLiveFieldsMatchReloadable(t *testing.T) {
	boot := Default()
	boot.Notify.Categories = map[string]NotifyCategory{"request_outcome": {Desktop: "off"}}
	next := boot.clone()
	fill := func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Int, reflect.Int64:
			v.SetInt(v.Int() + 1)
		case reflect.Float64:
			v.SetFloat(v.Float() + 1)
		case reflect.Slice:
			v.Set(reflect.Append(v, reflect.Zero(v.Type().Elem())))
		}
	}
	var change func(v reflect.Value)
	change = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Struct:
			for i := range v.NumField() {
				if tomlName(v.Type().Field(i)) != "" {
					change(v.Field(i))
				}
			}
		case reflect.Pointer:
			v.Set(reflect.New(v.Type().Elem()))
			change(v.Elem())
		case reflect.Map:
			for _, key := range v.MapKeys() {
				entry := reflect.New(v.Type().Elem()).Elem()
				entry.Set(v.MapIndex(key))
				change(entry)
				v.SetMapIndex(key, entry)
			}
		default:
			fill(v)
		}
	}
	change(reflect.ValueOf(&next).Elem())
	all := ChangedFields(boot, next)
	if len(all) != len(leafValues(next)) {
		t.Fatalf("the test changed %d of %d fields", len(all), len(leafValues(next)))
	}
	running := boot.WithReloadable(next)
	adopted := ChangedFields(boot, running)
	for _, path := range all {
		if live := FieldApplies(path) == AppliesLive; live != slices.Contains(adopted, path) {
			t.Errorf("%s: reported live=%v, adopted=%v", path, live, !live)
		}
	}
}

func TestProposePublishKeepsEverythingElse(t *testing.T) {
	path := writeEditFixture(t, editFixture)
	edit := openFixture(t, path)
	proposal, err := edit.Propose(json.RawMessage(`{"notify":{"preset":"quiet"},"browser":{"resolvers":{"second":{"openurl_base_url":"https://second.example.test/openurl"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if changed := proposal.Changed(); !slices.Contains(changed, "notify.preset") || !slices.Contains(changed, "browser.resolvers.second.openurl_base_url") {
		t.Fatalf("changed = %v", changed)
	}
	revision, backup, err := proposal.Publish()
	if err != nil {
		t.Fatal(err)
	}
	after := openFixture(t, path)
	if after.Revision() != revision {
		t.Fatalf("published revision %s, file has %s", revision, after.Revision())
	}
	if got := ChangedFields(proposal.next, after.config); len(got) != 0 {
		t.Fatalf("the saved file differs from the proposal at %v", got)
	}
	if after.config.DataDir != "~/papio-data" || after.config.Notify.WebhookSecret != "SECRET-bearer" {
		t.Fatalf("an unpatched value changed: data_dir=%q", after.config.DataDir)
	}
	if old, err := os.ReadFile(backup); err != nil || string(old) != editFixture {
		t.Fatalf("backup = %v, want the previous bytes", err)
	}
	// The first edit is now stale, and must not overwrite the second state.
	if _, _, err := proposal.Publish(); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("stale publish = %v, want ErrConfigChanged", err)
	}
}

func TestProposeNullResetsAndRemoves(t *testing.T) {
	edit := openFixture(t, writeEditFixture(t, editFixture))
	proposal, err := edit.Propose(json.RawMessage(`{"notify":{"preset":null,"webhook_url":null,"webhook_secret":null},"browser":{"resolvers":{"first":null}},"sources":{"openalex":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	next := proposal.Config()
	if next.Notify.Preset != Default().Notify.Preset || next.Notify.WebhookSecret != "" || len(next.Browser.Resolvers) != 0 {
		t.Fatalf("null did not reset: %+v", next.Browser.Resolvers)
	}
	if next.Sources[SourceOpenAlex] != Default().Sources[SourceOpenAlex] {
		t.Fatalf("openalex = %+v, want the default row", next.Sources[SourceOpenAlex])
	}
	if edit.config.Notify.WebhookSecret == "" || len(edit.config.Browser.Resolvers) != 1 {
		t.Fatal("the proposal changed the edit it came from")
	}
}

func TestProposeRefusals(t *testing.T) {
	for name, test := range map[string]struct{ patch, want string }{
		"not an object":       {`[]`, "JSON object"},
		"null document":       {`null`, "JSON object"},
		"unknown table":       {`{"notfiy":{}}`, `"notfiy"`},
		"unknown key":         {`{"notify":{"presett":"quiet"}}`, `"notify.presett"`},
		"case differs":        {`{"notify":{"Preset":"quiet"}}`, `"notify.Preset"`},
		"unknown list key":    {`{"library":{"sources":[{"nmae":"x"}]}}`, "library.sources[0].nmae"},
		"unknown source":      {`{"sources":{"unpaywal":{"enabled":true}}}`, "sources.unpaywal"},
		"remove missing":      {`{"browser":{"resolvers":{"nope":null}}}`, `"browser.resolvers.nope"`},
		"wrong type":          {`{"notify":{"max_per_hour":"six"}}`, "notify.max_per_hour must be a JSON value of type integer"},
		"fraction":            {`{"notify":{"max_per_hour":1.5}}`, "integer"},
		"null list entry":     {`{"discovery":{"sources":[null]}}`, "discovery.sources[0]"},
		"validator":           {`{"notify":{"preset":"loud"}}`, "notify.preset must be"},
		"literal credential":  {`{"sources":{"core":{"api_key":"SECRET-new"}}}`, "credentials set"},
		"default LibKey":      {`{"browser":{"libkey_api_key":"SECRET-new"}}`, "credentials set"},
		"named LibKey":        {`{"browser":{"resolvers":{"first":{"libkey_api_key":"SECRET-new"}}}}`, "credentials set"},
		"data directory":      {`{"data_dir":"/elsewhere"}`, "data_dir"},
		"no access mode":      {`{"access_mode":""}`, "access_mode"},
		"credential conflict": {`{"sources":{"openalex":{"credential_ref":"keyring:0123456789abcdef0123456789abcdef"}}}`, "cannot combine"},
	} {
		t.Run(name, func(t *testing.T) {
			edit := openFixture(t, writeEditFixture(t, editFixture))
			_, err := edit.Propose(json.RawMessage(test.patch))
			var patchErr *PatchError
			if !errors.As(err, &patchErr) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want a PatchError with %q", err, test.want)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("the error quotes a secret: %v", err)
			}
		})
	}
}

// omitempty drops a zero, and the next load would then read the default: an
// unpaced source would silently become paced. Refuse instead.
func TestProposeRefusesARewriteThatLosesAZero(t *testing.T) {
	for name, test := range map[string]struct{ file, patch string }{
		"already in the file": {"access_mode = \"assisted\"\n[sources.arxiv]\nenabled = true\nrate_per_sec = 0\n", `{"notify":{"preset":"quiet"}}`},
		"from the patch":      {"access_mode = \"assisted\"\n", `{"sources":{"arxiv":{"rate_per_sec":0}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := openFixture(t, writeEditFixture(t, test.file)).Propose(json.RawMessage(test.patch))
			var lost *ErrRewriteLosesValues
			if !errors.As(err, &lost) || !slices.Equal(lost.Fields, []string{"sources.arxiv.rate_per_sec"}) {
				t.Fatalf("error = %v", err)
			}
		})
	}
	edit := openFixture(t, writeEditFixture(t, "access_mode = \"assisted\"\n[drive]\nmax_opens_per_hour = 0\n"))
	if _, err := edit.Propose(json.RawMessage(`{"notify":{"preset":"quiet"}}`)); err != nil {
		t.Fatalf("a zero that already means the default blocked the patch: %v", err)
	}
}

func TestOpenEditMissingAndPathless(t *testing.T) {
	if _, err := OpenEdit(""); err == nil {
		t.Fatal("an empty path must not select the user's default config")
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	edit := openFixture(t, path)
	if edit.Exists() || edit.Revision() != RevisionAbsent {
		t.Fatalf("missing file: exists=%v revision=%s", edit.Exists(), edit.Revision())
	}
	proposal, err := edit.Propose(json.RawMessage(`{"access_mode":"assisted"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(editFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := proposal.Publish(); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("publish over a file that appeared = %v", err)
	}
}
