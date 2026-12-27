// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundleComponentSchema(t *testing.T) {
	schema := compileSchema(t, "acquisition-bundle-v3.schema.json")
	doc := readFixture(t, "valid", "acquisition-bundle-v3-components.json").(map[string]any)
	if err := schema.Validate(doc); err != nil {
		t.Fatal(err)
	}
	components := doc["components"].([]any)
	supplement := components[1].(map[string]any)
	for key, value := range map[string]any{
		"role": "main", "path": "../supplement.pdf", "source_url": "https://example.test/",
		"mime": "text/html", "size_bytes": 0, "identity": "pass",
	} {
		before, present := supplement[key]
		supplement[key] = value
		if err := schema.Validate(doc); err == nil {
			t.Errorf("published schema accepted %s = %v on a supplement", key, value)
		}
		if present {
			supplement[key] = before
		} else {
			delete(supplement, key)
		}
	}
}

func TestBundleComponentManifestIntegrity(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), "acquisition-bundle-v3-components.json"))
	if err != nil {
		t.Fatal(err)
	}
	base, err := DecodeAcquisitionBundle(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*AcquisitionBundle)
	}{
		{"downgrade", func(b *AcquisitionBundle) { b.SchemaVersion = AcquisitionBundleSchemaVersionV2 }},
		{"absent", func(b *AcquisitionBundle) { b.Components = nil }},
		{"main only", func(b *AcquisitionBundle) { b.Components = b.Components[:1] }},
		{"wrong main size", func(b *AcquisitionBundle) { b.Components[0].SizeBytes++ }},
		{"second main", func(b *AcquisitionBundle) { b.Components[1].Role = "main" }},
		{"other role", func(b *AcquisitionBundle) { b.Components[1].Role = "html_fulltext" }},
		{"duplicate", func(b *AcquisitionBundle) { b.Components = append(b.Components, b.Components[1]) }},
		{"wrong path", func(b *AcquisitionBundle) { b.Components[1].Path = b.Artifact.Path }},
		{"traversal", func(b *AcquisitionBundle) { b.Components[1].Path = "../outside.pdf" }},
		{"not PDF", func(b *AcquisitionBundle) { b.Components[1].MIME = "text/html" }},
		{"disagreeing shared file", func(b *AcquisitionBundle) {
			b.Components[1] = b.Components[0]
			b.Components[1].Role = "appendix"
			b.Components[1].PageCount++
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := *base
			b.Components = append([]BundleComponent(nil), base.Components...)
			tc.edit(&b)
			// A producer can recompute a digest over a malformed manifest.
			var err error
			b.ProvenanceDigest, err = b.ComputeProvenanceDigest()
			if err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeAcquisitionBundle(wire); err == nil {
				t.Fatalf("accepted invalid component manifest: %s", wire)
			}
		})
	}
	changed := strings.Replace(string(data), `"role": "supplement"`, `"role": "appendix"`, 1)
	if _, err := DecodeAcquisitionBundle([]byte(changed)); err == nil || !strings.Contains(err.Error(), "provenance_digest") {
		t.Fatalf("changed role with stale digest: %v", err)
	}
}
