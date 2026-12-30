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

func TestReviewEvidenceBundleByline(t *testing.T) {
	const title = "River sediment transport in spring"
	const names = "Ada Marlowe1 and Jo Quillfeather2"
	const id = "DOI: 10.1000/request\n"
	const notice = "Corrigendum\nDOI: 10.1000/notice\nOriginal article: 10.1000/request\n"
	const article = "Research article\nRiver sediment\ntransport in spring\n" + names + "\n" + id + "Abstract\nprivate body\n"
	target := work.Work{Title: title, DOI: "10.1000/request", Authors: []string{"Ada Marlowe", "Quillfeather, Jo"}}
	for _, tc := range []struct {
		name, tail, hint string
	}{
		{"article after decoys", "References\n" + article + "\f" +
			"Coastal erosion in summer\n" + names + "\n" + id + "\f" +
			"Marlowe (2002)\n" + title + "\nBen Thistlewood\n" + id + "Abstract\n" + names + "\f" + article,
			"Page 5 shows the requested title and DOI; 2 of 2 author names found in the byline"},
		{"one author in references", title + "\nAda Marlowe\n" + id + "References\nJo Quillfeather\n",
			"Page 2 shows the requested title and DOI; 1 of 2 author names found in the byline"},
		{"DOI below abstract", title + "\nAda Marlowe\nAbstract: Jo Quillfeather\n" + id,
			"Page 2 shows the requested title and DOI; 1 of 2 author names found in the byline"},
		{"name only in inline abstract", title + "\nBen Thistlewood\n" + id + "Abstract  We extend Ada Marlowe’s method\n", ""},
		{"name only in inline keywords", title + "\nBen Thistlewood\n" + id + "KEYWORDS—Marlowe\n", ""},
		{"byline before inline heading", title + "\nAda Marlowe\tAbstract We extend Jo Quillfeather’s method\n" + id,
			"Page 2 shows the requested title and DOI; 1 of 2 author names found in the byline"},
		{"DOI in references after abstract", title + "\nAda Marlowe\nAbstract  Private text\nReferences\n" + id, ""},
		{"only in bibliography", "Bibliography:\n" + article, ""},
		{"only under numbered references", "3. References\n" + article, ""},
		{"only under section references", "Section 6: References\n" + article, ""},
		{"only under selected references", "3. SELECTED REFERENCES:\n" + article, ""},
		{"only under qualified references", "Notes and References\n" + article, ""},
		{"only under qualified bibliography", "Bibliography (continued)\n" + article, ""},
		{"only after wide gap", "Journal name  Works cited:\t" + article, ""},
		{"DOI only in references", title + "\n" + names + "\nReferences\n" + id, ""},
		{"wrong authors", title + "\nBen Thistlewood\n" + id, ""},
		{"different subtitle", title + ": an update\n" + names + "\n" + id, ""},
		{"wrapped subtitle", title + ":\nA Replication\n" + names + "\n" + id, ""},
		{"supplement", "Supplementary information\n" + article, ""},
		{"second correction", "Erratum\n" + article, ""},
		{"competing DOI", "10.1000/other\n" + article, ""},
		{"wrapped competitor", "10.1000/other-\npart\n" + article, ""},
		{"other slash count", strings.Replace(article, "/request", "//request", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := notice + "\f" + tc.tail
			report := ValidationReport{
				Structural: StructuralReport{Pages: 1 + strings.Count(text, "\f")},
				Text:       TextReport{Excerpt: text, Chars: int64(len(text))},
				Identity:   MatchIdentity(text, target),
			}
			veto := CheckConclusiveIdentityOf(text, target, []string{target.DOI})
			got := ReviewEvidence(target, report, veto)
			if got.Reason != "ambiguous_doi" || !strings.Contains(got.Detail, "corrigendum lists 2 DOIs") ||
				!strings.Contains(got.Detail, "Check for the full article") || !strings.Contains(got.Detail, tc.hint) ||
				strings.Contains(got.Detail, "Page ") != (tc.hint != "") || strings.Contains(got.Detail, "…") ||
				utf8.RuneCountInString(got.Detail) > 200 || utf8.RuneCountInString(got.TitleMatch) > 200 {
				t.Fatalf("bundle evidence: %+v", got)
			}
			encoded, err := json.Marshal(got)
			if err != nil || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "Marlowe") ||
				strings.Contains(string(encoded), "Quillfeather") || strings.Contains(string(encoded), "Thistlewood") {
				t.Fatalf("copied document or byline: %s, %v", encoded, err)
			}
		})
	}
}

func TestReviewEvidenceRetractionWithSeveralDOIs(t *testing.T) {
	target := work.Work{DOI: "10.1000/request"}
	for _, tc := range []struct{ marker, title string }{
		{"Retraction of", "a private prior report"},
		{"Retraction note", "a private prior report"},
		{"Retracted article", "a private prior report"},
		{"Retraction of", "Abstract Paintings"},
	} {
		text := tc.marker + " " + tc.title + "\n10.1000/notice\n10.1000/request\n"
		report := ValidationReport{Text: TextReport{Excerpt: text}, Identity: MatchIdentity(text, target)}
		got := ReviewEvidence(target, report, CheckConclusiveIdentityOf(text, target, []string{target.DOI}))
		if got.Reason != "ambiguous_doi" || !strings.Contains(got.Detail, strings.ToLower(tc.marker)) ||
			!strings.Contains(got.Detail, "2 DOIs") || strings.Contains(got.Detail, "private") || strings.Contains(got.Detail, "Paintings") ||
			strings.Contains(got.Detail, "correction") {
			t.Errorf("%q: %+v", tc, got)
		}
	}
}

func TestReviewEvidenceOrdinaryAmbiguity(t *testing.T) {
	target := work.Work{Title: "River sediment transport in spring", DOI: "10.1000/request"}
	for _, first := range []string{
		"Publisher cover sheet", "Erratum to this article is available elsewhere", "Comment on the recent survey",
		"Cover sheet\nReferences\nCorrigendum", "Cover sheet\nReferences\nRetraction of a prior report",
		"Cover sheet\nAbstract  Retraction of a prior report",
		"Cover sheet\n1  References\nRetraction of Abstract Paintings",
		"Cover sheet\n1. Abstract: Retraction of Abstract Paintings",
	} {
		text := first + "\n10.1000/other\n10.1000/request\n\f" + target.Title + "\n10.1000/request\n"
		report := ValidationReport{Text: TextReport{Excerpt: text}, Identity: MatchIdentity(text, target)}
		got := ReviewEvidence(target, report, CheckConclusiveIdentityOf(text, target, []string{target.DOI}))
		if got.Reason != "ambiguous_doi" || !strings.Contains(got.Detail, "Several DOIs") ||
			!strings.Contains(got.Detail, "Page 2") || strings.Contains(got.Detail, "corrigendum") ||
			strings.Contains(got.Detail, "correction") || strings.Contains(got.Detail, "retraction") {
			t.Errorf("%q: %+v", first, got)
		}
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

func TestReviewEvidenceSlashBeforeLaterArticle(t *testing.T) {
	target := work.Work{Title: "River sediment transport in spring", DOI: "10.1000/request", Authors: []string{"Ada Marlowe"}}
	text := "10.1000//request\n\f" + target.Title + "\nAda Marlowe\n" + target.DOI + "\n"
	report := ValidationReport{Text: TextReport{Excerpt: text}, Identity: MatchIdentity(text, target)}
	veto := CheckConclusiveIdentityOf(text, target, []string{target.DOI})
	got := ReviewEvidence(target, report, veto)
	if got.Reason != "ambiguous_doi" || !strings.HasPrefix(got.Detail, "Check the slash count") ||
		!strings.Contains(got.TitleMatch, "Page 2") || !strings.Contains(got.TitleMatch, "1 of 1 author names") {
		t.Fatalf("missing slash warning or page evidence: %+v", got)
	}
}

func TestReviewEvidenceForeignYear(t *testing.T) {
	const title = "River sediment transport in spring"
	const names = "Ada Marlowe and Jo Quillfeather"
	target := work.Work{Title: title, Authors: []string{"Ada Marlowe", "Quillfeather, Jo"}, Year: 2002, DOI: "10.1000/request"}
	for _, tc := range []struct {
		name, front, years  string
		agreement, conflict bool
	}{
		{"different year", title + "\n" + names + "\n2005", "2005", true, true},
		{"same year also present", title + "\n" + names + "\n2005 2002", "2005, 2002", false, false},
		{"year only in DOI", title + "\n" + names, "", false, false},
		{"year only in references", title + "\n" + names + "\nReferences\n2005", "", false, false},
		{"names only in references", title + "\n2005\nReferences\n" + names, "2005", false, true},
		{"names and year in abstract", title + "\nBen Thistlewood\nAb-\nstract  " + names + " 2005", "", false, false},
		{"names only in keywords", title + "\n2005\nKeyword: " + names, "2005", false, true},
		{"name only before title", "Marlowe (2005)\n" + title + "\nBen Thistlewood", "2005", false, true},
		{"other title", "Coastal erosion in summer\n" + names + "\n2005", "2005", false, true},
		{"same words in other order", "Spring transport in river sediment\n" + names + "\n2005", "2005", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "DOI: 10.1000/other.2010\n" + tc.front + "\n"
			report := ValidationReport{Text: TextReport{Excerpt: text}, Identity: MatchIdentity(text, target)}
			got := ReviewEvidence(target, report, CheckConclusiveIdentityOf(text, target, []string{target.DOI}))
			if got.Reason != "foreign_doi" || !got.ForeignDOI || got.FoundYears != tc.years ||
				!strings.Contains(got.Detail, "not linked") || strings.Contains(got.Detail, "author name match") != tc.agreement ||
				strings.Contains(got.Detail, "different year") != tc.conflict || !strings.Contains(got.Detail, "citation") ||
				strings.Contains(got.Detail, "version") || strings.Contains(got.Detail, "related") || strings.Contains(got.Detail, "…") {
				t.Fatalf("foreign DOI evidence: %+v", got)
			}
		})
	}
}

func TestReviewEvidenceSectionWordsInTitle(t *testing.T) {
	for _, section := range []struct{ heading, subject string }{
		{"Abstract", "Abstract Art"},
		{"References", "Bibliographic References"},
		{"Keywords", "Search Keywords"},
		{"Keyword", "Keyword Selection"},
	} {
		title := "The Economics of " + section.subject
		target := work.Work{Title: title, Authors: []string{"Ada Marlowe"}, Year: 2002, DOI: "10.1000/request"}
		for _, tc := range []struct {
			front string
			agree bool
		}{
			{title + "\nAda Marlowe\n2005", true},
			{"The Economics of\n" + section.subject + "\nAda Marlowe\n2005", true},
			{title + "\nBen Thistlewood\n" + section.heading + ": Ada Marlowe 2005", false},
			{section.heading + "\n" + title + "\nAda Marlowe\n2005", false},
		} {
			text := tc.front + "\nDOI: 10.1000/other\n"
			report := ValidationReport{Text: TextReport{Excerpt: text}, Identity: MatchIdentity(text, target)}
			got := ReviewEvidence(target, report, CheckConclusiveIdentityOf(text, target, []string{target.DOI}))
			if got.Reason != "foreign_doi" || (got.FoundYears == "2005") != tc.agree ||
				strings.Contains(got.Detail, "author name match") != tc.agree || strings.Contains(got.Detail, "different year") != tc.agree {
				t.Errorf("%q: %+v", tc.front, got)
			}
		}
	}
}

func TestReviewEvidenceTitleLocation(t *testing.T) {
	target := work.Work{Title: "River sediment transport in spring", Authors: []string{"Ada Marlowe"}}
	for _, tc := range []struct {
		name, text, counts, hint string
		ocr                      bool
	}{
		{"all words but no line", "Spring transport in river sediment\nAda Marlowe", "4 of 4", "word order and subtitle", false},
		{"words in references", "River ecology\nAda Marlowe\fReferences\nRiver sediment transport in spring", "1 of 4", "only outside the front matter", false},
		{"OCR takes precedence", "Spring transport in river sediment\nAda Marlowe", "4 of 4", "OCR can misread", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := ValidationReport{Text: TextReport{Excerpt: tc.text, OCRUsed: tc.ocr}, Identity: MatchIdentity(tc.text, target)}
			got := ReviewEvidence(target, report, ConclusiveIdentity{})
			if got.Reason != "title_mismatch" || !strings.Contains(got.TitleMatch, "No matching title line") ||
				!strings.Contains(got.TitleMatch, tc.counts) || !strings.Contains(got.Detail, tc.hint) {
				t.Fatalf("title evidence: %+v", got)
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
