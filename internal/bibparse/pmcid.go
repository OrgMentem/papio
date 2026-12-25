// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package bibparse

import "strings"

// pmcidValue returns a labelled PMCID field as PMC<digits>, or "" when the
// value is not one. A record whose other identifiers are good must not be
// refused over this field, which papio used to ignore, so an unusable value is
// dropped here instead of reaching the strict acquisition normalizer.
func pmcidValue(raw string) string {
	value := strings.ToUpper(strings.TrimSpace(raw))
	value = strings.TrimSpace(strings.TrimPrefix(value, "PMCID:"))
	digits, ok := strings.CutPrefix(value, "PMC")
	if !ok || strings.Trim(digits, "0123456789") != "" {
		return ""
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" || len(digits) > 10 {
		return ""
	}
	return "PMC" + digits
}
