// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAgentConfigurationEnrollment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := Default()
	cfg.AccessMode = ModeDelegated
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "[agent]") {
		t.Fatal("default config unexpectedly enrolls agent")
	}
	cfg.Agent = &Agent{Backend: "typesafe"}
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || got.Agent == nil || got.Agent.Backend != "typesafe" {
		t.Fatalf("agent=%v error=%v", got.Agent, err)
	}
	cfg.Agent.Backend = "unsupported"
	if err := Save(cfg, path); err == nil {
		t.Fatal("unknown backend accepted")
	}
	if err := os.WriteFile(path, []byte("[agent]\nbackend='typesafe'\napi_key='not-a-real-key'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("TOML secret field accepted")
	}
}

const agentTestRef = "keyring:0123456789abcdef0123456789abcdef"

// agentTestProgram is an absolute program path on the running platform. A
// rooted POSIX path has no volume, so Windows treats it as relative.
var agentTestProgram = map[bool]string{true: `C:\agent\agent.exe`, false: "/usr/local/bin/agent"}[runtime.GOOS == "windows"]

func loadAgentTOML(t *testing.T, section string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("access_mode='delegated'\n[agent]\n"+section), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

// A section written before the openai and command backends loads unchanged,
// and saving it writes no key an older binary would reject.
func TestAgentExistingTypeSafeConfigLoadsUnchanged(t *testing.T) {
	cfg, err := loadAgentTOML(t, "backend='typesafe'\ncredential_ref='"+agentTestRef+"'\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*cfg.Agent, Agent{Backend: "typesafe", CredentialRef: agentTestRef}) {
		t.Fatalf("agent = %+v", *cfg.Agent)
	}
	if limits := cfg.Agent.Limits(); limits != (AgentLimits{60, 600 * time.Second, 30 * time.Second}) {
		t.Fatalf("limits = %+v", limits)
	}
	path := filepath.Join(t.TempDir(), "saved.toml")
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	for _, key := range []string{"model", "base_url", "command", "max_decisions", "attempt_seconds", "request_seconds"} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("saved config gained %s:\n%s", key, raw)
		}
	}
}

func TestAgentValidCombinations(t *testing.T) {
	for name, section := range map[string]string{
		"typesafe model":     "backend='typesafe'\nmodel='jev-1.13.0'\n",
		"openai https":       "backend='openai'\nmodel='gpt-4.1-mini'\nbase_url='https://api.example.org/v1'\ncredential_ref='" + agentTestRef + "'\n",
		"openai loopback":    "backend='openai'\nmodel='qwen2.5:7b'\nbase_url='http://127.0.0.1:11434/v1'\n",
		"openai ipv6":        "backend='openai'\nmodel='m'\nbase_url='http://[::1]:8080/v1'\n",
		"command":            "backend='command'\ncommand=['" + agentTestProgram + "','--fast']\n",
		"command home":       "backend='command'\ncommand=['~/bin/agent']\n",
		"limit lower bounds": "backend='typesafe'\nmax_decisions=1\nattempt_seconds=30\nrequest_seconds=5\n",
		"limit upper bounds": "backend='typesafe'\nmax_decisions=500\nattempt_seconds=600\nrequest_seconds=40\n",
		"limits without one": "max_decisions=10\n",
	} {
		if _, err := loadAgentTOML(t, section); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	cfg, err := loadAgentTOML(t, "backend='command'\ncommand=['~/bin/agent','-x']\nmax_decisions=7\nattempt_seconds=45\nrequest_seconds=9\n")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if argv := cfg.Agent.CommandArgv(); argv[0] != filepath.Join(home, "bin/agent") || argv[1] != "-x" || cfg.Agent.Command[0] != "~/bin/agent" {
		t.Fatalf("argv = %v, config = %v", argv, cfg.Agent.Command)
	}
	if limits := cfg.Agent.Limits(); limits != (AgentLimits{7, 45 * time.Second, 9 * time.Second}) {
		t.Fatalf("limits = %+v", limits)
	}
	var none *Agent
	if none.Limits() != (AgentLimits{60, 600 * time.Second, 30 * time.Second}) || none.CommandArgv() != nil {
		t.Fatal("nil section defaults")
	}
}

func TestAgentInvalidCombinationsNameTheKey(t *testing.T) {
	for name, tc := range map[string]struct{ section, key string }{
		"unknown backend":           {"backend='local'\n", "agent.backend"},
		"openai without model":      {"backend='openai'\nbase_url='https://api.example.org/v1'\n", "agent.model"},
		"openai without base_url":   {"backend='openai'\nmodel='m'\n", "agent.base_url is required"},
		"openai http":               {"backend='openai'\nmodel='m'\nbase_url='http://api.example.org/v1'\n", "agent.base_url"},
		"openai loopback lookalike": {"backend='openai'\nmodel='m'\nbase_url='http://localhost.example.org/v1'\n", "agent.base_url"},
		"openai userinfo":           {"backend='openai'\nmodel='m'\nbase_url='https://u:p@api.example.org/v1'\n", "agent.base_url"},
		"openai query":              {"backend='openai'\nmodel='m'\nbase_url='https://api.example.org/v1?key=k'\n", "agent.base_url"},
		"openai relative":           {"backend='openai'\nmodel='m'\nbase_url='/v1'\n", "agent.base_url"},
		"bad model":                 {"backend='openai'\nmodel='bad model'\nbase_url='https://api.example.org/v1'\n", "agent.model"},
		"model for command":         {"backend='command'\ncommand=['" + agentTestProgram + "']\nmodel='m'\n", "agent.model"},
		"model without backend":     {"model='m'\n", "agent.model"},
		"base_url for typesafe":     {"backend='typesafe'\nbase_url='https://api.example.org/v1'\n", "agent.base_url"},
		"command for openai":        {"backend='openai'\nmodel='m'\nbase_url='https://api.example.org/v1'\ncommand=['" + agentTestProgram + "']\n", "agent.command"},
		"command missing":           {"backend='command'\n", "agent.command"},
		"command empty":             {"backend='command'\ncommand=[]\n", "agent.command"},
		"command relative":          {"backend='command'\ncommand=['agent']\n", "agent.command"},
		"command NUL":               {"backend='command'\ncommand=['" + agentTestProgram + "',\"a\\u0000b\"]\n", "agent.command"},
		"command credential":        {"backend='command'\ncommand=['" + agentTestProgram + "']\ncredential_ref='" + agentTestRef + "'\n", "agent.credential_ref"},
		"credential no backend":     {"credential_ref='" + agentTestRef + "'\n", "agent.credential_ref"},
		"max_decisions low":         {"max_decisions=-1\n", "agent.max_decisions"},
		"max_decisions high":        {"max_decisions=501\n", "agent.max_decisions"},
		"attempt_seconds low":       {"attempt_seconds=29\n", "agent.attempt_seconds"},
		"attempt_seconds high":      {"attempt_seconds=601\n", "agent.attempt_seconds"},
		"request_seconds low":       {"request_seconds=4\n", "agent.request_seconds"},
		"request_seconds high":      {"request_seconds=41\n", "agent.request_seconds"},
		"secret key":                {"backend='openai'\nmodel='m'\nbase_url='https://api.example.org/v1'\napi_key='not-a-real-key'\n", "api_key"},
	} {
		_, err := loadAgentTOML(t, tc.section)
		if err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s: error %v does not name %s", name, err, tc.key)
		}
		if err != nil && strings.Contains(err.Error(), "u:p@") {
			t.Errorf("%s: error quotes the value", name)
		}
	}
}

func TestAgentCredentialReferenceKeepsOpenAISettings(t *testing.T) {
	cfg := Default()
	cfg.AccessMode = ModeDelegated
	openai := &Agent{Backend: "openai", Model: "m", BaseURL: "https://api.example.org/v1", MaxDecisions: 9}
	cfg, err := cfg.WithAgent(openai)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := cfg.WithCredentialReference("agent.typesafe", agentTestRef)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Agent{Backend: "openai", Model: "m", BaseURL: "https://api.example.org/v1", MaxDecisions: 9, CredentialRef: agentTestRef}); !reflect.DeepEqual(*bound.Agent, want) {
		t.Fatalf("agent = %+v", *bound.Agent)
	}
	command, err := cfg.WithAgent(&Agent{Backend: "command", Command: []string{agentTestProgram}, RequestSeconds: 35})
	if err != nil {
		t.Fatal(err)
	}
	bound, err = command.WithCredentialReference("agent.typesafe", agentTestRef)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Agent{Backend: "typesafe", RequestSeconds: 35, CredentialRef: agentTestRef}); !reflect.DeepEqual(*bound.Agent, want) {
		t.Fatalf("binding a key to a command profile: %+v", *bound.Agent)
	}
	if command.Agent.Backend != "command" || command.Agent.Command[0] != agentTestProgram {
		t.Fatal("WithCredentialReference changed its receiver")
	}
	if _, err := cfg.WithAgent(&Agent{Backend: "openai"}); err == nil {
		t.Fatal("WithAgent accepted an invalid section")
	}
}
