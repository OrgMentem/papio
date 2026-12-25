// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package protocol

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// MaxTags bounds each user-supplied list before deduplication.
	MaxTags = 50
	// MaxTagRunes is Zotero's own tag-name limit.
	MaxTagRunes = 255
	// reservedTagPrefix is the namespace of the tags papio reconciles itself
	// (papio:needs-action, papio:unavailable, papio:retracted). A user tag in
	// it would be indistinguishable from papio's own, and the reconcilers
	// remove their own tags.
	reservedTagPrefix = "papio:"
)

// NormalizeTags joins tag lists in order, trims each name the way zotio does,
// and drops empty names and exact repeats. Zotero tag names are
// case-sensitive, so names that differ only in case both stay. It returns nil
// for no tags.
func NormalizeTags(lists ...[]string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, tag := range list {
			tag = strings.Trim(tag, " ")
			if tag == "" {
				continue
			}
			if _, ok := seen[tag]; ok {
				continue
			}
			seen[tag] = struct{}{}
			out = append(out, tag)
		}
	}
	return out
}

// ValidateTags enforces the work-request schema's bounds on user-chosen Zotero
// tags. field names the list in the error.
func ValidateTags(field string, tags []string) error {
	return validateTags(field, tags, MaxTags)
}

func validateTags(field string, tags []string, limit int) error {
	if len(tags) > limit {
		return fmt.Errorf("%s capped at %d entries", field, limit)
	}
	for _, tag := range tags {
		trimmed := strings.Trim(tag, " ")
		if trimmed == "" {
			return fmt.Errorf("%s entry must not be empty", field)
		}
		if n := utf8.RuneCountInString(tag); n > MaxTagRunes {
			return fmt.Errorf("%s entry length %d out of range 1..%d", field, n, MaxTagRunes)
		}
		if strings.ContainsFunc(tag, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("%s entry %q contains a control character", field, tag)
		}
		if len(trimmed) >= len(reservedTagPrefix) && strings.EqualFold(trimmed[:len(reservedTagPrefix)], reservedTagPrefix) {
			return fmt.Errorf("%s entry %q uses the %q prefix, which is reserved for the tags papio maintains itself", field, tag, reservedTagPrefix)
		}
	}
	return nil
}
