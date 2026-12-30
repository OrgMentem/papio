// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"regexp"
	"strings"
)

const buildFeaturePrefix = "build_"

var buildRevisionRE = regexp.MustCompile(`^[0-9a-f]{40}(?:_dirty)?$`)

// WorkerRevision returns the source revision a worker stamped into its hello
// features: 40 lowercase hex digits, plus "_dirty" when the build held
// uncommitted changes. It returns "" for an unknown revision, which includes a
// malformed stamp and more than one stamp, because neither identifies the build.
func WorkerRevision(features []string) string {
	revision := ""
	for _, feature := range features {
		stamp, ok := strings.CutPrefix(feature, buildFeaturePrefix)
		if !ok {
			continue
		}
		if revision != "" || !buildRevisionRE.MatchString(stamp) {
			return ""
		}
		revision = stamp
	}
	return revision
}
