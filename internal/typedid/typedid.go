// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package typedid classifies one identifier that a person typed or pasted
// without naming its scheme.
//
// It is the only bare-string identifier classifier in the tree. It serves the
// surfaces where a person types: the positional argument of `papio acquire`,
// the identifier-list file, and the browser's entry box and address-bar
// keyword (work_acquire.input). Every other entry point receives named fields
// and normalizes each with the matching work.Normalize* function. It is not
// part of internal/work because a guess about what someone typed is an input
// affordance, not a domain rule.
package typedid

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"papio/internal/protocol"
	"papio/internal/work"
)

// UnknownSchemeError reports text whose identifier scheme cannot be told from
// its shape alone. Each surface words its own remedy.
type UnknownSchemeError struct{ Raw string }

func (e *UnknownSchemeError) Error() string {
	return fmt.Sprintf("cannot infer identifier type %q", e.Raw)
}

var pubmedURLRE = regexp.MustCompile(`(?i)^https?://pubmed\.ncbi\.nlm\.nih\.gov/([0-9]+)/?(?:[?#].*)?$`)

// ClassifyPasted is Classify that also reads a PubMed record URL.
func ClassifyPasted(raw string) (*protocol.Identifiers, error) {
	raw = strings.TrimSpace(raw)
	if m := pubmedURLRE.FindStringSubmatch(raw); m != nil {
		raw = "pmid:" + m[1]
	}
	return Classify(raw)
}

// Classify sets exactly one normalized field from a prefixed identifier, a
// recognized identifier URL, or an unambiguous bare shape. It returns an
// *UnknownSchemeError when the shape names no scheme or more than one.
func Classify(raw string) (*protocol.Identifiers, error) {
	ids := &protocol.Identifiers{}
	var err error
	raw = strings.TrimSpace(raw)
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "10."), strings.Contains(lower, "doi.org/"), strings.HasPrefix(lower, "doi:"):
		ids.DOI, err = work.NormalizeDOI(raw)
	case strings.HasPrefix(lower, "arxiv:"), strings.Contains(lower, "arxiv.org/"):
		ids.ArXiv, err = work.NormalizeArXiv(raw)
	case strings.HasPrefix(lower, "openalex:"), strings.Contains(lower, "openalex.org/"):
		ids.OpenAlex, err = work.NormalizeOpenAlex(raw)
	case strings.HasPrefix(lower, "pmid:"):
		ids.PMID, err = work.NormalizePMID(raw)
	case strings.HasPrefix(lower, "pmcid:"):
		ids.PMCID, err = work.NormalizePMCID(raw)
	case strings.HasPrefix(lower, "isbn:"):
		ids.ISBN, err = work.NormalizeISBN(strings.TrimSpace(raw[len("isbn:"):]))
	default:
		err = inferBare(raw, ids)
	}
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// inferBare classifies text that carries no scheme prefix, setting exactly one
// field on ids. It infers only from shapes that cannot name a different
// scheme, because a wrong guess here silently acquires the wrong work;
// anything ambiguous is refused in favour of an explicit scheme.
func inferBare(raw string, ids *protocol.Identifiers) error {
	var err error
	switch {
	// A bare digit string is a PMID only below the ISBN-10 width. Ten digits is
	// a valid ISBN-10 (work.isbnDigitsRE accepts `[0-9]{9}[0-9Xx]`) *and* a
	// valid PMID (work.pmidRE accepts up to ten digits), so it names two
	// schemes at once and must stay an error telling the user to disambiguate.
	// Do not widen this to work.NormalizePMID's own regex: `--pmid` may take
	// ten digits because the flag already states the scheme, but this path
	// cannot. PMIDs are eight digits today, so nine leaves ample headroom.
	case allDigits(raw) && len(raw) <= 9:
		ids.PMID, err = work.NormalizePMID(raw)
	// `W` plus digits. Checked by normalizing rather than by prefix so that an
	// ordinary word beginning with W falls through to the actionable
	// "cannot infer" error instead of an OpenAlex-specific one.
	case isOpenAlexID(raw):
		ids.OpenAlex, err = work.NormalizeOpenAlex(raw)
	// `NNNN.NNNNN[vN]` or `archive[.SUB]/NNNNNNN[vN]`. Unambiguous against every
	// other scheme: a DOI starts `10.` and contains `/`, a PMID has no dot or
	// slash, and an ISBN has neither.
	case isArXivID(raw):
		ids.ArXiv, err = work.NormalizeArXiv(raw)
	// `PMC` plus digits, or a PMC or Europe PMC article URL. NormalizePMCID
	// refuses a bare number, so this cannot claim a PMID or an ISBN.
	case isPMCID(raw):
		ids.PMCID, err = work.NormalizePMCID(raw)
	default:
		return &UnknownSchemeError{Raw: raw}
	}
	return err
}

func isOpenAlexID(raw string) bool {
	_, err := work.NormalizeOpenAlex(raw)
	return err == nil
}

func isPMCID(raw string) bool {
	_, err := work.NormalizePMCID(raw)
	return err == nil
}

func isArXivID(raw string) bool {
	_, err := work.NormalizeArXiv(raw)
	return err == nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	_, err := strconv.ParseUint(value, 10, 64)
	return err == nil
}
