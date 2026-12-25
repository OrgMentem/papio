package bibparse

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// parseBibTeX extracts acquisition identity from BibTeX and BibLaTeX entries.
func parseBibTeX(data []byte) ([]Record, error) {
	input := strings.TrimPrefix(string(data), "\ufeff")
	if strings.TrimSpace(input) == "" {
		return nil, noEntries("bibtex: no entries found")
	}

	var records []Record

	for offset := 0; offset < len(input); {
		at := strings.IndexByte(input[offset:], '@')
		if at < 0 {
			break
		}
		at += offset

		typeStart := at + 1
		typeEnd := typeStart
		for typeEnd < len(input) && isBibTeXTypeChar(input[typeEnd]) {
			typeEnd++
		}
		if typeEnd == typeStart {
			offset = at + 1
			continue
		}

		open := typeEnd
		for open < len(input) && isBibTeXSpace(input[open]) {
			open++
		}
		if open == len(input) || input[open] != '{' {
			// Inter-entry text is ignored, including email addresses and
			// other stray @ characters. Parenthesized entries remain
			// unsupported rather than silently dropping a real record.
			if open < len(input) && input[open] == '(' {
				return nil, fmt.Errorf("bibtex: entry at byte %d: expected opening brace", at)
			}
			offset = at + 1
			continue
		}

		entry, next, err := bibTeXBraced(input, open)
		if err != nil {
			return nil, fmt.Errorf("bibtex: entry at byte %d: %w", at, err)
		}
		offset = next

		typ := strings.ToLower(input[typeStart:typeEnd])
		if typ == "comment" || typ == "preamble" || typ == "string" {
			continue
		}

		record, err := parseBibTeXEntry(entry)
		if err != nil {
			return nil, fmt.Errorf("bibtex: entry at byte %d: %w", at, err)
		}
		records = append(records, record)
	}

	if len(records) == 0 {
		// Only truly empty input is a complete empty source. A non-empty source
		// with no bibliographic entries leaves callers unable to distinguish
		// metadata-only input from unsupported or malformed content.
		return nil, errors.New("bibtex: no entries found")
	}
	return records, nil
}

func parseBibTeXEntry(entry string) (record Record, err error) {
	comma := bibTeXTopLevelComma(entry, 0)
	if comma < 0 {
		return Record{}, errors.New("missing comma after citation key")
	}
	if equals := bibTeXTopLevelEquals(entry, 0); equals >= 0 && equals < comma {
		return Record{}, errors.New("field assignment before citation key comma")
	}
	record.SourceKey = strings.TrimSpace(entry[:comma])

	// The eprint metadata and the date fallback are resolved on every
	// successful exit, since the parse loop returns from several points and
	// the fields may come in any order.
	var eprint bibTeXEprint
	var dateYear int
	defer func() {
		if err == nil {
			resolveBibTeXEprint(&record, eprint)
			if record.Year == 0 {
				record.Year = dateYear
			}
		}
	}()

	for pos := comma + 1; ; {
		pos = skipBibTeXDelimiters(entry, pos)
		if pos >= len(entry) {
			return record, nil
		}

		equals := bibTeXTopLevelEquals(entry, pos)
		if equals < 0 {
			return Record{}, errors.New("missing field separator")
		}
		field := strings.ToLower(strings.TrimSpace(entry[pos:equals]))
		if field == "" {
			return Record{}, errors.New("empty field name")
		}

		value, next, err := bibTeXValue(entry, equals+1)
		if err != nil {
			return Record{}, fmt.Errorf("field %q: %w", field, err)
		}
		if field == "date" {
			dateYear = bibLaTeXDateYear(cleanBibTeXValue(value))
		} else {
			applyBibTeXField(&record, &eprint, field, value)
		}

		pos = skipBibTeXSpace(entry, next)
		if pos == len(entry) {
			return record, nil
		}
		if entry[pos] != ',' {
			return Record{}, fmt.Errorf("field %q: expected comma", field)
		}
	}
}

func bibTeXValue(entry string, pos int) (string, int, error) {
	pos = skipBibTeXSpace(entry, pos)
	if pos >= len(entry) {
		return "", pos, errors.New("missing value")
	}

	var value strings.Builder
	for {
		atom, next, err := bibTeXValueAtom(entry, pos)
		if err != nil {
			return "", pos, err
		}
		value.WriteString(atom)
		pos = skipBibTeXSpace(entry, next)
		if pos >= len(entry) || entry[pos] != '#' {
			return value.String(), pos, nil
		}
		pos = skipBibTeXSpace(entry, pos+1)
		if pos >= len(entry) {
			return "", pos, errors.New("missing value after concatenation")
		}
	}
}

func bibTeXValueAtom(entry string, pos int) (string, int, error) {
	switch entry[pos] {
	case '{':
		return bibTeXBraced(entry, pos)
	case '"':
		return bibTeXQuoted(entry, pos)
	default:
		end := pos
		for end < len(entry) && entry[end] != ',' && entry[end] != '#' && !isBibTeXSpace(entry[end]) {
			end++
		}
		if end == pos {
			return "", pos, errors.New("missing value")
		}
		return entry[pos:end], end, nil
	}
}

// bibTeXEprint accumulates eprint metadata across one entry's fields, because
// every archiveprefix and eprinttype declaration must be considered even when
// the same field occurs more than once.
type bibTeXEprint struct {
	id             string
	hasForeignType bool
}

func applyBibTeXField(record *Record, eprint *bibTeXEprint, field, value string) {
	switch field {
	case "doi":
		record.DOI = normalizeBibTeXDOI(unescapeBibTeXDOI(value))
	case "pmid":
		record.PMID = cleanBibTeXValue(value)
	case "pmcid":
		record.PMCID = pmcidValue(cleanBibTeXValue(value))
	case "arxiv":
		// An explicit arxiv field names its archive; no prefix needed.
		record.ArXiv = cleanBibTeXValue(value)
	case "eprint":
		eprint.id = cleanBibTeXValue(value)
	case "archiveprefix", "eprinttype":
		archive := cleanBibTeXValue(value)
		if archive != "" && !strings.EqualFold(archive, "arxiv") {
			eprint.hasForeignType = true
		}
	case "title":
		record.Title = cleanBibTeXValue(value)
	case "author":
		for _, author := range splitBibTeXAuthors(value) {
			if author = cleanBibTeXValue(author); author != "" {
				record.Authors = append(record.Authors, author)
			}
		}
	case "year":
		record.Year = bibTeXYear(cleanBibTeXValue(value))
	}
}

// resolveBibTeXEprint promotes an eprint id to an arXiv id only when every
// explicit archive declaration says arXiv, or neither declaration is present.
// BibLaTeX's `eprint` is archive-agnostic — it also carries JSTOR, HAL, and
// PubMed ids — so one foreign `archiveprefix` or `eprinttype` must prevent
// promotion regardless of field order or duplicates. An explicit arxiv field,
// already applied, wins.
func resolveBibTeXEprint(record *Record, eprint bibTeXEprint) {
	if record.ArXiv != "" || eprint.id == "" || eprint.hasForeignType {
		return
	}
	record.ArXiv = eprint.id
}

// unescapeBibTeXDOI undoes only backslash-escaped TeX punctuation. A DOI is an
// opaque identifier, so dashes, braces, and whitespace stay verbatim.
func unescapeBibTeXDOI(value string) string {
	if !strings.Contains(value, `\`) {
		return strings.TrimSpace(value)
	}
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) && strings.IndexByte(`_&%$#{}`, value[i+1]) >= 0 {
			i++
		}
		b.WriteByte(value[i])
	}
	return strings.TrimSpace(b.String())
}

func normalizeBibTeXDOI(value string) string {
	lower := strings.ToLower(value)
	for _, prefix := range []string{"https://doi.org/", "doi:"} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(value[len(prefix):])
		}
	}
	return value
}

func bibTeXYear(value string) int {
	for start := range len(value) - 3 {
		if !isBibTeXDigit(value[start]) || !isBibTeXDigit(value[start+1]) || !isBibTeXDigit(value[start+2]) || !isBibTeXDigit(value[start+3]) {
			continue
		}
		year, _ := strconv.Atoi(value[start : start+4])
		return year
	}
	return 0
}

// bibLaTeXDateYear reads the year of a BibLaTeX `date`, the field that replaced
// `year`. A year no work request accepts is left out, so a record that carries
// an identifier is not refused for its date.
func bibLaTeXDateYear(value string) int {
	year := bibTeXYear(value)
	if year < 1000 || year > 2100 {
		return 0
	}
	return year
}

func splitBibTeXAuthors(value string) []string {
	var authors []string
	start, depth := 0, 0
	for pos := 0; pos < len(value); pos++ {
		switch value[pos] {
		case '\\':
			if pos+1 < len(value) {
				pos++
			}
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		default:
			// BibTeX treats the name separator case-insensitively ("and",
			// "AND", "And" all delimit).
			if depth == 0 && pos > start && isBibTeXSpace(value[pos-1]) && pos+3 < len(value) && strings.EqualFold(value[pos:pos+3], "and") && isBibTeXSpace(value[pos+3]) {
				authors = append(authors, value[start:pos])
				pos += 3
				start = pos + 1
			}
		}
	}
	authors = append(authors, value[start:])
	return authors
}

// bibTeXLetterCommands are the LaTeX control words that print a letter rather
// than modify an argument. The dotless i and j appear only under an accent,
// and accents are folded to the plain letter.
var bibTeXLetterCommands = map[string]string{
	"ss": "ß", "o": "ø", "O": "Ø", "l": "ł", "L": "Ł",
	"ae": "æ", "AE": "Æ", "oe": "œ", "OE": "Œ", "aa": "å", "AA": "Å",
	"i": "i", "j": "j", "dh": "ð", "DH": "Ð", "th": "þ", "TH": "Þ",
	"dj": "đ", "DJ": "Đ", "ng": "ŋ", "NG": "Ŋ",
}

func cleanBibTeXValue(value string) string {
	value = strings.ReplaceAll(value, "---", "-")
	value = strings.ReplaceAll(value, "--", "-")

	var cleaned strings.Builder
	for pos := 0; pos < len(value); pos++ {
		switch value[pos] {
		case '{', '}':
			continue
		case '\\':
			if pos+1 >= len(value) {
				continue
			}
			pos++
			switch value[pos] {
			case '_', '&', '%', '$', '#':
				// LaTeX-escaped punctuation is a literal character.
				cleaned.WriteByte(value[pos])
			default:
				// A control word or accent marker: drop the command and keep its
				// argument. A control word that is itself a letter has no argument,
				// so it becomes that letter.
				if isBibTeXLetter(value[pos]) {
					start := pos
					for pos+1 < len(value) && isBibTeXLetter(value[pos+1]) {
						pos++
					}
					if letter, ok := bibTeXLetterCommands[value[start:pos+1]]; ok {
						cleaned.WriteString(letter)
						// TeX swallows the spaces that end a control word.
						for pos+1 < len(value) && isBibTeXSpace(value[pos+1]) {
							pos++
						}
					}
				}
			}
		default:
			cleaned.WriteByte(value[pos])
		}
	}
	return strings.Join(strings.Fields(cleaned.String()), " ")
}

func bibTeXBraced(value string, start int) (string, int, error) {
	depth := 0
	for pos := start; pos < len(value); pos++ {
		switch value[pos] {
		case '\\':
			if pos+1 < len(value) {
				pos++
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return value[start+1 : pos], pos + 1, nil
			}
		}
	}
	return "", start, errors.New("unterminated braced value")
}

// bibTeXQuoted reads a "..." value. As in BibTeX, a double quote inside braces
// ({"}) is text, so only a quote at brace depth zero closes the value.
func bibTeXQuoted(value string, start int) (string, int, error) {
	depth := 0
	for pos := start + 1; pos < len(value); pos++ {
		switch value[pos] {
		case '\\':
			if pos+1 < len(value) {
				pos++
			}
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case '"':
			if depth == 0 {
				return value[start+1 : pos], pos + 1, nil
			}
		}
	}
	return "", start, errors.New("unterminated quoted value")
}

func bibTeXTopLevelComma(value string, start int) int {
	return bibTeXTopLevel(value, start, ',')
}

func bibTeXTopLevelEquals(value string, start int) int {
	return bibTeXTopLevel(value, start, '=')
}

func bibTeXTopLevel(value string, start int, target byte) int {
	depth := 0
	quoted := false
	for pos := start; pos < len(value); pos++ {
		switch value[pos] {
		case '\\':
			if pos+1 < len(value) {
				pos++
			}
		case '"':
			// A quote inside braces is text, as in bibTeXQuoted.
			if depth == 0 {
				quoted = !quoted
			}
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		default:
			if !quoted && depth == 0 && value[pos] == target {
				return pos
			}
		}
	}
	return -1
}

func skipBibTeXDelimiters(value string, pos int) int {
	for pos < len(value) && (isBibTeXSpace(value[pos]) || value[pos] == ',') {
		pos++
	}
	return pos
}

func skipBibTeXSpace(value string, pos int) int {
	for pos < len(value) && isBibTeXSpace(value[pos]) {
		pos++
	}
	return pos
}

func isBibTeXTypeChar(value byte) bool {
	return isBibTeXLetter(value) || isBibTeXDigit(value) || value == '-' || value == '_'
}

func isBibTeXLetter(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func isBibTeXDigit(value byte) bool {
	return value >= '0' && value <= '9'
}

func isBibTeXSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\n' || value == '\r'
}
