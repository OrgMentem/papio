// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/credential"
	"papio/internal/daemon"
	"papio/internal/doctor"
	"papio/internal/ipc"
	"papio/internal/pdf"
	"papio/internal/store/storetest"
)

// TestSnapshotCreateVerifyRestore drives the commands through the daemon's
// router and opens the restored profile with the production bootstrap.
func TestSnapshotCreateVerifyRestore(t *testing.T) {
	ctx := context.Background()
	home := cliPrivateTestDir(t)
	isolateCLIProfile(t, home)
	dataDir := filepath.Join(home, "live")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := storetest.Seed(dataDir); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.AccessMode, cfg.DataDir = config.ModeConservative, dataDir
	cfg.Path = filepath.Join(home, "live.toml")
	const (
		readyRef   = "keyring:00000000000000000000000000000001"
		missingRef = "keyring:00000000000000000000000000000002"
		secret     = "SECRET-key"
	)
	for name, ref := range map[string]string{config.SourceOpenAlex: readyRef, config.SourceSemanticScholar: missingRef} {
		s := cfg.Sources[name]
		s.CredentialRef = ref
		cfg.Sources[name] = s
	}
	cfg.Browser.OpenURLBase = "https://resolver.example.test/openurl"
	cfg.Browser.EZproxyPrefix = "https://proxy.example.test/login?auth=local&QURL="
	cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID, cfg.Browser.LibKeyAPIKey = config.LibKeyModeAPI, 123, secret
	if err := config.Save(cfg, cfg.Path); err != nil {
		t.Fatal(err)
	}
	// The daemon's system is built without the references, so the test never
	// asks the operating system's credential store for them. The snapshot
	// reads the config file, not this copy.
	live := cfg
	live.Sources = config.Default().Sources
	system, err := bootstrap.New(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	router := api.Router(system)

	fake := &fakeCredentialConfigStore{records: map[string]credential.Record{readyRef: {Kind: credential.KindOpenAlex, APIKey: secret}}}
	deps := defaultCredentialConfigDependencies()
	deps.store, deps.prepareEnv = fake, nil
	run := func(configPath string, args ...string) (string, error) {
		var out, errOut bytes.Buffer
		opt := &options{configPath: configPath, jsonOutput: args[0] == "--json", out: &out, errOut: &errOut, daemonVersionChecked: true}
		opt.rpcCall = func(ctx context.Context, _, method string, params, result any) error {
			raw, err := json.Marshal(params)
			if err != nil {
				return err
			}
			body, rpcErr := router.Handle(ctx, ipc.Request{Protocol: ipc.ProtocolVersion, ID: "1", Method: method, Params: raw})
			if rpcErr != nil {
				return &ipc.RemoteError{Code: rpcErr.Code, Message: rpcErr.Message}
			}
			return json.Unmarshal(body, result)
		}
		opt.newAutostarter = func(socket string) *daemon.Autostarter {
			return &daemon.Autostarter{SocketPath: socket, Ready: func(context.Context, string) error { return nil }}
		}
		if opt.jsonOutput {
			args = args[1:]
		}
		command := newSnapshotCommandWithDependencies(opt, deps)
		command.SilenceUsage, command.SilenceErrors = true, true
		command.SetArgs(args)
		err := command.ExecuteContext(ctx)
		return out.String(), err
	}

	file := filepath.Join(home, "profile.papio-snapshot")
	if out, err := run(cfg.Path, "create", file); err != nil || !strings.Contains(out, "Wrote ") || !strings.Contains(out, "link instead of api for browser.libkey_mode") {
		t.Fatalf("create: %v\n%s", err, out)
	}
	if _, err := run(cfg.Path, "create", file); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second create: %v", err)
	}
	if out, err := run(cfg.Path, "verify", file); err != nil || !strings.Contains(out, "Verified ") {
		t.Fatalf("verify: %v\n%s", err, out)
	}

	restoredConfig, restoredData := filepath.Join(home, "restored.toml"), filepath.Join(home, "restored")
	out, err := run(restoredConfig, "restore", file, "--data-dir", restoredData)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "sources.semanticscholar is missing here") || strings.Contains(out, "sources.openalex") {
		t.Fatalf("restore did not name exactly the unresolved credential:\n%s", out)
	}
	if !strings.Contains(out, "browser.libkey_mode now uses link") || !strings.Contains(out, "credentials set browser.libkey") || strings.Contains(out, secret) {
		t.Fatalf("missing LibKey recovery instructions or secret disclosed: %s", out)
	}
	jsonOut, err := run(filepath.Join(home, "second.toml"), "--json", "restore", file, "--data-dir", filepath.Join(home, "second"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Credentials []credential.Status `json:"credentials"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Credentials) != 2 || strings.Contains(out+jsonOut, secret) {
		t.Fatalf("credentials = %+v", decoded.Credentials)
	}

	restored, err := config.Load(restoredConfig)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Browser.LibKeyMode != config.LibKeyModeLink || restored.Browser.LibKeyAPIKey != "" || restored.Browser.EZproxyPrefix != cfg.Browser.EZproxyPrefix {
		t.Fatal("restored profile lost its proxy or retained LibKey API access")
	}
	restored.Sources = config.Default().Sources
	second, err := bootstrap.New(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	report := doctor.Run(ctx, restored, second.Store, pdf.Capability{}, "", nil)
	found := false
	for _, check := range report.Checks {
		if check.Name == "database" || check.Name == "store" || strings.Contains(check.Name, "schema") {
			found = true
			if check.Status == doctor.Fail {
				t.Errorf("doctor %s: %s", check.Name, check.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("doctor reported no database check: %+v", report.Checks)
	}
	if err := second.Store.IntegrityCheck(ctx); err != nil {
		t.Fatal(err)
	}
}
