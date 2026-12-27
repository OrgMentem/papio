// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package typedid classifies one identifier that a person typed or pasted
// without naming its scheme.
//
// It is the only bare-string identifier classifier in the tree. It serves the
// surfaces where a person types: the positional argument of `papio acquire`,
// identifier lists in files or MCP, and the browser's entry box and address-bar
// keyword (work_acquire.input). Every other entry point receives named fields
// and normalizes each with the matching work.Normalize* function. It is not
// part of internal/work because a guess about what someone typed is an input
// affordance, not a domain rule.
package typedid

import (
	"fmt"
	"net/url"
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

// fromLink reduces a link to an identifier host, with or without a scheme, to
// the identifier its path names, so a tracking query or a fragment never
// becomes part of the identifier. Anything else is returned unchanged.
func fromLink(raw string) string {
	text := raw
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	link, err := url.Parse(text)
	if err != nil || (!strings.EqualFold(link.Scheme, "http") && !strings.EqualFold(link.Scheme, "https")) {
		return raw
	}
	path := strings.TrimPrefix(link.Path, "/")
	switch strings.ToLower(link.Hostname()) {
	case "doi.org", "dx.doi.org", "www.doi.org":
		// An old SICI DOI ends in "#", which url.Parse reads as an empty fragment.
		if strings.HasSuffix(raw, "-#") {
			path += "#"
		}
		return "doi:" + path
	case "arxiv.org", "www.arxiv.org", "export.arxiv.org":
		for _, route := range []string{"abs/", "pdf/", "html/"} {
			if id, ok := strings.CutPrefix(path, route); ok {
				return "arxiv:" + id
			}
		}
	case "openalex.org", "www.openalex.org", "api.openalex.org":
		return "openalex:" + strings.TrimPrefix(path, "works/")
	case "pubmed.ncbi.nlm.nih.gov":
		return "pmid:" + strings.TrimSuffix(path, "/")
	}
	return raw
}

// Classify sets exactly one normalized field from a prefixed identifier, a
// recognized identifier link, or an unambiguous bare shape. It returns an
// *UnknownSchemeError when the shape names no scheme or more than one.
func Classify(raw string) (*protocol.Identifiers, error) {
	ids := &protocol.Identifiers{}
	var err error
	raw = fromLink(strings.TrimSpace(raw))
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "10."), strings.HasPrefix(lower, "doi:"):
		ids.DOI, err = work.NormalizeDOI(raw)
	case strings.HasPrefix(lower, "arxiv:"):
		ids.ArXiv, err = work.NormalizeArXiv(raw)
	case strings.HasPrefix(lower, "openalex:"):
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
