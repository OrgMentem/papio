// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"papio/internal/work"
)

func TestReviewEvidenceCompoundNotice(t *testing.T) {
	target := work.Work{Title: "River sediment transport in spring", DOI: "10.1000/request"}
	const notice = "Corrigendum\nDOI: 10.1000/notice\nOriginal article: 10.1000/request\n"
	const article = "Research Article\nRiver sediment transport in spring\nDOI: 10.1000/request\nprivate body"
	for _, tc := range []struct {
		name, tail, hint string
	}{
		{"article after notice", "\fCorrigendum\fCorrigendum\fCorrigendum\f" + article, "Page 5"},
		{"blank leaf counts", "\f\f" + article, "Page 3"},
		{"notice only", "", ""},
		{"different article", "\f" + article + "\n10.1000/other", ""},
		{"different pages", "\f" + target.Title + "\f" + target.DOI, ""},
		{"different slash run", "\f" + strings.Replace(article, "/request", "//request", 1), ""},
		{"cut DOI", "\f" + target.Title + "\n" + target.DOI, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := notice + tc.tail
			report := ValidationReport{Text: TextReport{Excerpt: text}, Identity: MatchIdentity(text, target)}
			veto := CheckConclusiveIdentityOf(text, target, []string{target.DOI})
			got := ReviewEvidence(target, report, veto)
			if report.Identity.Result != IdentityReview || got.Reason != "ambiguous_doi" ||
				!strings.Contains(got.Detail, "corrigendum") || strings.Contains(got.Detail, "private") ||
				strings.Contains(got.Detail, "Page ") != (tc.hint != "") || !strings.Contains(got.Detail, tc.hint) {
				t.Fatalf("identity %s, evidence %+v", report.Identity.Result, got)
			}
		})
	}
}

func TestReviewEvidenceDescribesTheDoubtWithoutTheExcerpt(t *testing.T) {
	target := work.Work{DOI: "10.1000/request", Title: "River sediment transport in spring", Year: 2024}
	for _, tc := range []struct {
		reason string
		text   TextReport
	}{
		{"foreign_doi", TextReport{Chars: 80, Excerpt: "DOI: 10.2307/12345\n2023\nprivate body"}},
		{"ambiguous_doi", TextReport{Chars: 82, Excerpt: "10.1000/request\n10.1000/other\nprivate body"}},
		{"title_mismatch", TextReport{Chars: 90, Excerpt: "River sediment transport in tidal basins\n2023\nprivate body"}},
		{"no_text", TextReport{NeedsReview: true}},
		{"low_text", TextReport{NeedsReview: true, OCRUsed: true, Chars: 12, Excerpt: "private body"}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			identity := MatchIdentity(tc.text.Excerpt, target)
			if tc.text.NeedsReview {
				identity = IdentityDecision{Result: IdentityReview, Evidence: []string{"converter: /private/local.pdf"}}
			}
			veto := CheckConclusiveIdentityOf(tc.text.Excerpt, target, []string{target.DOI})
			got := ReviewEvidence(target, ValidationReport{Text: tc.text, Identity: identity}, veto)
			if got.Reason != tc.reason || got.RequestedTitle != target.Title || got.RequestedDOI != target.DOI || got.RequestedYear != "2024" {
				t.Fatalf("review = %+v", got)
			}
			switch tc.reason {
			case "foreign_doi":
				if !got.ForeignDOI || got.FoundDOI != "10.2307/12345" {
					t.Fatalf("missing DOI conflict: %+v", got)
				}
			case "title_mismatch":
				if !strings.Contains(got.TitleMatch, "3 of 4") || got.FoundYears != "2023" {
					t.Fatalf("missing title comparison: %+v", got)
				}
			case "low_text":
				if !got.OCRUsed || !strings.Contains(got.Text, "12 characters") {
					t.Fatalf("missing sparse OCR: %+v", got)
				}
			}
			encoded, err := json.Marshal(got)
			if err != nil || strings.Contains(string(encoded), "private") {
				t.Fatalf("unsafe summary = %s, %v", encoded, err)
			}
		})
	}
	long := "\x1b\n" + strings.Repeat("本", 400)
	got := ReviewEvidence(work.Work{Title: long}, ValidationReport{}, ConclusiveIdentity{})
	if !utf8.ValidString(got.RequestedTitle) || utf8.RuneCountInString(got.RequestedTitle) > 200 || strings.ContainsAny(got.RequestedTitle, "\x1b\n") {
		t.Fatalf("unbounded or unsafe title: %q", got.RequestedTitle)
	}
}
