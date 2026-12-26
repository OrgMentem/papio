// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/work"
)

// OpenURL builds an OpenURL 1.0 link to the institution's resolver for one work.
// A work whose Crossref record is a chapter or a book is described in the book
// format even though it has a DOI: a resolver told a chapter is a journal
// article only offers journal targets.
func OpenURL(base string, w work.Work) string {
	v := url.Values{}
	v.Set("url_ver", "Z39.88-2004")
	chapter := w.DOI != "" && w.Book.IsChapter()
	book := (w.DOI == "" && w.PMID == "" && w.ISBN != "") || (w.DOI != "" && w.Book.IsBook())
	isbn := w.ISBN
	if w.Book.ISBN != "" && (chapter || book) {
		isbn = w.Book.ISBN
	}
	switch {
	case w.DOI != "":
		v.Set("rft_id", "info:doi/"+w.DOI)
	case w.PMID != "":
		v.Set("rft_id", "info:pmid/"+w.PMID)
	}
	if book || chapter {
		v.Set("rft_val_fmt", "info:ofi/fmt:kev:mtx:book")
		v.Set("rft.genre", "book")
		if chapter {
			v.Set("rft.genre", "bookitem")
			if w.Book.Title != "" {
				v.Set("rft.btitle", w.Book.Title)
			}
		}
		if isbn != "" {
			v.Set("rft.isbn", isbn)
		}
	}
	titleKey := "rft.atitle"
	if book {
		titleKey = "rft.btitle"
	}
	if w.Title != "" {
		v.Set(titleKey, w.Title)
	}
	if len(w.Authors) > 0 && w.Authors[0] != "" {
		v.Set("rft.au", w.Authors[0])
	}
	if w.Year > 0 {
		v.Set("rft.date", strconv.Itoa(w.Year))
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	link := base + sep + v.Encode()
	// Percent-encoding makes one character up to twelve, so valid titles can
	// outgrow the longest URL a browser offer carries. The start of a title is
	// enough for a resolver; a link nothing can open is not. A chapter carries
	// two titles, so the longer one gives way first.
	for len(link) > maxActionURLLen {
		key := titleKey
		if utf8.RuneCountInString(v.Get("rft.btitle")) > utf8.RuneCountInString(v.Get(key)) {
			key = "rft.btitle"
		}
		title := []rune(v.Get(key))
		if len(title) == 0 {
			break
		}
		title = title[:len(title)-min(len(title), (len(link)-maxActionURLLen+11)/12)]
		if len(title) == 0 {
			v.Del(key)
		} else {
			v.Set(key, string(title))
		}
		link = base + sep + v.Encode()
	}
	return link
}

const libKeyHost = "libkey.io"

// LibKeyURL builds the keyless LibKey.io institution link for one work. A
// DOI naming a dot segment has no LibKey link: browsers would resolve it to
// a different DOI, so the route is refused and callers fall back to the
// OpenURL route, which carries the DOI as a query value, never a path.
func LibKeyURL(inst config.Institution, w work.Work) string {
	if inst.LibKeyMode != "link" || inst.LibKeyLibraryID <= 0 {
		return ""
	}
	id := ""
	switch {
	case w.DOI != "":
		if work.HasDotSegment(w.DOI) {
			return ""
		}
		id = w.DOI
	case w.PMID != "":
		id = w.PMID
	default:
		return ""
	}
	u := url.URL{Scheme: "https", Host: libKeyHost, Path: "/libraries/" + strconv.FormatInt(inst.LibKeyLibraryID, 10) + "/" + id}
	return u.String()
}

// RouteURL picks the configured LibKey route when applicable, otherwise the
// institution's OpenURL resolver route.
func RouteURL(inst config.Institution, w work.Work) string {
	if lk := LibKeyURL(inst, w); lk != "" {
		return lk
	}
	return OpenURL(inst.OpenURLBase, w)
}

// maxActionURLLen is the longest URL the browser protocol's job_offer carries.
const maxActionURLLen = 4000

func validActionURL(value string) bool {
	if len(value) == 0 || len(value) > maxActionURLLen {
		return false
	}
	parsed, err := url.ParseRequestURI(value)
	return err == nil && parsed.Scheme == "https" && parsed.Host != ""
}

// OpenAthensRedirectorHost is the OpenAthens link redirector. Its path names
// the institution's tenant domain and its url query names the destination.
const OpenAthensRedirectorHost = "go.openathens.net"

// OpenAthensRedirectorURL wraps a DOI landing URL in the institution's
// OpenAthens redirector: https://go.openathens.net/redirector/<domain>?url=<target>.
// Only a valid tenant domain builds a URL; the domain is spliced into the path,
// so it is checked here as well as at config load.
func OpenAthensRedirectorURL(domain, target string) (string, bool) {
	if config.ValidateOpenAthensDomain(domain) != nil {
		return "", false
	}
	return "https://" + OpenAthensRedirectorHost + "/redirector/" + domain + "?url=" + url.QueryEscape(target), true
}

// PublisherHandoffURL is derived only from a job's validated DOI and the
// institution's configuration. A failed resolver's page or diagnostic cannot
// supply a replacement navigation URL. A DOI naming a dot segment has no
// publisher route at all — browsers would resolve it to a different DOI —
// the same refusal as a missing DOI, so every caller takes its existing
// no-handoff path. With an OpenAthens domain configured the DOI is wrapped
// in that institution's redirector, a superset of the
// plain DOI link (the redirector answers with the publisher's own sign-in for
// the institution and then the article, or the plain DOI where it has no
// setup). Without one, an EZproxy prefix sends the DOI through that proxy
// (EZproxyLoginURL). One derivation serves every use of the action — offer, open and
// safety domain — so they cannot disagree.
func PublisherHandoffURL(action job.HumanAction, row job.Row, inst config.Institution) (string, bool) {
	if !job.IsPublisherHandoff(action) {
		return "", false
	}
	doi, err := work.NormalizeDOI(row.Work.DOI)
	if err != nil {
		return "", false
	}
	if work.HasDotSegment(doi) {
		return "", false
	}
	u := url.URL{Scheme: "https", Host: "doi.org", Path: "/" + doi}
	if inst.OpenAthensDomain != "" {
		if redirected, ok := OpenAthensRedirectorURL(inst.OpenAthensDomain, u.String()); ok {
			return redirected, true
		}
	}
	if proxied, ok := EZproxyLoginURL(inst.EZproxyPrefix, u.String()); ok {
		return proxied, true
	}
	return u.String(), true
}

// ResolveHumanActionURL resolves the same fresh URL used by `papio actions
// open`. It performs no caching; each call evaluates the action detail and
// constructs a route from the current job and institution profile.
func ResolveHumanActionURL(action job.HumanAction, row job.Row, instFor func(string) (config.Institution, bool)) (string, bool) {
	if job.IsPublisherHandoff(action) {
		// The profile may lack an OpenURL base yet still name an OpenAthens
		// domain or an EZproxy prefix, so the lookup's availability flag is not consulted.
		inst, _ := instFor(row.Policy.Resolver)
		return PublisherHandoffURL(action, row, inst)
	}
	if direct, ok := OABrowserHandoffURL(action.Detail); ok {
		return direct, true
	}
	if detail := strings.TrimSpace(action.Detail); validActionURL(detail) {
		return detail, true
	}
	if HumanActionNextStepFor(action).Command == "" {
		return "", false
	}
	inst, ok := instFor(row.Policy.Resolver)
	if !ok || inst.OpenURLBase == "" {
		return "", false
	}
	if action.Detail == job.OpenURLFallbackDetail || !row.Policy.SourceAllowed(config.SourceLibKey) {
		inst.LibKeyMode = config.LibKeyModeOff
	}
	target := RouteURL(inst, row.Work)
	return target, validActionURL(target)
}
