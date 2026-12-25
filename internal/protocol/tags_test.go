// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package protocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestNormalizeTagsJoinsTrimsAndDeduplicates(t *testing.T) {
	got := NormalizeTags([]string{"papio", " lit-review "}, nil, []string{"lit-review", "Papio", "Smith, J.", " "})
	if want := []string{"papio", "lit-review", "Papio", "Smith, J."}; !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeTags = %q, want %q", got, want)
	}
	if got := NormalizeTags(nil, []string{""}); got != nil {
		t.Fatalf("NormalizeTags of nothing = %#v, want nil so the wire field is omitted", got)
	}
}

// The Go validator and the published schema must agree on every tag, or a
// document one accepts is refused by the other.
func TestWorkRequestTagsMatchSchema(t *testing.T) {
	schema := compileSchema(t, "work-request-v1.schema.json")
	many := make([]string, 2*MaxTags+1)
	for i := range many {
		many[i] = strings.Repeat("t", i+1)
	}
	for name, tc := range map[string]struct {
		tags []string
		ok   bool
	}{
		"plain":            {[]string{"papio", "lit-review"}, true},
		"comma and colon":  {[]string{"Smith, J.", "from-watch:3", "papio-2026"}, true},
		"multibyte bound":  {[]string{strings.Repeat("字", MaxTagRunes)}, true},
		"full list":        {many[:2*MaxTags], true},
		"too long":         {[]string{strings.Repeat("字", MaxTagRunes+1)}, false},
		"too many":         {many, false},
		"empty":            {[]string{""}, false},
		"blank":            {[]string{"  "}, false},
		"newline":          {[]string{"a\nb"}, false},
		"escape":           {[]string{"a\x1b[31m"}, false},
		"reserved":         {[]string{"papio:needs-action"}, false},
		"reserved, spaced": {[]string{" Papio:mine"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"schema_version": WorkRequestSchemaVersion, "request_id": "req-12345678",
				"identifiers": map[string]string{"doi": "10.1000/x"}, "tags": tc.tags,
			})
			if err != nil {
				t.Fatal(err)
			}
			doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			_, goErr := DecodeWorkRequest(raw)
			if schemaErr := schema.Validate(doc); (goErr == nil) != tc.ok || (schemaErr == nil) != tc.ok {
				t.Fatalf("Go = %v, schema = %v; want both ok = %v", goErr, schemaErr, tc.ok)
			}
		})
	}
}
