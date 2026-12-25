// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package work

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	pmcidRE       = regexp.MustCompile(`^PMC0*([1-9][0-9]{0,9})$`)
	pmcidDigitsRE = regexp.MustCompile(`^0*([1-9][0-9]{0,9})$`)
)

// NormalizePMCID canonicalizes a PubMed Central article id to PMC<digits>. It
// accepts any case of the "PMC" prefix, a "pmcid:" label, and the PMC and
// Europe PMC article URLs a reader pastes from the address bar.
//
// The "PMC" prefix is required outside a URL whose path already names the PMC
// collection. A bare number is a PMID everywhere else in papio, and both
// number spaces are dense: reading one as the other names a different, real
// article. A PMCID has no version axis; a versioned accession ("PMC123.2") is
// rejected rather than truncated.
func NormalizePMCID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= len("pmcid:") && strings.EqualFold(s[:len("pmcid:")], "pmcid:") {
		s = strings.TrimSpace(s[len("pmcid:"):])
	}
	if m := pmcidRE.FindStringSubmatch(strings.ToUpper(s)); m != nil {
		return "PMC" + m[1], nil
	}
	if id := pmcidFromURL(s); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("invalid PMCID %q", raw)
}

// pmcidFromURL reads the article id out of a PMC or Europe PMC article URL. A
// deeper path (the article's PDF or a figure) still names the same article.
// Returns "" for every other URL.
func pmcidFromURL(raw string) string {
	if !strings.Contains(raw, "/") {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	at := func(i int) string {
		if i < len(parts) {
			return strings.ToUpper(parts[i])
		}
		return ""
	}
	value, digitsAllowed := "", false
	switch strings.ToLower(u.Host) {
	case "pmc.ncbi.nlm.nih.gov":
		if at(0) == "ARTICLES" {
			value = at(1)
		}
	case "www.ncbi.nlm.nih.gov", "ncbi.nlm.nih.gov":
		if at(0) == "PMC" && at(1) == "ARTICLES" {
			value = at(2)
		}
	case "europepmc.org", "www.europepmc.org":
		switch {
		case at(0) == "ARTICLE" && at(1) == "PMC":
			// The collection segment already says PMC, so Europe PMC serves
			// both /article/PMC/PMC123 and /article/PMC/123.
			value, digitsAllowed = at(2), true
		case at(0) == "ARTICLES":
			value = at(1)
		}
	}
	if m := pmcidRE.FindStringSubmatch(value); m != nil {
		return "PMC" + m[1]
	}
	if digitsAllowed {
		if m := pmcidDigitsRE.FindStringSubmatch(value); m != nil {
			return "PMC" + m[1]
		}
	}
	return ""
}

// HasInstitutionalIdentifier reports whether a link resolver or a publisher
// sign-in could act on this work. It is HasFetchableIdentifier without PMCID:
// an OpenURL has no PMCID form, so a work named by nothing else would reach the
// institution as an empty request. Such a work normally gains the DOI or PMID
// of its own Europe PMC record before routing.
func (w Work) HasInstitutionalIdentifier() bool {
	w.PMCID = ""
	return w.HasFetchableIdentifier()
}
