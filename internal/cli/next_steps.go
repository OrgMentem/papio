// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"strings"

	"papio/internal/api"
	"papio/internal/errcat"
	"papio/internal/store"
)

// jobGetResult is what `jobs get --json` prints: the daemon's jobs.get_v3
// result plus local projections. Neither changes the daemon's RPC contract.
type jobGetResult struct {
	*api.JobDetailV3
	NextSteps      []errcat.NextStep `json:"next_steps,omitempty"`
	ModelAdmission string            `json:"model_admission,omitempty"`
}

// renderNextSteps renders steps as indented lines, each ending in a newline.
func renderNextSteps(steps []errcat.NextStep) string {
	var out strings.Builder
	for _, step := range steps {
		out.WriteString("    → " + store.StripTerminalControls(step.Text) + "\n")
		if step.Command != "" {
			out.WriteString("      " + store.StripTerminalControls(step.Command) + "\n")
		}
	}
	return out.String()
}
