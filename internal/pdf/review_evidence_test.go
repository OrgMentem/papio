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

func TestReviewEvidenceCoverCorpus(t *testing.T) {
	const title = "River sediment transport in spring"
	const cover = "Publisher cover sheet\n10.1000/cover\n"
	const article = "RIVER SEDIMENT\ntransport in spring\nhttps://doi.org/10.1000/REQUEST\n"
	target := work.Work{Title: title, DOI: "10.1000/request"}
	for _, tc := range []struct {
		name, tail, hint string
		pages            int
		ocr, sparse      bool
	}{
		{"wrapped title", article, "Page 2", 2, false, false},
		{"skip second notice", "Erratum\n" + article + "\f" + article, "Page 3", 3, false, false},
		{"notice alone", "Erratum\n" + article, "", 2, false, false},
		{"longer DOI", strings.Replace(article, "REQUEST", "REQUEST+data", 1), "", 2, false, false},
		{"encoded suffix", strings.Replace(article, "REQUEST", "REQUEST%2Fsupplement", 1), "", 2, false, false},
		{"prefix beside exact DOI", article + "10.1000/request+data\n", "", 2, false, false},
		{"wrong subtitle", strings.Replace(article, "spring", "winter", 1), "", 2, false, false},
		{"inconsistent page count", article, "", 1, false, false},
		{"OCR", article, "", 2, true, false},
		{"sparse", article, "", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := cover + "\f" + tc.tail
			report := ValidationReport{
				Structural: StructuralReport{Pages: tc.pages},
				Text:       TextReport{Excerpt: text, Chars: int64(len(text)), OCRUsed: tc.ocr, NeedsReview: tc.sparse},
				Identity:   MatchIdentity(text, target),
			}
			veto := CheckConclusiveIdentityOf(text, target, []string{target.DOI})
			got := ReviewEvidence(target, report, veto)
			if !veto.Blocks() || got.Reason != "foreign_doi" || !strings.Contains(got.Detail, "not linked") ||
				strings.Contains(got.Detail, "Page ") != (tc.hint != "") || !strings.Contains(got.Detail, tc.hint) {
				t.Fatalf("veto %+v, evidence %+v", veto, got)
			}
		})
	}
}

func TestReviewEvidenceMetadataAndQuality(t *testing.T) {
	target := work.Work{DOI: "10.1000/request"}
	for _, tc := range []struct{ value, hint string }{
		{"https://doi.org/10.1000%2FREQUEST", "lists the requested DOI"},
		{"https://doi.org/10.1000/request?download=1", "lists the requested DOI"},
		{"https://dx.doi.org/10.1000/request#page=2", "lists the requested DOI"},
		{"10.1000/request#2", "lists a different DOI"},
		{"doi:10.1000//request", "lists a different DOI"},
		{"10.1000/request2", "lists a different DOI"},
		{"10.1000/private</id:identifier><id:identifier>10.1000/request", "requested DOI and another DOI"},
		{"private note about 10.1000/request", ""},
	} {
		fields := parseXMP(`<root xmlns:id="http://purl.org/dc/elements/1.1/"><id:identifier>` + tc.value + `</id:identifier></root>`)
		report := ValidationReport{
			Structural: StructuralReport{Pages: 12},
			Metadata:   fields,
			Text:       TextReport{NeedsReview: true},
			Identity:   IdentityDecision{Result: IdentityReview, Evidence: []string{"/private/path"}},
		}
		got := ReviewEvidence(target, report, ConclusiveIdentity{})
		if got.Reason != "no_text" || !strings.Contains(got.Text, "PDF pages: 12") ||
			!strings.Contains(got.Detail, "page image") || strings.Contains(got.Text+got.Detail, "private") ||
			strings.Contains(got.Text, "metadata") != (tc.hint != "") || !strings.Contains(got.Text, tc.hint) {
			t.Errorf("%q: %+v", tc.value, got)
		}
	}
}

func TestReviewEvidenceVetoExplainsMatcherPass(t *testing.T) {
	target := work.Work{DOI: "10.1000/request"}
	for _, tc := range []struct{ text, hint string }{
		{"10.1000//request", "slash count"},
		{"10.1000/request\n10.1000/other", "Several DOIs"},
	} {
		veto := CheckConclusiveIdentity(tc.text, []string{target.DOI})
		report := ValidationReport{
			Text:     TextReport{Excerpt: tc.text},
			Identity: IdentityDecision{Result: IdentityPass, Evidence: []string{"matched"}},
		}
		got := ReviewEvidence(target, report, veto)
		if got.Reason != "ambiguous_doi" || !strings.Contains(got.Detail, tc.hint) || strings.Contains(got.Detail, "matched") {
			t.Errorf("%q: %+v", tc.text, got)
		}
	}
}

func TestReviewEvidenceComparesCitationBesideDOIConflict(t *testing.T) {
	const title = "River sediment transport in spring"
	const doubled = "DOI: 10.1000//request\n"
	target := work.Work{DOI: "10.1000/request", Title: title, Authors: []string{"Ada Marlowe", "Quillfeather, Jo"}, Year: 2002}
	noAuthors := target
	noAuthors.Authors = nil
	for _, tc := range []struct {
		name, text, match, detail string
		target                    work.Work
		sparse                    bool
	}{
		{"agreement", doubled + "June 2002\n" + title + "\nAda Marlowe and Jo Quillfeather\nprivate body",
			"Requested title appears in the front matter; 2 of 2 author names found", "Title and author agree, but works can still differ.", target, false},
		{"requested year follows three others", doubled + "1997 1998 1999 2002\n" + title + "\nAda Marlowe\n",
			"1 of 2 author names found", "works can still differ", target, false},
		{"another year", doubled + "2011\n" + title + "\nAda Marlowe\n",
			"1 of 2 author names found", "Title and author agree, but the year does not.", target, false},
		{"no printed year", doubled + title + "\nAda Marlowe\n",
			"1 of 2 author names found", "works can still differ", target, false},
		{"other authors", doubled + title + "\nBen Thistlewood\n2002\n",
			"Requested title appears in the front matter; 0 of 2 author names found", "do not fully match", target, false},
		{"one similar surname", doubled + title + "\nAda Marlowes\n2002\n",
			"0 of 2 author names found", "do not fully match", target, false},
		{"other title", doubled + "Harbor ecology\nAda Marlowe\n2002\n",
			"No matching title line; 0 of 4 significant words found; 1 of 2 author names found", "do not fully match", target, false},
		{"no requested authors", doubled + title + "\nAda Marlowe\n2002\n",
			"Requested title appears in the front matter", "Different counts can identify different works.", noAuthors, false},
		{"unreliable text", doubled + "Harbor ecology\n",
			"0 of 2 author names found", "Different counts can identify different works.", target, true},
		{"several DOIs", doubled + "10.1000/other\n" + title + "\nAda Marlowe\n2002\n",
			"1 of 2 author names found", "Several DOIs", target, false},
		{"foreign DOI", "DOI: 10.1000/other\n" + title + "\nAda Marlowe\n2002\n",
			"1 of 2 author names found", "not linked", target, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			veto := CheckConclusiveIdentityOf(tc.text, tc.target, []string{tc.target.DOI})
			got := ReviewEvidence(tc.target, ValidationReport{
				Text:     TextReport{Excerpt: tc.text, Chars: int64(len(tc.text)), NeedsReview: tc.sparse},
				Identity: MatchIdentity(tc.text, tc.target),
			}, veto)
			if !veto.Blocks() || !strings.HasSuffix(got.TitleMatch, tc.match) || !strings.Contains(got.Detail, tc.detail) {
				t.Fatalf("veto %+v, evidence %+v", veto, got)
			}
			encoded, err := json.Marshal(got)
			if err != nil || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "Thistlewood") {
				t.Fatalf("summary copied PDF text: %s, %v", encoded, err)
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
