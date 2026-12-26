// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"net/url"

	"papio/internal/config"
)

// EZproxyLoginURL sends a DOI landing URL through the institution's EZproxy.
// EZproxy takes everything after `url=` literally and decodes only `qurl=`: an
// encoded destination after `url=` is an invalid URL to it and opens its menu
// page (OCLC, "Why am I getting the EZproxy menu page when using an encoded
// URL as the target URL"). Only a valid prefix builds a URL.
func EZproxyLoginURL(prefix, target string) (string, bool) {
	if config.ValidateEZproxyPrefix(prefix) != nil {
		return "", false
	}
	if config.EZproxyUsesQURL(prefix) {
		target = url.QueryEscape(target)
	}
	if len(prefix)+len(target) > maxActionURLLen {
		return "", false
	}
	return prefix + target, true
}
