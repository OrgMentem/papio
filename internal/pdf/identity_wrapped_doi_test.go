// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"slices"
	"strings"
	"testing"

	"papio/internal/work"
)

// PLOS front matter wraps the citation DOI mid-token, so pdftotext renders
// "https://doi.org/10.1371/journal." then "pone.0187342" on the next line. The
// truncated prefix normalizes to a syntactically valid DOI naming no work, and
// reading it as "this document is a different paper" rejected every correct
// PLOS candidate in production (job_11a276a2ea8e, four sources, all rejected
// wrong_work against the very paper they had fetched).
func TestWrappedFrontMatterDOIIsReconstructed(t *testing.T) {
	target := work.Work{
		DOI:     "10.1371/journal.pone.0187342",
		Year:    2017,
		Title:   "Motor-based bodily self is selectively impaired in eating disorders",
		Authors: []string{"Campione"},
	}
	text := "RESEARCH ARTICLE\n\nMotor-based bodily self is selectively impaired\nin eating disorders\n" +
		"Giovanna Cristina Campione\n2017\n" +
		"Citation: Campione GC (2017) ... PLoS ONE 12(11):\ne0187342. https://doi.org/10.1371/journal.\npone.0187342\n"
	got := MatchIdentity(text, target)
	if got.Result != IdentityPass {
		t.Fatalf("result = %+v, want pass on the reconstructed DOI", got)
	}
}

// Reconstruction may only CONFIRM the requested DOI. A reassembled DOI is a
// guess about typesetting, so it must never be the thing that refuses a
// candidate: here the front matter reassembles into a different DOI while the
// title and author corroborate the target, and the wrong-work verdict must not
// come from the fused identifier.
func TestReconstructedDOINeverRefusesACandidate(t *testing.T) {
	target := work.Work{
		DOI:     "10.1371/journal.pone.0187342",
		Year:    2017,
		Title:   "Motor-based bodily self is selectively impaired in eating disorders",
		Authors: []string{"Campione"},
	}
	text := "RESEARCH ARTICLE\n\nMotor-based bodily self is selectively impaired\nin eating disorders\n" +
		"Giovanna Cristina Campione\n2017\n" +
		"Citation: Campione GC (2017) ... https://doi.org/10.1371/journal.\npone.0999999\n"
	if got := MatchIdentity(text, target); got.Result == IdentityReject {
		t.Fatalf("result = %+v, want no reject: a reassembled DOI is not refusal evidence", got)
	}
}

// A DOI that is simply the last thing on its line is COMPLETE. Fusing it with
// the first word of the following prose line invents an identifier no document
// contains — which is exactly what the PDF-grab sweep then filed a captured
// file under ("10.1234/grab.test" + "a" = "10.1234/grab.testa").
func TestCompleteDOIAtLineEndDoesNotAbsorbTheNextLine(t *testing.T) {
	got := FrontMatterDOIs("Grab Fixture\nDOI: 10.1234/grab.test\nabstract follows here\n")
	if len(got) != 1 || got[0] != "10.1234/grab.test" {
		t.Fatalf("FrontMatterDOIs = %v, want exactly the printed DOI", got)
	}
}

// Reconstruction crosses exactly one line break. A blank line starts a new
// block, so fusing across it would invent a DOI from unrelated text.
func TestWrappedDOIDoesNotFuseAcrossABlankLine(t *testing.T) {
	got := FrontMatterDOIs("Citation: ... https://doi.org/10.1371/journal.\n\npone.0187342\n")
	for _, doi := range got {
		if doi == "10.1371/journal.pone.0187342" {
			t.Fatalf("FrontMatterDOIs = %v, want no DOI fused across the blank line", got)
		}
	}
}

// Blind identification must publish only what the document actually printed:
// neither the truncated prefix (a valid-looking DOI naming no work) nor the
// reconstruction (papio's own guess) may name a captured file.
func TestFrontMatterDOIsOmitsBothHalvesOfAWrappedDOI(t *testing.T) {
	if got := FrontMatterDOIs("Citation: ... https://doi.org/10.1371/journal.\npone.0187342\n"); len(got) != 0 {
		t.Fatalf("FrontMatterDOIs = %v, want nothing publishable from a wrapped DOI", got)
	}
}

func TestFrontMatterDOIsAtByteLimit(t *testing.T) {
	const (
		requested = "10.3389/fpsyg.2025.1668633"
		fragment  = "10.3389/fpsyg.2"
		foreign   = "10.1000/other.1"
		short     = "10.1000/abc1"
		long      = "10.1000/abc12"
	)
	atLimit := func(head, tail string) string {
		return head + strings.Repeat(" ", identityFrontMatterBytes-len(head)-len(tail)) + tail
	}
	for _, tc := range []struct {
		name    string
		text    string
		bound   string
		want    []string
		verdict string
	}{
		{"complete copy before cut", atLimit("DOI: "+requested+"\n", "doi: "+fragment) + requested[len(fragment):], requested, []string{requested}, VetoCompatible},
		{"foreign DOI before cut", atLimit("DOI: "+foreign+"\n", "doi: "+fragment) + requested[len(fragment):], requested, []string{foreign}, VetoForeign},
		{"short document ends with DOI", "DOI: " + short, short, []string{short}, VetoCompatible},
		{"newline before cut", atLimit("Title\n", "DOI: "+short+"\n") + "Abstract", short, []string{short}, VetoCompatible},
		{"first page ends at limit", atLimit("Title\n", "DOI: "+short) + "\fSecond page", short, []string{short}, VetoCompatible},
		{"both overlapping DOIs complete", "DOI: " + short + "\nDOI: " + long + "\n", long, []string{short, long}, VetoAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FrontMatterDOIs(tc.text); !slices.Equal(got, tc.want) {
				t.Fatalf("FrontMatterDOIs = %v, want %v", got, tc.want)
			}
			if got := CheckConclusiveIdentity(tc.text, []string{tc.bound}); got.Verdict != tc.verdict {
				t.Fatalf("verdict = %+v, want %s", got, tc.verdict)
			}
		})
	}
}

func TestMatchIdentityDoesNotMatchDOICutAtByteLimit(t *testing.T) {
	const printed = "DOI: 10.1000/foreign\n"
	for _, suffix := range []string{"DOI: 10.1000/abc.1", "DOI: 10.1000/abc.\n1"} {
		text := printed + strings.Repeat(" ", identityFrontMatterBytes-len(printed)-len(suffix)) + suffix + "2\n"
		got := MatchIdentity(text, work.Work{DOI: "10.1000/abc.1"})
		if got.Result != IdentityReject || !got.ForeignDOI {
			t.Fatalf("window ends with %q: result = %+v, want reject on the complete foreign DOI", suffix, got)
		}
	}
}

func TestDocumentDOIsKeepsSICIPunctuation(t *testing.T) {
	const sici = "10.1002/(SICI)1097-4636(199706)35:4<525::AID-JBM14>3.0.CO;2-E"
	matchable, conclusive := documentDOIs("DOI: "+sici+"\nAbstract text", false)
	want := strings.ToLower(sici)
	if len(matchable) != 1 || matchable[0] != want || len(conclusive) != 1 || conclusive[0] != want {
		t.Fatalf("matchable=%v conclusive=%v, want only %q", matchable, conclusive, want)
	}
	m, _ := documentDOIs("<a>10.1000/abc.def</a> x", false)
	if len(m) != 1 || m[0] != "10.1000/abc.def" {
		t.Fatalf("closing markup captured: %v", m)
	}
}

func TestDocumentDOIsStopsBeforeReferenceMarkersAndMarkup(t *testing.T) {
	for _, text := range []string{"DOI: 10.1000/example[1] cited", "10.1000/example<sup>1</sup> cited", "10.1000/example</b>"} {
		m, _ := documentDOIs(text, false)
		if len(m) != 1 || m[0] != "10.1000/example" {
			t.Fatalf("%q -> %v, want 10.1000/example", text, m)
		}
	}
}
