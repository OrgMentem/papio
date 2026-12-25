// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"fmt"
	"net/url"
	"strings"

	"papio/internal/protocol"
)

// maxEZproxyPrefixBytes keeps the prefix plus a DOI link far below the 4000
// byte bound on an action URL.
const maxEZproxyPrefixBytes = 512

// ValidateEZproxyPrefix checks an EZproxy starting-point prefix:
// `https://<proxy-host>[:port]/login?url=` or the same with `qurl=`. papio
// appends the destination, so the parameter must be last, empty and alone. The
// host must fit the browser protocol's host grammar, because every offer names
// it. The error reads as the tail of a "browser.ezproxy_prefix " message. The
// URL builder calls this too, so a value that bypassed config loading still
// cannot reach a URL.
func ValidateEZproxyPrefix(prefix string) error {
	const shape = "must be an EZproxy login prefix such as https://ezproxy.example.edu/login?url= (https, the path /login, and only an empty url= or qurl= parameter)"
	u, err := url.Parse(prefix)
	if err != nil || len(prefix) > maxEZproxyPrefixBytes || (u.RawQuery != "url=" && u.RawQuery != "qurl=") {
		return fmt.Errorf(shape)
	}
	// Rebuilding the value from its host refuses userinfo, a fragment, another
	// path or scheme and any escaped spelling of them.
	if prefix != "https://"+u.Host+"/login?"+u.RawQuery {
		return fmt.Errorf(shape)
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
	for _, parameter := range []string{"/login?url=", "/login?qurl="} {
		if before, _, found := strings.Cut(s, parameter); found {
			s = before + parameter
			break
		}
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
