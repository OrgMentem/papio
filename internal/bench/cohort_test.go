// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bench

import (
	"strings"
	"testing"
)

func validCohortJSON() string {
	return `{
		"schema_version": "papio-bench-cohort/1",
		"id": "test-cohort",
		"works": [
			{"key": "work-a", "request": {"doi": "10.1000/a"}, "expected_class": "autonomous_ready"}
		]
	}`
}

func TestDecodeCohortAcceptsAValidDocument(t *testing.T) {
	c, err := DecodeCohort(strings.NewReader(validCohortJSON()))
	if err != nil {
		t.Fatalf("DecodeCohort: %v", err)
	}
	if c.ID != "test-cohort" || len(c.Works) != 1 || c.Works[0].Key != "work-a" {
		t.Fatalf("decoded cohort = %+v", c)
	}
}

func TestDecodeCohortRejectsUnknownFields(t *testing.T) {
	doc := `{
		"schema_version": "papio-bench-cohort/1",
		"id": "test-cohort",
		"works": [{"key": "a", "request": {"doi": "10.1000/a"}, "expected_class": "autonomous_ready"}],
		"unexpected_field": true
	}`
	if _, err := DecodeCohort(strings.NewReader(doc)); err == nil {
		t.Fatal("DecodeCohort with an unknown top-level field succeeded, want an error")
	}
}

func TestDecodeCohortRejectsUnknownRequestField(t *testing.T) {
	doc := `{
		"schema_version": "papio-bench-cohort/1",
		"id": "test-cohort",
		"works": [{"key": "a", "request": {"doi": "10.1000/a", "expected_provider": "unpaywall"}, "expected_class": "autonomous_ready"}]
	}`
	if _, err := DecodeCohort(strings.NewReader(doc)); err == nil {
		t.Fatal("DecodeCohort with an expected_provider field succeeded, want an error — a request must never carry an expected provider or route")
	}
}

func TestDecodeCohortRejections(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{
			name: "no works",
			doc:  `{"schema_version": "papio-bench-cohort/1", "id": "x", "works": []}`,
		},
		{
			name: "duplicate keys",
			doc: `{"schema_version": "papio-bench-cohort/1", "id": "x", "works": [
		{"key": "a", "request": {"doi": "10.1000/a"}, "expected_class": "autonomous_ready"},
		{"key": "a", "request": {"doi": "10.1000/b"}, "expected_class": "autonomous_ready"}
	]}`,
		},
		{
			name: "request with no identity",
			doc: `{"schema_version": "papio-bench-cohort/1", "id": "x", "works": [
		{"key": "a", "request": {}, "expected_class": "autonomous_ready"}
	]}`,
		},
		{
			name: "unknown expected class",
			doc: `{"schema_version": "papio-bench-cohort/1", "id": "x", "works": [
		{"key": "a", "request": {"doi": "10.1000/a"}, "expected_class": "probably_fine"}
	]}`,
		},
		{
			name: "wrong schema version",
			doc:  `{"schema_version": "papio-bench-cohort/2", "id": "x", "works": [{"key": "a", "request": {"doi": "10.1000/a"}, "expected_class": "autonomous_ready"}]}`,
		},
		{
			name: "empty cohort id",
			doc:  `{"schema_version": "papio-bench-cohort/1", "id": "", "works": [{"key": "a", "request": {"doi": "10.1000/a"}, "expected_class": "autonomous_ready"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeCohort(strings.NewReader(tc.doc)); err == nil {
				t.Fatalf("DecodeCohort(%s) succeeded, want an error", tc.name)
			}
		})
	}
}

func TestDecodeCohortAcceptsEveryClosedExpectedClass(t *testing.T) {
	for _, class := range []ExpectedClass{AutonomousReady, ReadyAfterHumanBoundary, HonestUnavailable, IdentityReview} {
		doc := `{"schema_version": "papio-bench-cohort/1", "id": "x", "works": [
			{"key": "a", "request": {"doi": "10.1000/a"}, "expected_class": "` + string(class) + `"}
		]}`
		if _, err := DecodeCohort(strings.NewReader(doc)); err != nil {
			t.Fatalf("DecodeCohort with expected_class %q: %v", class, err)
		}
	}
}

func TestDecodeCohortExpectedCitation(t *testing.T) {
	for _, tc := range []struct {
		name, request, expected string
		ok                      bool
	}{
		{"completes an identifier", `{"doi": "10.1000/a"}`, `{"title": "T", "authors": ["A. Author"], "year": 2024}`, true},
		{"completes a title", `{"title": "T"}`, `{"authors": ["A. Author"], "year": 2024}`, true},
		{"repeats the title", `{"title": "T"}`, `{"title": "U"}`, false},
		{"repeats the year", `{"title": "T", "year": 2024}`, `{"year": 2023}`, false},
		{"no title anywhere", `{"doi": "10.1000/a"}`, `{"authors": ["A. Author"], "year": 2024}`, false},
		{"blank author", `{"doi": "10.1000/a"}`, `{"title": "T", "authors": [" "]}`, false},
		{"identifier is not a citation field", `{"doi": "10.1000/a"}`, `{"title": "T", "doi": "10.1000/b"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := `{"schema_version": "papio-bench-cohort/1", "id": "x", "works": [{"key": "a", "request": ` + tc.request +
				`, "expected_class": "autonomous_ready", "expected_citation": ` + tc.expected + `}]}`
			c, err := DecodeCohort(strings.NewReader(doc))
			if (err == nil) != tc.ok {
				t.Fatalf("DecodeCohort error = %v, want ok %v", err, tc.ok)
			}
			if !tc.ok {
				return
			}
			got := c.Works[0].Citation()
			if got.DOI != c.Works[0].Request.DOI || got.Title != "T" || len(got.Authors) != 1 || got.Year != 2024 {
				t.Fatalf("Citation() = %+v", got)
			}
		})
	}
}

func TestDecodeCohortRejectsTrailingContent(t *testing.T) {
	doc := validCohortJSON() + `{"garbage": true}`
	if _, err := DecodeCohort(strings.NewReader(doc)); err == nil {
		t.Fatal("DecodeCohort with trailing content succeeded, want an error")
	}
}

func TestLoadCohortRejectsMissingFile(t *testing.T) {
	if _, err := LoadCohort("testdata/does-not-exist.json"); err == nil {
		t.Fatal("LoadCohort of a missing file succeeded, want an error")
	}
}
