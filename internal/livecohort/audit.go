// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"errors"
	"fmt"
	"html"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"papio/internal/artifact"
	"papio/internal/bench"
	"papio/internal/pdf"
	workid "papio/internal/work"
)

// AuditBytes states whether the retained file is the artifact the job named.
type AuditBytes string

const (
	AuditIntact     AuditBytes = "intact"
	AuditCorrupt    AuditBytes = "corrupt"
	AuditUnreadable AuditBytes = "unreadable"
)

// AuditIdentity states whether the retained PDF is the requested citation.
type AuditIdentity string

const (
	AuditMatch AuditIdentity = "match"
	// AuditMismatch needs evidence for another work. Missing evidence for the
	// requested work is AuditInconclusive, never a mismatch.
	AuditMismatch     AuditIdentity = "mismatch"
	AuditInconclusive AuditIdentity = "inconclusive"
)

// PDFAudit is a second opinion on one accepted PDF. It reads neither the
// daemon's validation records nor its enriched metadata, and it does not use
// pdf.MatchIdentity: an audit that shared the rule would repeat its mistakes.
// It does share the bounded text converters and the identifier syntax.
type PDFAudit struct {
	Bytes    AuditBytes    `json:"bytes"`
	Identity AuditIdentity `json:"identity"`
	Evidence []string      `json:"evidence,omitempty"`
	OCRUsed  bool          `json:"ocr_used,omitempty"`
}

const (
	auditTimeout = 90 * time.Second
	// auditHeadLines is where a page announces that it is a notice about, or
	// a supplement to, another document.
	auditHeadLines = 20
	// auditBylineBytes bounds the distance from a printed title to its byline.
	auditBylineBytes = 1500
	// auditTitleWords is the shortest title that identifies a work with an
	// author alone. "Deep learning" heads many papers by one author.
	auditTitleWords = 4
	// auditProseWords is the least distinct text that can show an absence.
	auditProseWords = 100
)

// AuditRetained hashes the retained artifact and compares its opening pages
// with the citation the cohort supplied. Every failure is a stated result,
// so the audit is never nil. The caller owns cancellation; one audit is also
// bounded by its own deadline.
func (s *StoreInspector) AuditRetained(ctx context.Context, sha256 string, supplied bench.Request) *PDFAudit {
	audit := &PDFAudit{Bytes: AuditUnreadable, Identity: AuditInconclusive}
	if !auditDigest.MatchString(sha256) {
		return audit.note("artifact digest is not a SHA-256 value")
	}
	root := filepath.Join(filepath.Dir(s.path), "artifacts")
	path := filepath.Join(root, sha256+".pdf")
	if err := artifact.ConfineRegularFile(root, path); err != nil {
		return audit.note("retained PDF is missing or is not a regular file")
	}
	digest, _, err := artifact.HashFile(path)
	if err != nil {
		return audit.note("retained PDF could not be read")
	}
	if digest != sha256 {
		audit.Bytes = AuditCorrupt
		return audit.note("retained bytes do not match the artifact digest")
	}
	audit.Bytes = AuditIntact

	ctx, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	tools := pdf.DetectCapability()
	native := pdf.Capability{PDFToText: tools.PDFToText}
	first, err := auditPage(ctx, path, native, 1)
	if err != nil {
		if errors.Is(err, pdf.ErrToolUnavailable) {
			return audit.note("pdftotext is not installed")
		}
		return audit.note("text extraction failed for page 1")
	}
	want := newCitation(supplied)
	audit.Identity, audit.Evidence = want.judge(first.Text, "", false)
	if audit.Identity == AuditMatch {
		return audit
	}
	// The first page can be a repository cover. A one-page PDF has no second
	// page, so an error here says nothing about the first.
	second, err := auditPage(ctx, path, native, 2)
	if err != nil {
		second.Text = ""
	}
	audit.Identity, audit.Evidence = want.judge(first.Text, second.Text, false)
	if audit.Identity != AuditInconclusive || !tools.OCR() {
		return audit
	}
	scanned, err := auditPage(ctx, path, tools, 1)
	if err == nil && scanned.OCRUsed {
		audit.OCRUsed = true
		audit.Identity, audit.Evidence = want.judge(scanned.Text, second.Text, true)
	}
	return audit
}

func (a *PDFAudit) note(line string) *PDFAudit {
	a.Evidence = append(a.Evidence, line)
	return a
}

func auditPage(ctx context.Context, path string, tools pdf.Capability, page int) (pdf.PageText, error) {
	return pdf.ExtractPageText(ctx, path, tools, pdf.DefaultSemanticOptions(), pdf.PageTextRequest{FirstPage: page, LastPage: page})
}

var (
	auditDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	auditMarkup = regexp.MustCompile(`</?[A-Za-z][^<>]*>`)
	auditWrap   = regexp.MustCompile(`[-\x{2010}\x{00ad}][ \t]*\r?\n[ \t]*`)
	auditDOI    = regexp.MustCompile(`(?i)\b10\.[0-9]{4,9}/[-._;()/:a-z0-9]+`)
	auditArXiv  = regexp.MustCompile(`(?i)\barxiv:\s*([a-z-]+(?:\.[a-z]{2})?/[0-9]{7}|[0-9]{4}\.[0-9]{4,5})(v[0-9]+)?\b`)
	auditPMID   = regexp.MustCompile(`(?i)\bpmid:?\s*([0-9]{1,10})\b`)
	auditYear   = regexp.MustCompile(`^(?:19|20)[0-9]{2}[a-z]?$`)
	// auditDated finds a copyright or publication statement. "Published in
	// 2015" is prose about another work, so only a date can come between.
	// auditStates then rejects prose such as "we published 2015 results".
	auditDated = regexp.MustCompile(`(?i)(?:©|\bcopyright\b|\bpublished(?:[ \t]+online)?\b)[ \t:]*(?:(?:©|\(c\))[ \t]*)?(?:the[ \t]+author(?:s|\(s\))?,?[ \t]+)?` +
		`(?:(?:[0-9]{1,2}|(?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*)[.,]?[ \t]+){0,2}((?:19|20)[0-9]{2})\b`)
	auditRunsOn = regexp.MustCompile(`^[ \t]+(\p{Ll}\p{L}*)`)
	// auditLead is what can stand before a lowercase "published" in a
	// statement: a new block, an earlier date, a separator or a label.
	auditLead = regexp.MustCompile(`(?:^|\n[ \t\r]*\n|[0-9][;,.]|[;|]|\bFirst|\bArticle(?:[ \t]+first)?)\s*$`)

	// auditReferences captures the heading words: its leading run can span
	// earlier lines such as "© 2019".
	auditReferences  = regexp.MustCompile(`(?im)^[\W\d]*(references|references and notes|reference list|bibliography|works cited|literature cited)\W*$`)
	auditSelfCite    = regexp.MustCompile(`(?i)\b(?:citation|cite)\b`)
	auditNumbered    = regexp.MustCompile(`(?m)^[ \t]*(?:[\[(][0-9]{1,3}[\])]|[0-9]{1,3}\.)[ \t]`)
	auditAuthorEntry = regexp.MustCompile(`(?m)^[ \t]*\p{Lu}[\p{L}'\x{2019}-]+,?[ \t]+(?:\p{Lu}\.?[ \t-]?){1,3}[,.;&(]`)
	auditEntryYear   = regexp.MustCompile(`\b(?:19|20)[0-9]{2}\b`)

	auditLigatures = strings.NewReplacer(
		"\u00ad", "", "\ufb00", "ff", "\ufb01", "fi", "\ufb02", "fl",
		"\ufb03", "ffi", "\ufb04", "ffl", "\ufb05", "st", "\ufb06", "st",
	)
)

// auditNotices open a document that prints another work's title, authors and
// identifier without being that work.
var auditNotices = []string{
	"erratum", "errata", "corrigendum", "corrigenda", "correction to", "correction",
	"author correction", "publisher correction", "retraction note", "retraction notice",
	"retraction of", "expression of concern", "comment on", "comments on", "commentary on",
	"reply to", "response to", "rejoinder", "supplementary information", "supplementary material",
	"supplementary materials", "supplemental material", "supplemental information",
	"supporting information", "supplementary appendix", "online appendix",
}

// citation is the requested work in comparable form.
type citation struct {
	doi, arxiv, arxivVersion, pmid string
	title                          []auditWord
	families                       []string
	year                           int
}

func newCitation(r bench.Request) citation {
	c := citation{year: r.Year}
	c.doi, _ = workid.NormalizeDOI(r.DOI)
	arxiv, err := workid.NormalizeArXiv(r.ArXiv)
	if err != nil {
		arxiv = workid.ArXivFromDOI(c.doi)
	}
	if m := auditArXiv.FindStringSubmatch("arxiv:" + arxiv); m != nil {
		c.arxiv, c.arxivVersion = strings.ToLower(m[1]), strings.ToLower(m[2])
	}
	c.pmid, _ = workid.NormalizePMID(r.PMID)
	c.title = auditWords(html.UnescapeString(auditMarkup.ReplaceAllString(r.Title, "")))
	for _, author := range r.Authors {
		if family := auditFamily(author); family != "" {
			c.families = append(c.families, family)
		}
	}
	return c
}

// judge compares the citation with the opening pages. front is page 1 and
// next is page 2, or empty when it was not read. Recognition errors can remove
// a title word or an identifier, so OCR text can never prove a mismatch.
func (c citation) judge(front, next string, ocr bool) (AuditIdentity, []string) {
	frontIDs := c.identifiers(front)
	// A reference list that starts on page 1 continues on page 2.
	continued := auditReferences.MatchString(front)
	var nextIDs printedIDs
	if !frontIDs.own {
		nextIDs = c.identifiers(next)
		nextIDs.own = nextIDs.own && !continued
	}
	printed := frontIDs.printed
	if printed == "" {
		printed = nextIDs.printed
	}
	var evidence []string
	if printed != "" {
		evidence = append(evidence, "prints the requested "+printed)
		if !frontIDs.own && !nextIDs.own {
			evidence = append(evidence, "requested identifier is printed only as a reference")
		}
	} else if c.doi != "" || c.arxiv != "" || c.pmid != "" {
		evidence = append(evidence, "requested identifier is not printed on the opening pages")
	}
	if len(frontIDs.other) != 0 {
		evidence = append(evidence, "page 1 prints another identifier: "+auditList(frontIDs.other))
	}
	frontText, nextText := auditNormalize(front), auditNormalize(next)
	pages := [][]auditWord{auditSplit(frontText), auditSplit(nextText)}
	heading, phrase, author := c.find(frontText, pages[0])
	notice, cover := c.notice(front), false
	if !heading {
		// Only a cover sheet leaves the title to page 2. A later page of a
		// paper can start with a section such as "Supplementary information".
		h, p, a := c.find(nextText, pages[1])
		if continued {
			h, a = false, ""
		}
		heading, phrase, author, cover = h, phrase || p, a, h
		if cover && notice == "" {
			notice = c.notice(next)
		}
	}
	if notice != "" {
		return AuditInconclusive, append(evidence, "opens as a notice or supplement: "+notice)
	}

	if len(c.title) == 0 {
		// Without a title, only an identifier that page 1 prints alone can be
		// the document's own. One beside others, on page 2, or in a reference
		// entry can be a citation.
		evidence = append(evidence, "request names no title to compare")
		if frontIDs.own && len(frontIDs.other) == 0 {
			return AuditMatch, evidence
		}
		return AuditInconclusive, evidence
	}

	switch {
	case heading:
		evidence = append(evidence, "requested title is printed as a heading")
	case phrase:
		evidence = append(evidence, "requested title is printed only inside other text or a reference")
	default:
		evidence = append(evidence, "requested title is not printed on the opening pages")
	}
	if author != "" {
		evidence = append(evidence, "requested author is printed beside the title: "+author)
	} else if heading && len(c.families) != 0 {
		evidence = append(evidence, "no requested author is printed beside the title")
	}

	// The statement must be on the page that carries the title: a repository
	// cover states its own year. Page 2 is never a cover's paper when it
	// continues a reference list.
	dated := front
	if cover {
		dated = next
	}
	year, yearConflict := c.statedYear(dated)
	if yearConflict {
		evidence = append(evidence, fmt.Sprintf("states publication year %d, not the requested %d", year, c.year))
	} else if year != 0 {
		evidence = append(evidence, fmt.Sprintf("states publication year %d, consistent with the requested %d", year, c.year))
	}

	if heading && (author != "" || len(c.families) == 0) {
		switch {
		// A cited identifier belongs to the cited work. The title and author
		// must then identify the document without it.
		case frontIDs.own || (nextIDs.own && (cover || len(frontIDs.other) == 0)):
			return AuditMatch, evidence
		case len(frontIDs.other) != 0:
			// The same work can carry a second DOI, and so can another version.
			return AuditInconclusive, evidence
		case yearConflict:
			// One title by one author can head a preprint, a talk and an
			// article. Without an identifier, only the year separates them.
			return AuditInconclusive, evidence
		case author != "" && len(c.title) >= auditTitleWords:
			return AuditMatch, evidence
		}
		return AuditInconclusive, append(evidence, "title and author evidence is too weak without an identifier")
	}
	if phrase || printed != "" || ocr {
		return AuditInconclusive, evidence
	}
	return c.contradiction(pages, frontIDs.other, evidence)
}

// statedYear returns a year from the page's copyright and publication
// statements, or 0 when it has none or none was requested. Online and issue
// dates often fall in adjacent years, so only a wider gap is a conflict. A
// statement below a reference heading can belong to a cited work.
func (c citation) statedYear(page string) (year int, conflict bool) {
	if c.year == 0 {
		return 0, false
	}
	if m := auditReferences.FindStringSubmatchIndex(page); m != nil {
		page = page[:m[2]]
	}
	for _, m := range auditDated.FindAllStringSubmatchIndex(page, -1) {
		if !auditStates(page, m[0], m[1]) {
			continue
		}
		stated, _ := strconv.Atoi(page[m[2]:m[3]]) // The pattern admits only digits.
		if stated >= c.year-1 && stated <= c.year+1 {
			return stated, false
		}
		if year == 0 {
			year = stated
		}
	}
	return year, year != 0
}

// auditStates reports whether the auditDated match page[start:end] is a
// statement about the document and not the middle of a sentence.
func auditStates(page string, start, end int) bool {
	if page[start] != 'p' && page[start] != 'P' {
		return true // a copyright statement
	}
	if m := auditRunsOn.FindStringSubmatch(page[end:]); m != nil && m[1] != "by" {
		return false
	}
	return page[start] == 'P' || auditLead.MatchString(page[:start])
}

// contradiction decides a page that prints neither the requested title nor
// the requested identifier. Two different facts can show another work.
func (c citation) contradiction(pages [][]auditWord, other, evidence []string) (AuditIdentity, []string) {
	present := make(map[string]bool)
	for _, words := range pages {
		for _, word := range words {
			present[word.text] = true
			present[auditSurname(word.text)] = true
		}
	}
	// Text from an unmapped font is noise. It cannot show what is absent.
	if len(present) < auditProseWords || !present["the"] || !present["of"] {
		return AuditInconclusive, append(evidence, "opening pages hold too little readable prose to show a mismatch")
	}
	significant, found := 0, 0
	seen := make(map[string]bool, len(c.title))
	for _, word := range c.title {
		if utf8.RuneCountInString(word.text) < 4 || seen[word.text] {
			continue
		}
		seen[word.text] = true
		significant++
		if present[word.text] {
			found++
		}
	}
	evidence = append(evidence, fmt.Sprintf("title words present: %d of %d", found, significant))
	// A single DOI on page 1 is the document's own. If every title word is
	// present, the heading may only be typeset differently.
	if c.doi != "" && len(other) == 1 && found < significant {
		return AuditMismatch, evidence
	}
	if significant >= auditTitleWords && 2*found < significant && len(c.families) != 0 &&
		!slices.ContainsFunc(c.families, func(family string) bool { return present[family] }) {
		return AuditMismatch, append(evidence, "no requested author is printed on the opening pages")
	}
	return AuditInconclusive, evidence
}

// printedIDs separates the requested identifier from others of its own kind.
type printedIDs struct {
	printed string
	own     bool // printed at least once outside a reference entry
	other   []string
}

func (c citation) identifiers(text string) printedIDs {
	var ids printedIDs
	if c.doi != "" {
		for at := auditFindDOI(text, c.doi, 0); at >= 0; at = auditFindDOI(text, c.doi, at+1) {
			ids.found("DOI "+c.doi, text, at)
		}
		for _, raw := range auditDOI.FindAllString(text, -1) {
			doi, err := workid.NormalizeDOI(raw)
			// A line break can cut the requested DOI short, and a publisher
			// can print the DOI of one of its figures.
			if err != nil || strings.HasPrefix(c.doi, doi) || (ids.printed != "" && strings.HasPrefix(doi, c.doi+".")) {
				continue
			}
			ids.add("DOI " + doi)
		}
	}
	if c.arxiv != "" {
		for _, m := range auditArXiv.FindAllStringSubmatchIndex(text, -1) {
			id, version := strings.ToLower(text[m[2]:m[3]]), ""
			if m[4] >= 0 {
				version = strings.ToLower(text[m[4]:m[5]])
			}
			if id == c.arxiv && (c.arxivVersion == "" || version == c.arxivVersion) {
				ids.found("arXiv "+id+version, text, m[0])
				continue
			}
			ids.add("arXiv " + id + version)
		}
	}
	if c.pmid != "" {
		for _, m := range auditPMID.FindAllStringSubmatchIndex(text, -1) {
			if id := strings.TrimLeft(text[m[2]:m[3]], "0"); id != c.pmid {
				ids.add("PMID " + id)
			} else {
				ids.found("PMID "+id, text, m[0])
			}
		}
	}
	return ids
}

func (p *printedIDs) add(id string) {
	if !slices.Contains(p.other, id) {
		p.other = append(p.other, id)
	}
}

func (p *printedIDs) found(id, text string, at int) {
	if p.printed == "" {
		p.printed = id
	}
	p.own = p.own || !auditCited(text[:at])
}

// auditCited reports whether an identifier or title that follows before
// belongs to a reference: below a reference heading, or in a numbered or
// author-year entry. Publishers print how to cite the paper itself, and label
// it.
func auditCited(before string) bool {
	if auditReferences.MatchString(before) {
		return true
	}
	const entryLines = 12
	start := len(before)
	for range entryLines {
		line := strings.LastIndexByte(before[:start], '\n')
		if start < len(before) && strings.TrimSpace(before[line+1:start]) == "" {
			break
		}
		start = max(line, 0)
		if line < 0 {
			break
		}
	}
	entry := before[start:]
	if auditSelfCite.MatchString(entry) {
		return false
	}
	return auditNumbered.MatchString(entry) || (auditAuthorEntry.MatchString(entry) && auditEntryYear.MatchString(entry))
}

// auditFindDOI returns the index of doi as a complete token at or after from,
// or -1. A DOI can wrap across a line break, but a space inside a line ends it.
func auditFindDOI(text, doi string, from int) int {
	for start := from; start < len(text); start++ {
		if text[start] != '1' || (start > 0 && auditAlnum(text[start-1])) {
			continue
		}
		i, matched := start, 0
		for i < len(text) && matched < len(doi) {
			if matched > 0 {
				if after := auditLineBreak(text, i); after > i {
					i = after
					continue
				}
			}
			ch := text[i]
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != doi[matched] {
				break
			}
			i++
			matched++
		}
		if matched == len(doi) && !auditDOIContinues(text[i:]) {
			return start
		}
	}
	return -1
}

// auditLineBreak returns the index after a line break and its blanks, or i.
func auditLineBreak(text string, i int) int {
	end, broke := i, false
	for end < len(text) && strings.IndexByte(" \t\r\n", text[end]) >= 0 {
		broke = broke || text[end] == '\n'
		end++
	}
	if !broke {
		return i
	}
	return end
}

// auditDOIContinues stops 10.1/foo from matching 10.1/foobar or the
// supplement 10.1/foo.s001. Punctuation continues a DOI only before more of
// it, on this line or, after a joining character, on the next.
func auditDOIContinues(rest string) bool {
	for i := range len(rest) {
		switch {
		case auditAlnum(rest[i]):
			return true
		case i > 0 && (rest[i] == '\n' || rest[i] == '\r'):
			return strings.IndexByte("-_/", rest[i-1]) >= 0
		case strings.IndexByte("-._;:/(", rest[i]) < 0:
			return false
		}
	}
	return false
}

func auditAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// notice returns the marker that opens the page, unless the requested title
// carries it: an operator can request an erratum.
func (c citation) notice(page string) string {
	lines := 0
	for line := range strings.Lines(page) {
		words := auditWords(line)
		if len(words) == 0 {
			continue
		}
		if lines++; lines > auditHeadLines {
			break
		}
		text := auditJoin(words) + " "
		for _, marker := range auditNotices {
			if !strings.HasPrefix(text, marker+" ") {
				continue
			}
			// "Correction" also opens real titles, so alone it must be a
			// label: the whole line, or a word followed by a colon.
			if marker == "correction" && len(words) > 1 && !strings.Contains(strings.ToLower(line), "correction:") {
				continue
			}
			if !strings.Contains(" "+auditJoin(c.title)+" ", " "+marker+" ") {
				return marker
			}
		}
	}
	return ""
}

// find looks for the requested title in words, which auditSplit read from
// text. A heading fills its own lines, so a longer title or a sentence that
// contains the words is only a phrase. So is a title that a reference entry
// wraps onto its own lines. An author counts only near a heading, and not as
// part of a citation.
func (c citation) find(text string, words []auditWord) (heading, phrase bool, author string) {
	if len(c.title) == 0 {
		return false, false, ""
	}
	var b strings.Builder
	for _, word := range c.title {
		b.WriteString(word.text)
	}
	title := b.String()
	for i := range words {
		end := auditSpan(words[i:], title)
		if end == 0 {
			continue
		}
		phrase = true
		last := words[i+end-1]
		if !words[i].opensLine || !last.closesLine || auditCited(text[:words[i].offset]) {
			continue
		}
		heading = true
		for j, word := range words {
			if j >= i && j < i+end || word.offset < words[i].offset-auditBylineBytes || word.offset > last.offset+auditBylineBytes {
				continue
			}
			if j+1 < len(words) && (words[j+1].text == "et" || auditYear.MatchString(words[j+1].text)) {
				continue
			}
			if name := auditSurname(word.text); slices.Contains(c.families, name) {
				return true, true, name
			}
		}
	}
	return heading, phrase, ""
}

// auditSurname drops the affiliation number that extraction joins to a name.
func auditSurname(word string) string { return strings.TrimRight(word, "0123456789") }

// auditSpan returns how many leading words spell joined exactly, or 0. The
// joined form ignores where a line break or a hyphen divided a word.
func auditSpan(words []auditWord, joined string) int {
	for i, word := range words {
		rest, ok := strings.CutPrefix(joined, word.text)
		if !ok {
			return 0
		}
		if rest == "" {
			return i + 1
		}
		joined = rest
	}
	return 0
}

// auditWord is one lowercased run of letters and digits. Its offset is in the
// normalized text.
type auditWord struct {
	text       string
	offset     int
	opensLine  bool
	closesLine bool
}

func auditWords(text string) []auditWord { return auditSplit(auditNormalize(text)) }

// auditNormalize joins wrapped words and expands ligatures. It keeps case,
// which auditCited needs to recognize an author entry.
func auditNormalize(text string) string {
	return auditLigatures.Replace(auditWrap.ReplaceAllString(text, ""))
}

func auditSplit(text string) []auditWord {
	var words []auditWord
	opens, start := true, -1
	for i, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			words = append(words, auditWord{text: strings.ToLower(text[start:i]), offset: start, opensLine: opens})
			opens, start = false, -1
		}
		if r == '\n' || r == '\f' {
			if len(words) != 0 {
				words[len(words)-1].closesLine = true
			}
			opens = true
		}
	}
	if start >= 0 {
		words = append(words, auditWord{text: strings.ToLower(text[start:]), offset: start, opensLine: opens})
	}
	if len(words) != 0 {
		words[len(words)-1].closesLine = true
	}
	return words
}

func auditJoin(words []auditWord) string {
	var b strings.Builder
	for i, word := range words {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(word.text)
	}
	return b.String()
}

// auditFamily reads "Last, First" and "First Last". A compound surname is
// represented by its last word.
func auditFamily(author string) string {
	name, _, _ := strings.Cut(author, ",")
	words := auditWords(name)
	for i := len(words) - 1; i >= 0; i-- {
		switch text := words[i].text; text {
		case "jr", "sr", "ii", "iii", "iv":
		default:
			if utf8.RuneCountInString(text) >= 2 {
				return text
			}
		}
	}
	return ""
}

// auditList keeps an untrusted page from filling the report.
func auditList(ids []string) string {
	const shown, width = 3, 120
	out := make([]string, 0, shown+1)
	for _, id := range ids[:min(len(ids), shown)] {
		out = append(out, truncate(id, width))
	}
	if len(ids) > shown {
		out = append(out, fmt.Sprintf("%d more", len(ids)-shown))
	}
	return strings.Join(out, ", ")
}
