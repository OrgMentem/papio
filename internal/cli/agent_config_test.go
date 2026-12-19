// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"papio/internal/agentcredential"
	"papio/internal/config"
	"papio/internal/credential"
)

// agentTestProgram is an absolute program path on the running platform. A
// rooted POSIX path has no volume, so Windows treats it as relative.
var agentTestProgram = map[bool]string{true: `C:\agent\agent.exe`, false: "/usr/local/bin/agent"}[runtime.GOOS == "windows"]

func TestAgentConfigSetAndRemoveUseUnifiedStore(t *testing.T) {
	for _, stdin := range []bool{true, false} {
		t.Run(map[bool]string{true: "stdin", false: "hidden"}[stdin], func(t *testing.T) {
			f := newCredentialCLIFixture(t)
			f.env["PAPIO_TYPESAFE_API_KEY"] = "legacy-private"
			prompted := false
			f.deps.readSecret = func(io.Reader) ([]byte, error) { prompted = true; return []byte("new-private"), nil }
			args := []string{"set"}
			if stdin {
				args = append(args, "--key-stdin")
			}
			if err := f.runAgent(args, "new-private\r\n"); err != nil {
				t.Fatal(err)
			}
			ref := f.reference("agent.typesafe")
			if prompted == stdin || f.config().Agent.Backend != "typesafe" || f.store.records[ref] != (credential.Record{Kind: credential.KindTypeSafe, APIKey: "new-private"}) || f.legacy.saved+f.legacy.loaded+f.legacy.deleted != 0 {
				t.Fatal("agent facade did not use unified credential path")
			}
			var result agentConfigResult
			if err := json.Unmarshal(f.out.Bytes(), &result); err != nil || result.RestartRequired == nil || !*result.RestartRequired || result.Credential != "stored" || result.EnvironmentOverride != "ignored" || result.Reference != ref {
				t.Fatal("agent setup receipt is incomplete")
			}
			f.assertNoSecret(nil, "new-private", "legacy-private")
			if err := f.runAgent([]string{"remove"}, ""); err != nil {
				t.Fatal(err)
			}
			if f.config().Agent != nil || f.store.deleted+f.legacy.deleted != 0 || f.store.records[ref].APIKey != "new-private" {
				t.Fatal("agent removal deleted shared credential or left enrollment")
			}
		})
	}
}

func TestAgentConfigStatusLegacyPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		enrolled       bool
		env            *string
		key            string
		err            error
		want, override string
		loads          int
	}{
		{name: "disabled", want: "not_configured", override: "unset"},
		{name: "stored", enrolled: true, key: "private-key", want: "stored", override: "unset", loads: 1},
		{name: "missing", enrolled: true, err: agentcredential.ErrNotFound, want: "missing", override: "unset", loads: 1},
		{name: "unavailable", enrolled: true, err: errors.New("private-store"), want: "unavailable", override: "unset", loads: 1},
		{name: "invalid saved", enrolled: true, key: "private\nkey", want: "invalid", override: "unset", loads: 1},
		{name: "environment wins", enrolled: true, env: stringPointer("private-env"), key: "private-key", want: "environment", override: "enabled"},
		{name: "empty environment disables", enrolled: true, env: stringPointer(""), key: "private-key", want: "not_configured", override: "disabled"},
		{name: "invalid environment", enrolled: true, env: stringPointer("private\nkey"), key: "private-key", want: "invalid", override: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCredentialCLIFixture(t)
			if tc.enrolled {
				cfg := f.config()
				cfg.Agent = &config.Agent{Backend: "typesafe"}
				f.write(cfg)
			}
			if tc.env != nil {
				f.env["PAPIO_TYPESAFE_API_KEY"] = *tc.env
			}
			f.legacy.key = tc.key
			f.legacy.err = tc.err
			if err := f.runAgent([]string{"status"}, ""); err != nil {
				t.Fatal(err)
			}
			var result agentConfigResult
			if err := json.Unmarshal(f.out.Bytes(), &result); err != nil || result.Credential != tc.want || result.EnvironmentOverride != tc.override || result.RestartRequired != nil || f.legacy.loaded != tc.loads {
				t.Fatalf("unexpected status: %s", f.out.String())
			}
			f.assertNoSecret(nil, "private-key", "private-store", "private-env", "private\nkey")
		})
	}
}
func stringPointer(s string) *string { return &s }

func TestAgentConfigExplicitReferenceNeverFallsBack(t *testing.T) {
	f := newCredentialCLIFixture(t)
	ref, _ := credential.NewReference()
	cfg := f.config()
	cfg.Agent = &config.Agent{Backend: "typesafe", CredentialRef: ref}
	f.write(cfg)
	f.legacy.key = "legacy-private"
	f.legacy.err = nil
	f.env["PAPIO_TYPESAFE_API_KEY"] = "env-private"
	if err := f.runAgent([]string{"status"}, ""); err != nil {
		t.Fatal(err)
	}
	var result agentConfigResult
	if err := json.Unmarshal(f.out.Bytes(), &result); err != nil || result.Credential != "missing" || result.EnvironmentOverride != "ignored" || f.legacy.loaded != 0 {
		t.Fatal("explicit ref fell back or misreported precedence")
	}
	f.assertNoSecret(nil, "legacy-private", "env-private")
}

func TestAgentConfigSecretArgumentsAndFailedRemove(t *testing.T) {
	f := newCredentialCLIFixture(t)
	err := f.runAgent([]string{"set", "accidental-private-key"}, "")
	if err == nil || strings.Contains(err.Error()+f.out.String(), "accidental-private-key") {
		t.Fatal("positional key echoed")
	}
	cfg := f.config()
	cfg.Agent = &config.Agent{Backend: "typesafe"}
	f.write(cfg)
	f.deps.saveConfig = func(config.Config, string, config.Snapshot) error { return errors.New("private-file-error") }
	err = f.runAgent([]string{"remove"}, "")
	if err == nil || f.config().Agent == nil || f.legacy.deleted+f.store.deleted != 0 {
		t.Fatal("failed removal changed config or credential")
	}
	f.assertNoSecret(err, "private-file-error")
}

func agentResult(t *testing.T, f *credentialCLIFixture) agentConfigResult {
	t.Helper()
	var result agentConfigResult
	decoder := json.NewDecoder(strings.NewReader(f.out.String()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		t.Fatalf("result %q: %v", f.out.String(), err)
	}
	return result
}

func TestAgentConfigSetOpenAIStoresKeyAndReportsOnlyTheHost(t *testing.T) {
	f := newCredentialCLIFixture(t)
	f.env["PAPIO_TYPESAFE_API_KEY"] = "legacy-private"
	args := []string{"set", "--backend", "openai", "--model", "gpt-4.1-mini", "--base-url", "https://llm.example/v1/private-path", "--key-stdin"}
	if err := f.runAgent(args, "openai-private\n"); err != nil {
		t.Fatal(err)
	}
	ref := f.reference("agent.typesafe")
	want := config.Agent{Backend: "openai", Model: "gpt-4.1-mini", BaseURL: "https://llm.example/v1/private-path", CredentialRef: ref}
	if got := f.config().Agent; got == nil || !reflect.DeepEqual(*got, want) || f.store.records[ref] != (credential.Record{Kind: credential.KindTypeSafe, APIKey: "openai-private"}) {
		t.Fatalf("agent=%+v record=%+v", got, f.store.records[ref])
	}
	result := agentResult(t, f)
	if result.Backend != "openai" || result.Model != "gpt-4.1-mini" || result.EndpointHost != "llm.example" || result.Credential != "stored" || result.Reference != ref || result.EnvironmentOverride != "ignored" {
		t.Fatalf("set result %+v", result)
	}
	if !strings.Contains(f.diagnostic.String(), "llm.example") {
		t.Fatal("set did not name the recipient")
	}
	f.assertNoSecret(nil, "openai-private", "legacy-private", "private-path")
	if err := f.runAgent([]string{"status"}, ""); err != nil {
		t.Fatal(err)
	}
	status := agentResult(t, f)
	if status.Backend != "openai" || status.Model != "gpt-4.1-mini" || status.EndpointHost != "llm.example" || status.Credential != "stored" || status.EnvironmentOverride != "ignored" {
		t.Fatalf("status %+v", status)
	}
	f.assertNoSecret(nil, "openai-private", "legacy-private", "private-path")
}

func TestAgentConfigSetOpenAILoopbackWithoutKey(t *testing.T) {
	f := newCredentialCLIFixture(t)
	args := []string{"set", "--backend", "openai", "--model", "qwen2.5:7b", "--base-url", "http://127.0.0.1:11434/v1", "--key-stdin"}
	if err := f.runAgent(args, "\n"); err != nil {
		t.Fatal(err)
	}
	got := f.config().Agent
	if got == nil || got.Backend != "openai" || got.CredentialRef != "" || f.store.saved != 0 {
		t.Fatalf("agent=%+v saved=%d", got, f.store.saved)
	}
	if result := agentResult(t, f); result.Credential != "not_configured" || result.EndpointHost != "127.0.0.1:11434" || result.Reference != "" {
		t.Fatalf("result %+v", result)
	}
	// A non-loopback endpoint refuses an empty key and changes nothing.
	before := f.bytes()
	err := f.runAgent([]string{"set", "--backend", "openai", "--model", "m", "--base-url", "https://llm.example/v1", "--key-stdin"}, "\n")
	if !errors.Is(err, credential.ErrInvalidRecord) || string(f.bytes()) != string(before) || f.store.saved != 0 {
		t.Fatalf("empty key for a remote endpoint: %v", err)
	}
}

func TestAgentConfigSetCommandUsesNoKey(t *testing.T) {
	f := newCredentialCLIFixture(t)
	if err := f.runAgent([]string{"set", "--key-stdin"}, "typesafe-private\n"); err != nil {
		t.Fatal(err)
	}
	old := f.reference("agent.typesafe")
	f.deps.readSecret = func(io.Reader) ([]byte, error) { t.Fatal("command backend prompted for a key"); return nil, nil }
	if err := f.runAgent([]string{"set", "--backend", "command", "--command", agentTestProgram, "--command", "--private-flag"}, ""); err != nil {
		t.Fatal(err)
	}
	want := config.Agent{Backend: "command", Command: []string{agentTestProgram, "--private-flag"}}
	if got := f.config().Agent; got == nil || !reflect.DeepEqual(*got, want) || f.store.saved != 1 || f.store.deleted != 0 {
		t.Fatalf("agent=%+v saved=%d deleted=%d", got, f.store.saved, f.store.deleted)
	}
	result := agentResult(t, f)
	if result.Credential != "not_used" || result.Command != agentTestProgram || result.PreviousReference != old || result.Reference != "" {
		t.Fatalf("result %+v", result)
	}
	if err := f.runAgent([]string{"status"}, ""); err != nil {
		t.Fatal(err)
	}
	if status := agentResult(t, f); status.Backend != "command" || status.Command != agentTestProgram || status.Credential != "not_used" {
		t.Fatalf("status %+v", status)
	}
	f.assertNoSecret(nil, "typesafe-private", "--private-flag")
}

// A changed backend never inherits the old key: the openai endpoint gets a
// fresh record, and the TypeSafe record is only retained.
func TestAgentConfigBackendChangeAsksForANewKey(t *testing.T) {
	f := newCredentialCLIFixture(t)
	if err := f.runAgent([]string{"set", "--model", "jev-1.13.0", "--key-stdin"}, "typesafe-private\n"); err != nil {
		t.Fatal(err)
	}
	old := f.reference("agent.typesafe")
	if got := f.config().Agent; got.Backend != "typesafe" || got.Model != "jev-1.13.0" {
		t.Fatalf("typesafe set: %+v", got)
	}
	if err := f.runAgent([]string{"set", "--backend", "openai", "--model", "m", "--base-url", "https://llm.example/v1", "--key-stdin"}, "openai-private\n"); err != nil {
		t.Fatal(err)
	}
	ref := f.reference("agent.typesafe")
	if ref == old || f.store.records[ref].APIKey != "openai-private" || f.store.records[old].APIKey != "typesafe-private" || agentResult(t, f).PreviousReference != old {
		t.Fatal("openai backend reused or lost the TypeSafe record")
	}
	// Without --backend the profile keeps openai and its settings.
	if err := f.runAgent([]string{"set", "--key-stdin"}, "rotated-private\n"); err != nil {
		t.Fatal(err)
	}
	if got := f.config().Agent; got.Backend != "openai" || got.Model != "m" || got.BaseURL != "https://llm.example/v1" || f.store.records[got.CredentialRef].APIKey != "rotated-private" {
		t.Fatalf("rotation changed settings: %+v", got)
	}
	// A backend change starts from a clean section.
	if err := f.runAgent([]string{"set", "--backend", "typesafe", "--key-stdin"}, "typesafe-again-private\n"); err != nil {
		t.Fatal(err)
	}
	if got := f.config().Agent; got.Backend != "typesafe" || got.Model != "" || got.BaseURL != "" {
		t.Fatalf("openai settings followed the change to typesafe: %+v", got)
	}
	f.assertNoSecret(nil, "typesafe-private", "openai-private", "rotated-private")
}

func TestAgentConfigSetRejectsInvalidSettingsBeforeAnyPrompt(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		key  string
	}{
		"openai without base url": {[]string{"--backend", "openai", "--model", "m"}, "agent.base_url"},
		"openai without model":    {[]string{"--backend", "openai", "--base-url", "https://llm.example/v1"}, "agent.model"},
		"openai remote http":      {[]string{"--backend", "openai", "--model", "m", "--base-url", "http://llm.example/v1"}, "agent.base_url"},
		"openai userinfo":         {[]string{"--backend", "openai", "--model", "m", "--base-url", "https://u:private@llm.example/v1"}, "agent.base_url"},
		"command for typesafe":    {[]string{"--command", agentTestProgram}, "agent.command"},
		"base url for typesafe":   {[]string{"--base-url", "https://llm.example/v1"}, "agent.base_url"},
		"relative command":        {[]string{"--backend", "command", "--command", "agent"}, "agent.command"},
		"command without argv":    {[]string{"--backend", "command"}, "agent.command"},
		"model for command":       {[]string{"--backend", "command", "--command", agentTestProgram, "--model", "m"}, "agent.model"},
		"unknown backend":         {[]string{"--backend", "local"}, "agent.backend"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCredentialCLIFixture(t)
			f.deps.readSecret = func(io.Reader) ([]byte, error) { t.Fatal("prompted before validation"); return nil, nil }
			before := f.bytes()
			err := f.runAgent(append([]string{"set"}, tc.args...), "")
			var usage *usageError
			if !errors.As(err, &usage) || !strings.Contains(err.Error(), tc.key) || string(f.bytes()) != string(before) || f.store.saved != 0 {
				t.Fatalf("err=%v", err)
			}
			f.assertNoSecret(err, "private")
		})
	}
}

// `config credentials status` reports the legacy TypeSafe variable as the
// profile's backend sees it: openai and command never read it.
func TestCredentialStatusEnvironmentOverrideFollowsTheBackend(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent *config.Agent
		want  string
	}{
		{"typesafe", &config.Agent{Backend: "typesafe"}, "enabled"},
		{"no section", nil, "enabled"},
		{"openai", &config.Agent{Backend: "openai", Model: "m", BaseURL: "https://llm.example/v1"}, "ignored"},
		{"command", &config.Agent{Backend: "command", Command: []string{agentTestProgram}}, "ignored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCredentialCLIFixture(t)
			cfg := f.config()
			cfg.Agent = tc.agent
			f.write(cfg)
			f.env["PAPIO_TYPESAFE_API_KEY"] = "legacy-private"
			if err := f.run([]string{"status", "agent.typesafe"}, ""); err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				Credentials []credentialStatusRow `json:"credentials"`
			}
			if err := json.Unmarshal(f.out.Bytes(), &envelope); err != nil || len(envelope.Credentials) != 1 || envelope.Credentials[0].EnvironmentOverride != tc.want {
				t.Fatalf("status %s: %v", f.out.String(), err)
			}
			f.assertNoSecret(nil, "legacy-private")
		})
	}
}

// Every path that enables agent decisions states what leaves the machine and
// what never does, before it reads a key.
func TestAgentDisclosureNamesWhatIsSentAndWhatIsNot(t *testing.T) {
	for name, run := range map[string]func(*credentialCLIFixture) error{
		"agent set typesafe": func(f *credentialCLIFixture) error {
			return f.runAgent([]string{"set", "--key-stdin"}, "private-key\n")
		},
		"agent set openai": func(f *credentialCLIFixture) error {
			return f.runAgent([]string{"set", "--backend", "openai", "--model", "m", "--base-url", "https://llm.example/v1", "--key-stdin"}, "private-key\n")
		},
		"agent set command": func(f *credentialCLIFixture) error {
			return f.runAgent([]string{"set", "--backend", "command", "--command", agentTestProgram}, "")
		},
		"credentials set": func(f *credentialCLIFixture) error {
			return f.run([]string{"set", "agent.typesafe", "--key-stdin"}, "private-key\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCredentialCLIFixture(t)
			if err := run(f); err != nil {
				t.Fatal(err)
			}
			text := f.diagnostic.String()
			for _, phrase := range []string{"DOI and title", "host, path and title", "120 lines of visible page text", "control labels with link host and path", "action history",
				"Query strings, fragments, cookies, password and card fields, and PDF bytes are never sent",
				"names only the source of a typed value", "is sent as page text"} {
				if !strings.Contains(text, phrase) {
					t.Fatalf("disclosure lacks %q: %s", phrase, text)
				}
			}
			if strings.Contains(text, "bounded titles") || strings.Contains(text, "typed values,") {
				t.Fatal("old disclosure printed")
			}
		})
	}
}
