// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cite

import (
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/work"
)

func article() Record {
	return FromWork(work.Work{
		Title:     "  The perils of plurality rule  ",
		Authors:   []string{"Joshua Holzer", "  ", "Ada Lovelace"},
		Year:      2022,
		Container: "PLOS ONE",
		DOI:       "10.1371/journal.pone.0262026",
		PMID:      "35051190",
	})
}

func TestFromWorkExportsOnlyKnownValues(t *testing.T) {
	r := FromWork(work.Work{Title: "Bare title"})
	payload, err := CSLJSON([]Record{r})
	if err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	if err := json.Unmarshal(payload, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	for _, forbidden := range []string{"issued", "author", "container-title", "DOI", "ISBN", "custom", "abstract"} {
		if _, ok := items[0][forbidden]; ok {
			t.Fatalf("CSL item carries %q for a title-only work: absent values must be omitted, never invented", forbidden)
		}
	}
}

func TestIdentityDistinguishesISBNAndOpenAlexOnlyRecords(t *testing.T) {
	a := FromWork(work.Work{ISBN: "9780306406157"})
	b := FromWork(work.Work{ISBN: "9780131103627"})
	if a.Identity() == b.Identity() {
		t.Fatalf("distinct ISBN-only records share identity %q", a.Identity())
	}
	if got := a.Identity(); got != "isbn:9780306406157" {
		t.Fatalf("ISBN identity = %q", got)
	}
	oa := FromWork(work.Work{OpenAlex: "W1"})
	ob := FromWork(work.Work{OpenAlex: "W2"})
	if oa.Identity() == ob.Identity() {
		t.Fatalf("distinct OpenAlex-only records share identity %q", oa.Identity())
	}
	kept, collapsed := Dedupe([]Record{a, b, oa, ob, a})
	if len(kept) != 4 || collapsed != 1 {
		t.Fatalf("Dedupe kept %d collapsed %d, want 4 and 1", len(kept), collapsed)
	}
}

func TestBibTeXEmitsDOIAndEprintVerbatim(t *testing.T) {
	out := string(BibTeX([]Record{{DOI: "10.1007/978-3-319-24574-4_28", ArXiv: "hep-th/9901001_v#1"}}))
	for _, want := range []string{"doi = {10.1007/978-3-319-24574-4_28}", "eprint = {hep-th/9901001_v#1}"} {
		if !strings.Contains(out, want) {
			t.Fatalf("BibTeX missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, `\`) {
		t.Fatalf("verbatim fields were escaped:\n%s", out)
	}
}

func TestIdentityFallsBackDOIThenPMIDThenArXivThenMeta(t *testing.T) {
	for _, test := range []struct {
		name string
		r    Record
		want string
	}{
		{name: "doi wins", r: Record{DOI: "10.1/X", PMID: "1", ArXiv: "2401.1"}, want: "doi:10.1/x"},
		{name: "pmid next", r: Record{PMID: "35051190", ArXiv: "2401.1"}, want: "pmid:35051190"},
		{name: "arxiv next", r: Record{ArXiv: "2401.12345v2"}, want: "arxiv:2401.12345v2"},
		{name: "meta last", r: Record{Title: "A Title!", Authors: []string{"Ada Lovelace"}, Year: 2020}, want: "meta:a title|ada lovelace|2020"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.r.Identity(); got != test.want {
				t.Fatalf("Identity = %q, want %q", got, test.want)
			}
		})
	}
}

func TestKeyIsStableAcrossTitleCorrections(t *testing.T) {
	a := article()
	b := article()
	b.Title = "The Perils of Plurality Rule?" // corrected casing/punctuation
	if a.Key() != b.Key() {
		t.Fatalf("keys %q vs %q: a DOI-identified record's key must survive a title correction", a.Key(), b.Key())
	}
	if !strings.HasPrefix(a.Key(), "holzer-2022-perils-") {
		t.Fatalf("key = %q, want firstauthor-year-titleword prefix", a.Key())
	}
}

func TestDedupeKeepsFirstOccurrenceInScopeOrder(t *testing.T) {
	first := article()
	duplicate := article()
	duplicate.Title = "Different title, same DOI"
	other := Record{Title: "Another work", ArXiv: "2401.12345"}
	kept, collapsed := Dedupe([]Record{first, duplicate, other})
	if len(kept) != 2 || collapsed != 1 {
		t.Fatalf("Dedupe = %d kept, %d collapsed", len(kept), collapsed)
	}
	if kept[0].Title != first.Title || kept[1].ArXiv != "2401.12345" {
		t.Fatalf("kept = %+v, want first occurrence retained in order", kept)
	}
}

func TestBibTeXEscapesReservedCharactersAndJoinsAuthors(t *testing.T) {
	r := article()
	r.Title = "50% of R&D {matters}_here"
	out := string(BibTeX([]Record{r}))
	if !strings.Contains(out, `50\% of R\&D \textbraceleft{}matters\textbraceright{}\_here`) {
		t.Fatalf("BibTeX output does not escape reserved characters:\n%s", out)
	}
	if !strings.Contains(out, "author = {{Joshua Holzer} and {Ada Lovelace}}") {
		t.Fatalf("BibTeX output does not brace each author name:\n%s", out)
	}
	if !strings.Contains(out, "@article{holzer-2022-") {
		t.Fatalf("BibTeX entry type or key wrong:\n%s", out)
	}
	if !strings.Contains(out, "year = {2022}") {
		t.Fatalf("BibTeX output missing year:\n%s", out)
	}
	if !strings.Contains(out, "journal = {PLOS ONE}") {
		t.Fatalf("BibTeX output missing journal:\n%s", out)
	}
	second := article()
	second.Title = "Second work"
	two := string(BibTeX([]Record{r, second}))
	if !strings.Contains(two, "}\n\n@") {
		t.Fatalf("BibTeX entries missing blank-line separator:\n%s", two)
	}
}

// A BibTeX parser reads a top-level " and " inside the author value as the
// author separator, so an unbraced literal name containing it silently imports
// as two authors and changes the citation.
func TestBibTeXProtectsLiteralAndInsideOneAuthorName(t *testing.T) {
	r := article()
	r.Authors = []string{"Research and Development, Ada"}
	out := string(BibTeX([]Record{r}))
	if !strings.Contains(out, "author = {{Research and Development, Ada}}") {
		t.Fatalf("literal \" and \" is not protected from author splitting:\n%s", out)
	}
	if strings.Contains(out, "author = {Research and Development, Ada}") {
		t.Fatalf("author value is unbraced and would split into two authors:\n%s", out)
	}
}

func TestRISUsesRegistryTagsAndCRLF(t *testing.T) {
	r := article()
	r.ArXiv = "2401.12345"
	out := string(RIS([]Record{r}))
	for _, want := range []string{
		"TY  - JOUR\r\n", "TI  - The perils of plurality rule\r\n",
		"AU  - Joshua Holzer\r\n", "AU  - Ada Lovelace\r\n",
		"PY  - 2022\r\n", "T2  - PLOS ONE\r\n",
		"DO  - 10.1371/journal.pone.0262026\r\n", "AN  - PMID:35051190\r\n",
		"C1  - arXiv:2401.12345\r\n",
		"ER  - \r\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("RIS output missing %q:\n%s", want, out)
		}
	}
}

func TestBookTypingIsIdentifierBasedOnly(t *testing.T) {
	book := FromWork(work.Work{Title: "A Monograph", ISBN: "9780306406157"})
	if book.itemType() != "book" {
		t.Fatalf("ISBN-only work typed %q, want book", book.itemType())
	}
	// A DOI or container makes it a journal-style article again — and a
	// title that LOOKS like a book must never influence the type.
	chapterish := FromWork(work.Work{Title: "Handbook of Everything", ISBN: "9780306406157", DOI: "10.1/x", Container: "Series"})
	if chapterish.itemType() != "article-journal" {
		t.Fatalf("typed %q, want article-journal: typing is identifier-based only", chapterish.itemType())
	}
	out := string(RIS([]Record{book}))
	if !strings.Contains(out, "TY  - BOOK\r\n") || !strings.Contains(out, "SN  - 9780306406157\r\n") {
		t.Fatalf("book RIS wrong:\n%s", out)
	}
}

func TestRenderRejectsUnknownFormats(t *testing.T) {
	if _, err := Render("endnote", nil); err == nil || !strings.Contains(err.Error(), "unsupported export format") {
		t.Fatalf("Render(endnote) = %v, want an unsupported-format error", err)
	}
}

func TestCSLJSONCarriesLiteralAuthorsAndStandardPMID(t *testing.T) {
	r := article()
	r.ArXiv = "2401.12345"
	payload, err := CSLJSON([]Record{r})
	if err != nil {
		t.Fatal(err)
	}
	var items []struct {
		Type           string              `json:"type"`
		Title          string              `json:"title"`
		ContainerTitle string              `json:"container-title"`
		Author         []map[string]string `json:"author"`
		PMID           string              `json:"PMID"`
		Custom         map[string]string   `json:"custom"`
		Issued         struct {
			DateParts [][]int `json:"date-parts"`
		} `json:"issued"`
	}
	if err := json.Unmarshal(payload, &items); err != nil {
		t.Fatal(err)
	}
	item := items[0]
	if item.Type != "article-journal" || len(item.Author) != 2 || item.Author[0]["literal"] != "Joshua Holzer" {
		t.Fatalf("item = %+v: authors must be literal names, never split into family/given by guesswork", item)
	}
	if item.Title != "The perils of plurality rule" {
		t.Fatalf("title = %q, want the work title", item.Title)
	}
	if item.ContainerTitle != "PLOS ONE" {
		t.Fatalf("container-title = %q, want the journal", item.ContainerTitle)
	}
	if item.PMID != "35051190" {
		t.Fatalf("PMID = %q: PMID is a standard CSL 1.0.2 variable, not a custom extension", item.PMID)
	}
	if item.Custom["arxiv"] != "2401.12345" || len(item.Custom) != 1 {
		t.Fatalf("custom = %+v, want only the arXiv id (no standard CSL slot exists for it)", item.Custom)
	}
	if len(item.Issued.DateParts) != 1 || item.Issued.DateParts[0][0] != 2022 {
		t.Fatalf("issued = %+v", item.Issued)
	}
}

func TestProjectionsStripTerminalControlBytes(t *testing.T) {
	r := article()
	r.Title = "Evil\x1b]0;pwned\x07 Title\x1b[31m"
	for name, payload := range map[string]string{
		"ris":    string(RIS([]Record{r})),
		"bibtex": string(BibTeX([]Record{r})),
	} {
		if strings.ContainsAny(payload, "\x1b\x07") {
			t.Fatalf("%s output carries raw control bytes — the no-output-file path writes third-party titles straight to the operator's terminal:\n%q", name, payload)
		}
		if !strings.Contains(payload, "pwned Title") {
			t.Fatalf("%s output lost the printable text:\n%q", name, payload)
		}
	}
	payload, err := CSLJSON([]Record{r})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(string(payload), "\x1b\x07") {
		t.Fatalf("CSL-JSON output carries raw control bytes:\n%q", payload)
	}
}

func TestProjectionsPreserveWhitespaceWordBoundaries(t *testing.T) {
	for _, separator := range []string{"\n", "\r", "\r\n", "\t", "\v", "\f", " \n\t ", "\u0085", "\u2028"} {
		t.Run("separator="+separator, func(t *testing.T) {
			value := "a" + separator + "b"
			r := Record{
				Title:     value,
				Authors:   []string{value},
				Container: value,
				Abstract:  value,
			}
			ris := string(RIS([]Record{r}))
			for _, tag := range []string{"TI", "AU", "T2", "AB"} {
				if want := tag + "  - a b\r\n"; !strings.Contains(ris, want) {
					t.Errorf("RIS missing %q:\n%s", want, ris)
				}
			}
			bibtex := string(BibTeX([]Record{r}))
			for _, field := range []string{"title", "journal", "abstract"} {
				if want := field + " = {a b}"; !strings.Contains(bibtex, want) {
					t.Errorf("BibTeX missing %q:\n%s", want, bibtex)
				}
			}
			if !strings.Contains(bibtex, "author = {{a b}}") {
				t.Errorf("BibTeX lost the author word boundary:\n%s", bibtex)
			}
		})
	}
}

func TestBibTeXZeroFieldEntryStaysWellFormed(t *testing.T) {
	out := string(BibTeX([]Record{{}}))
	// The comma after the citation key is BibTeX syntax; the malformed
	// shape is the empty field join's dangling ",\n,\n}".
	if strings.Contains(out, ",\n,\n}") {
		t.Fatalf("zero-field entry = %q, want no dangling field comma", out)
	}
	if !strings.Contains(out, "@article{anon-nd-untitled-") {
		t.Fatalf("zero-field entry = %q, want a stable key", out)
	}
}

func TestIdentityPrefersOpenAlexOverSharedISBNAndCanonicalizesISBN(t *testing.T) {
	a := Record{ISBN: "9780306406157", OpenAlex: "W1"}
	b := Record{ISBN: "9780306406157", OpenAlex: "W2"}
	if a.Identity() == b.Identity() {
		t.Fatalf("chapters sharing a volume ISBN collapsed: %q", a.Identity())
	}
	if x, y := (Record{ISBN: "0-306-40615-2"}).Identity(), (Record{ISBN: "978-0-306-40615-7"}).Identity(); x != y {
		t.Fatalf("ISBN-10 %q and ISBN-13 %q differ", x, y)
	}
}

func TestBibTeXVerbatimFieldKeepsEntryWellFormedWithUnbalancedBrace(t *testing.T) {
	for _, test := range []struct {
		value string
		want  string
	}{
		{value: "10.1000/a}b_1", want: "10.1000/a%7Db_1"},
		{value: "10.1000/a{b_1", want: "10.1000/a%7Bb_1"},
		{value: "10.1000/a}{b_1", want: "10.1000/a%7D%7Bb_1"},
		{value: "10.1000/a{b}_1", want: "10.1000/a{b}_1"},
	} {
		t.Run(test.value, func(t *testing.T) {
			out := string(BibTeX([]Record{{DOI: test.value, ArXiv: test.value}}))
			assertBibTeXFieldsBalanced(t, out)
			for _, field := range []string{"doi", "eprint"} {
				if want := field + " = {" + test.want + "}"; !strings.Contains(out, want) {
					t.Errorf("BibTeX missing %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestBibTeXTextFieldsKeepStrayBracesBalanced(t *testing.T) {
	for _, value := range []string{"f{x", "f}x", "f}{x", "f{{x}", `f\{x`, `f\}x`} {
		t.Run(value, func(t *testing.T) {
			out := string(BibTeX([]Record{{
				Title:     value,
				Authors:   []string{value},
				Container: value,
				Abstract:  value,
			}}))
			assertBibTeXFieldsBalanced(t, out)
		})
	}
}

func assertBibTeXFieldsBalanced(t *testing.T, out string) {
	t.Helper()
	fields := 0
	for _, line := range strings.Split(out, "\n") {
		_, value, ok := strings.Cut(line, " = ")
		if !ok {
			continue
		}
		fields++
		value = strings.TrimSuffix(value, ",")
		depth := 0
		// BibTeX and biber count raw braces, including those after a backslash.
		for i, r := range value {
			switch r {
			case '{':
				depth++
			case '}':
				depth--
			}
			if depth < 0 || (depth == 0 && i != len(value)-1) {
				t.Fatalf("BibTeX field closes early in %q:\n%s", line, out)
			}
		}
		if depth != 0 {
			t.Fatalf("BibTeX field has unclosed braces in %q:\n%s", line, out)
		}
	}
	if fields == 0 {
		t.Fatalf("BibTeX output has no fields:\n%s", out)
	}
}

// Works without identifiers are told apart by their metadata in any script.
func TestIdentityDistinguishesNonLatinMetadata(t *testing.T) {
	a := Record{Title: "机器学习", Authors: []string{"王伟"}, Year: 2020}
	b := Record{Title: "量子计算", Authors: []string{"李娜"}, Year: 2020}
	kept, collapsed := Dedupe([]Record{a, b})
	if len(kept) != 2 || collapsed != 0 {
		t.Fatalf("kept %d, collapsed %d; want both works", len(kept), collapsed)
	}
	if a.Key() == b.Key() {
		t.Fatalf("distinct works share citation key %q", a.Key())
	}
	if _, collapsed := Dedupe([]Record{a, a}); collapsed != 1 {
		t.Fatal("a repeated work must still collapse")
	}
}
