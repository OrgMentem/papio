// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"papio/internal/protocol"
)

// maxEZproxyPrefixBytes keeps the prefix plus a DOI link far below the 4000
// byte bound on an action URL.
const maxEZproxyPrefixBytes = 512

// OCLC treats everything after url= as the destination. Only the optional
// authentication selector can precede it. Keep the library's tag verbatim.
var ezproxyQuery = regexp.MustCompile(`^(?:auth=[A-Za-z0-9._~-]+&)?(?i:q?url)=`)

// EZproxyUsesQURL reports whether the destination needs query escaping.
// EZproxy decodes qurl= but takes url= literally.
func EZproxyUsesQURL(prefix string) bool {
	return len(prefix) >= 5 && strings.EqualFold(prefix[len(prefix)-5:], "qurl=")
}

// ValidateEZproxyPrefix checks an EZproxy starting-point prefix. The
// host must fit the browser protocol's host grammar, because every offer names
// it. The error reads as the tail of a "browser.ezproxy_prefix " message. The
// URL builder calls this too, so a value that bypassed config loading still
// cannot reach a URL.
func ValidateEZproxyPrefix(prefix string) error {
	const shape = "must be an HTTPS prefix such as https://ezproxy.example.edu/login?url= or https://ezproxy.example.edu/login?auth=sso&qurl="
	u, err := url.Parse(prefix)
	if err != nil || len(prefix) > maxEZproxyPrefixBytes || u.RawQuery == "" || ezproxyQuery.FindString(u.RawQuery) != u.RawQuery {
		return errors.New(shape)
	}
	// Rebuilding the value from its host refuses userinfo, a fragment, another
	// path or scheme and any escaped spelling of them.
	if prefix != "https://"+u.Host+"/login?"+u.RawQuery {
		return errors.New(shape)
	}
	if _, err := protocol.ResolverOrigin(prefix); err != nil {
		return fmt.Errorf("names a host the browser cannot use: %w", err)
	}
	return nil
}

// EZproxyPrefixFromInput turns first-run input into an EZproxy prefix. It
// accepts the prefix, or a whole proxied link from the library's site, whose
// destination it drops. Blank input yields "" (disabled).
func EZproxyPrefixFromInput(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", nil
	}
	if base, query, ok := strings.Cut(s, "?"); ok {
		s = base + "?" + ezproxyQuery.FindString(query)
	}
	if err := ValidateEZproxyPrefix(s); err != nil {
		return "", fmt.Errorf("EZproxy prefix %w", err)
	}
	return s, nil
}

// HasInstitutionalLoginRoute reports whether a DOI link can go through this
// institution's own sign-in: a valid OpenAthens domain or EZproxy prefix.
func (i Institution) HasInstitutionalLoginRoute() bool {
	return ValidateOpenAthensDomain(i.OpenAthensDomain) == nil || ValidateEZproxyPrefix(i.EZproxyPrefix) == nil
}
