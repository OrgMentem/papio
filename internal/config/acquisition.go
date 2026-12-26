// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package config

import "fmt"

// Values of acquisition.supplements.
const (
	SupplementsOff      = "off"
	SupplementsSamePage = "same_page"
)

// Per-job ceilings on browser-captured supplements. They bound what one opt-in
// can make papio fetch from a publisher; `papio jobs add-component` has no
// such ceiling because a person picks each file.
const (
	MaxSupplementsPerJob     = 10
	MaxSupplementBytesPerJob = 100 << 20
)

// Acquisition configures what papio files beside the main paper.
type Acquisition struct {
	// Supplements is "off" (the default, also when empty) or "same_page":
	// after the browser delivers a paper and it passes validation, also
	// download the supplementary PDFs its article page links on the same
	// origin, and record each as a `supplement` component of the job.
	Supplements string `toml:"supplements,omitempty"`
}

func (a Acquisition) validate() error {
	switch a.Supplements {
	case "", SupplementsOff, SupplementsSamePage:
		return nil
	}
	return fmt.Errorf("invalid acquisition.supplements %q (off or same_page)", a.Supplements)
}

// SupplementsEnabled reports whether a job whose policy pins policyMode may
// have its article page's supplements captured. Conservative mode never does:
// it promises no browser download at all.
func (c *Config) SupplementsEnabled(policyMode string) bool {
	return c.Acquisition.Supplements == SupplementsSamePage &&
		c.EffectiveAccessMode(policyMode) != ModeConservative
}
