// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// When a saved change to a field takes effect.
const (
	// AppliesLive marks a field a running daemon can adopt without a restart.
	AppliesLive = "live"
	// AppliesRestart marks a field a running daemon reads only at startup.
	AppliesRestart = "restart"
)

// Field describes one configuration key for a settings surface. Value is
// absent when Redacted is true; Set then says whether the key holds anything.
type Field struct {
	Path    string `json:"path"`
	Type    string `json:"type"`
	Applies string `json:"applies"`
	Value   any    `json:"value,omitempty"`
	Set     bool   `json:"set"`
	// Redacted means Value was withheld, in whole or (library.sources) in part.
	Redacted bool `json:"redacted,omitempty"`
	// Secret means a literal credential: a patch may clear it, never set it.
	Secret bool `json:"secret,omitempty"`
	// ReadOnly means a patch may not change the key at all.
	ReadOnly bool     `json:"read_only,omitempty"`
	Enum     []string `json:"enum,omitempty"`
}

// The tables below are keyed by pattern: a dotted TOML path in which "*"
// stands for the name in [sources.<name>], [browser.resolvers.<name>] and
// [notify.categories.<name>].

// secretFields hold literal credentials. TestSecretLookingFieldsAreMarked
// fails when a new credential-like key is missing here.
var secretFields = deliveryKeys(map[string]bool{
	"browser.libkey_api_key":             true,
	"browser.resolvers.*.libkey_api_key": true,
	"sources.*.api_key":                  true,
	"sources.*.client_id":                true,
	"sources.*.client_secret":            true,
	"notify.webhook_url":                 true, // its path or query can be the token
	"notify.webhook_secret":              true,
}, "api_key", true)

// privateFields are settable but never echoed: a command line can embed a
// token, and patron_ref is personal identity data (ADR-0017 Decision 2).
var privateFields = deliveryKeys(map[string]bool{
	"hooks.on_ready": true,
	"agent.command":  true,
}, "patron_ref", true)

// readOnlyFields cannot be patched. The data directory names the running
// daemon's socket and instance lock, so moving it under a live daemon would
// leave that daemon unreachable by the commands that should stop it.
var readOnlyFields = map[string]bool{"data_dir": true}

var enumFields = func() map[string][]string {
	modes := []string{"", "off", "digest", "immediate"}
	fields := map[string][]string{
		"access_mode":                     {ModeConservative, ModeAssisted, ModeDelegated},
		"acquisition.supplements":         {"", SupplementsOff, SupplementsSamePage},
		"notify.preset":                   {"", "quiet", "milestones", "verbose"},
		"notify.quiet_mode":               {"", "hold", "drop"},
		"notify.webhook_format":           {"", WebhookFormatJSON, WebhookFormatNtfy, WebhookFormatSlack},
		"notify.categories.*.desktop":     modes,
		"notify.categories.*.webhook":     modes,
		"retraction.scope":                {RetractionScopeAcquired, RetractionScopeLibrary},
		"zotio.attachment_mode":           {"stored", "linked-file"},
		"agent.backend":                   {"", AgentBackendTypeSafe, AgentBackendOpenAI, AgentBackendCommand},
		"browser.libkey_mode":             {"", LibKeyModeOff, LibKeyModeLink, LibKeyModeAPI},
		"browser.resolvers.*.libkey_mode": {"", LibKeyModeOff, LibKeyModeLink, LibKeyModeAPI},
	}
	deliveryKeys(fields, "kind", slices.Sorted(maps.Keys(documentDeliveryKinds)))
	deliveryKeys(fields, "submit_policy", []string{"", "never", "prefill_only", "auto_if_unconditional"})
	deliveryKeys(fields, "legal_basis", []string{"", "institution_policy", "copyright_act_s49", "unknown"})
	deliveryKeys(fields, "patron_attestation", []string{"", "not_required", "standing_completed", "per_request", "unknown"})
	deliveryKeys(fields, "patron_fee_policy", []string{"", "zero_standard", "per_request", "unknown"})
	return fields
}()

// deliveryKeys adds one document_delivery key at both places the table can be.
func deliveryKeys[V any](m map[string]V, key string, value V) map[string]V {
	m["browser.document_delivery."+key] = value
	m["browser.resolvers.*.document_delivery."+key] = value
	return m
}

// appliesTo classifies a field pattern. Anything not named here needs a
// restart, so a new key is never reported live before it is wired to be.
// withReloadable is the other half; TestLiveFieldsMatchReloadable pins them.
func appliesTo(pattern string) string {
	switch pattern {
	case "notify.webhook_url", "notify.webhook_secret", "notify.webhook_credential_ref":
		// Credentials are resolved once, at startup (ADR-0030).
		return AppliesRestart
	}
	section, _, _ := strings.Cut(pattern, ".")
	if section == "notify" || section == "drive" || section == "actions" {
		return AppliesLive
	}
	return AppliesRestart
}

// WithReloadable returns the running configuration c with the live fields of
// next. Every restart-only field keeps the value the process started with.
func (c Config) WithReloadable(next Config) Config {
	out, next := c.clone(), next.clone()
	out.Notify = next.Notify
	out.Notify.WebhookURL = c.Notify.WebhookURL
	out.Notify.WebhookSecret = c.Notify.WebhookSecret
	out.Notify.WebhookCredentialRef = c.Notify.WebhookCredentialRef
	out.Drive = next.Drive
	out.Actions = next.Actions
	return out
}

// walkFields visits every leaf below v in a stable order: struct fields in
// declaration order, map entries by key. A nil table is visited as an empty
// one, so an unset optional table still lists its keys.
func walkFields(v reflect.Value, path, pattern string, visit func(path, pattern string, v reflect.Value)) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v = reflect.Zero(v.Type().Elem())
		} else {
			v = v.Elem()
		}
		walkFields(v, path, pattern, visit)
	case reflect.Struct:
		for i := range v.NumField() {
			if name := tomlName(v.Type().Field(i)); name != "" {
				walkFields(v.Field(i), joinPath(path, name), joinPath(pattern, name), visit)
			}
		}
	case reflect.Map:
		for _, key := range sortedKeys(v) {
			walkFields(v.MapIndex(key), joinPath(path, key.String()), joinPath(pattern, "*"), visit)
		}
	default:
		visit(path, pattern, v)
	}
}

func sortedKeys(m reflect.Value) []reflect.Value {
	keys := m.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
	return keys
}

func tomlName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
	if name == "-" {
		return ""
	}
	return name
}

func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// Fields lists every configuration key with its redacted value.
func (c Config) Fields() []Field {
	var fields []Field
	walkFields(reflect.ValueOf(c), "", "", func(path, pattern string, v reflect.Value) {
		fields = append(fields, describeField(path, pattern, v))
	})
	return fields
}

// FieldTemplates lists the keys a new [browser.resolvers.<name>] or
// [notify.categories.<name>] table accepts, with "*" for the name.
func FieldTemplates() []Field {
	var fields []Field
	add := func(prefix string, zero any) {
		walkFields(reflect.ValueOf(zero), prefix, prefix, func(path, pattern string, v reflect.Value) {
			fields = append(fields, describeField(path, pattern, v))
		})
	}
	add("browser.resolvers.*", Institution{})
	add("notify.categories.*", NotifyCategory{})
	return fields
}

func describeField(path, pattern string, v reflect.Value) Field {
	f := Field{
		Path: path, Type: fieldType(v.Type()), Applies: appliesTo(pattern),
		Set: !isEmptyLeaf(v), Secret: secretFields[pattern],
		ReadOnly: readOnlyFields[pattern], Enum: enumFields[pattern],
	}
	switch {
	case f.Secret || privateFields[pattern]:
		f.Redacted = true
	case v.Type() == reflect.TypeFor[[]LibrarySource]():
		f.Value, f.Redacted = libraryValue(v.Interface().([]LibrarySource))
	case v.Kind() == reflect.Slice && v.IsNil():
		f.Value = []string{}
	default:
		f.Value = v.Interface()
	}
	return f
}

// libraryValue renders library.sources under its TOML names, withholding argv
// like the other command lines. A patch replaces the whole list, and a
// command source without argv fails validation, so writing this value back
// cannot silently drop a command.
func libraryValue(sources []LibrarySource) (any, bool) {
	redacted := false
	out := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		entry := map[string]any{}
		walkFields(reflect.ValueOf(source), "", "", func(path, _ string, v reflect.Value) {
			if path == "argv" {
				redacted = redacted || v.Len() > 0
				return
			}
			if !isEmptyLeaf(v) {
				entry[path] = v.Interface()
			}
		})
		out = append(out, entry)
	}
	return out, redacted
}

func isEmptyLeaf(v reflect.Value) bool {
	if v.Kind() == reflect.Slice {
		return v.Len() == 0
	}
	return v.IsZero()
}

func fieldType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int64:
		return "integer"
	case reflect.Float64:
		return "number"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Struct {
			return "object_list"
		}
		return "string_list"
	default:
		return "string"
	}
}

// ChangedFields lists the paths whose values differ between two
// configurations, in order. It never reports a value, so a changed secret is
// named and not shown.
func ChangedFields(a, b Config) []string {
	before, after := leafValues(a), leafValues(b)
	changed := []string{}
	for path, value := range before {
		if other, ok := after[path]; !ok || other != value {
			changed = append(changed, path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

func leafValues(c Config) map[string]string {
	values := make(map[string]string)
	walkFields(reflect.ValueOf(c), "", "", func(path, _ string, v reflect.Value) {
		if isEmptyLeaf(v) {
			v = reflect.Zero(v.Type()) // a nil list and an empty one are the same setting
		}
		// Every leaf is a scalar, a string list or a list of plain structs.
		encoded, _ := json.Marshal(v.Interface())
		values[path] = string(encoded)
	})
	return values
}

// FieldApplies classifies one concrete path from ChangedFields.
func FieldApplies(path string) string { return appliesTo(path) }
