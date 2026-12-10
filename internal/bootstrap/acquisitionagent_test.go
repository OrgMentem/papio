// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package bootstrap

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"papio/internal/acquisitionagent"
	"papio/internal/config"
	"papio/internal/store/storetest"
)

// Credential precedence and enrollment belong to runtimecredential and are
// pinned there; this test pins what bootstrap adds on top: the acquisition key
// never reaches child processes, and an unusable optional key never stops
// ordinary acquisition from starting.
func TestAcquisitionKeyIsRemovedAndNeverBlocksOrdinaryBootstrap(t *testing.T) {
	for _, tc := range []struct{ name, key string }{
		{"enabled", "synthetic-key"}, // betterleaks:allow -- synthetic test input, never sent
		{"disabled", ""},
		{"invalid", "invalid\nfixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PAPIO_TYPESAFE_API_KEY", tc.key)
			cfg := config.Default()
			cfg.DataDir = storetest.DataDir(t)
			cfg.AccessMode = config.ModeConservative
			cfg.PDF.OCREnabled = false
			cfg.Zotio.AutoEnrich = false
			system, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := system.Close(); err != nil {
					t.Error(err)
				}
			})
			if system.App == nil || len(system.App.Resolvers) == 0 || system.Browser == nil {
				t.Fatal("ordinary acquisition was not wired")
			}
			if _, present := os.LookupEnv("PAPIO_TYPESAFE_API_KEY"); present {
				t.Fatal("credential remains in child environment")
			}
		})
	}
}

type recordingInstaller struct {
	backend      acquisitionagent.Backend
	installed    bool
	maxDecisions int
	attempt      time.Duration
	request      time.Duration
}

func (r *recordingInstaller) SetAcquisitionBackend(b acquisitionagent.Backend) {
	r.backend, r.installed = b, true
}

func (r *recordingInstaller) SetAgentLimits(maxDecisions int, attempt, request time.Duration) {
	r.maxDecisions, r.attempt, r.request = maxDecisions, attempt, request
}

func TestInstallAcquisitionAgentConstructsTheConfiguredBackend(t *testing.T) {
	limits := func(agent *config.Agent) *config.Agent {
		agent.MaxDecisions, agent.AttemptSeconds, agent.RequestSeconds = 12, 300, 35
		return agent
	}
	for _, tc := range []struct {
		name       string
		agent      *config.Agent
		key        string
		want       string // backend type, "" for none
		diagnostic bool
	}{
		{name: "legacy environment key without a section", key: "synthetic-key", want: "*acquisitionagent.TypeSafe"},
		{name: "no key", agent: &config.Agent{Backend: "typesafe"}},
		{name: "typesafe", agent: &config.Agent{Backend: "typesafe", Model: "jev-1.13.0"}, key: "synthetic-key", want: "*acquisitionagent.TypeSafe"},
		{name: "openai", agent: limits(&config.Agent{Backend: "openai", Model: "m", BaseURL: "https://llm.example/v1"}), key: "synthetic-key", want: "*acquisitionagent.OpenAI"},
		{name: "openai loopback without key", agent: &config.Agent{Backend: "openai", Model: "m", BaseURL: "http://127.0.0.1:11434/v1"}, want: "*acquisitionagent.OpenAI"},
		{name: "openai without key", agent: &config.Agent{Backend: "openai", Model: "m", BaseURL: "https://llm.example/v1"}, diagnostic: true},
		{name: "command", agent: limits(&config.Agent{Backend: "command", Command: []string{"/bin/true"}}), want: "*acquisitionagent.Command"},
		{name: "invalid key", agent: &config.Agent{Backend: "typesafe"}, key: "synthetic key", diagnostic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agent = tc.agent
			var target recordingInstaller
			var diagnostics strings.Builder
			installAcquisitionAgent(&target, cfg, tc.key, &diagnostics)
			got := ""
			if target.backend != nil {
				got = fmt.Sprintf("%T", target.backend)
			}
			if !target.installed || got != tc.want || (diagnostics.Len() != 0) != tc.diagnostic {
				t.Fatalf("backend=%s diagnostics=%q", got, diagnostics.String())
			}
			if strings.Contains(diagnostics.String(), "synthetic") {
				t.Fatal("key in diagnostic")
			}
			want := cfg.Agent.Limits()
			if target.maxDecisions != want.MaxDecisions || target.attempt != want.Attempt || target.request != want.Request {
				t.Fatalf("limits %d %s %s", target.maxDecisions, target.attempt, target.request)
			}
		})
	}
	var target recordingInstaller
	cfg := config.Default()
	cfg.Agent = limits(&config.Agent{Backend: "command", Command: []string{"/bin/true"}})
	installAcquisitionAgent(&target, cfg, "", io.Discard)
	if target.maxDecisions != 12 || target.attempt != 5*time.Minute || target.request != 35*time.Second {
		t.Fatalf("configured ceilings not installed: %d %s %s", target.maxDecisions, target.attempt, target.request)
	}
}

// A configured backend that cannot be constructed leaves ordinary acquisition
// starting normally.
func TestUnconstructableBackendNeverBlocksOrdinaryBootstrap(t *testing.T) {
	// Another test may have consumed the variable; present it explicitly.
	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	cfg := config.Default()
	cfg.DataDir = storetest.DataDir(t)
	cfg.AccessMode = config.ModeConservative
	cfg.PDF.OCREnabled = false
	cfg.Zotio.AutoEnrich = false
	cfg.Agent = &config.Agent{Backend: "openai", Model: "m", BaseURL: "https://llm.example/v1"}
	system, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := system.Close(); err != nil {
			t.Error(err)
		}
	})
	if system.App == nil || len(system.App.Resolvers) == 0 || system.Browser == nil {
		t.Fatal("ordinary acquisition was not wired")
	}
}
