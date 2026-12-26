// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSupplementsSettingIsOptInAndNeverConservative(t *testing.T) {
	for _, tc := range []struct {
		setting, configured, policy string
		want                        bool
	}{
		{"", ModeDelegated, "", false},
		{SupplementsOff, ModeDelegated, "", false},
		{SupplementsSamePage, ModeDelegated, "", true},
		{SupplementsSamePage, ModeAssisted, "", true},
		{SupplementsSamePage, ModeConservative, "", false},
		{SupplementsSamePage, ModeDelegated, ModeConservative, false},
		{SupplementsSamePage, "", ModeDelegated, false},
	} {
		cfg := Default()
		cfg.AccessMode, cfg.Acquisition.Supplements = tc.configured, tc.setting
		if err := cfg.validate(); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		if got := cfg.SupplementsEnabled(tc.policy); got != tc.want {
			t.Errorf("%+v: enabled = %v", tc, got)
		}
	}
}

func TestSupplementsSettingLoadsStrictly(t *testing.T) {
	load := func(body string) (Config, error) {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := load("access_mode = \"delegated\"\n[acquisition]\nsupplements = \"same_page\"\n")
	if err != nil || !cfg.SupplementsEnabled("") {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	if _, err := load("[acquisition]\nsupplements = \"everything\"\n"); err == nil || !strings.Contains(err.Error(), "acquisition.supplements") {
		t.Fatalf("unknown value: err=%v", err)
	}
}

// A saved config must stay readable by a daemon that predates the section, as
// long as the user has not turned the option on.
func TestDefaultConfigWritesNoAcquisitionSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := Default()
	cfg.AccessMode = ModeDelegated
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "acquisition") {
		t.Fatalf("default config names the new section:\n%s", raw)
	}
}
