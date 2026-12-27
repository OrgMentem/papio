// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/nativehost"
)

// runCLI executes the root command with args, returning stdout, stderr, and err.
func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := NewRoot(&stdout, &stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

type nativeRegistrationCall struct{ browser, path string }

type nativeRegistrationFixture struct {
	installed []nativeRegistrationCall
	removed   []string
}

// writeTestConfig isolates the profile and records registration calls instead
// of writing Windows HKCU. Manifest and host publication still run normally.
func writeTestConfig(t *testing.T, extensionID, firefoxExtensionID string) (string, string, *nativeRegistrationFixture) {
	t.Helper()
	home := t.TempDir()
	isolateCLIProfile(t, home)
	registration := &nativeRegistrationFixture{}
	previousRegister, previousDeregister := registerNativeManifest, deregisterNativeManifest
	t.Cleanup(func() {
		registerNativeManifest, deregisterNativeManifest = previousRegister, previousDeregister
	})
	registerNativeManifest = func(target browserTarget, path string) error {
		// Registration must receive the just-published manifest for this host,
		// never a guessed/default path or a partially written file.
		if path != filepath.Join(target.dir, nativeHostManifestName+".json") {
			t.Fatalf("registration path = %q, target directory = %q", path, target.dir)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var manifest nativeHostManifest
		if err := json.Unmarshal(body, &manifest); err != nil || manifest.Path != nativehost.ExecPath() {
			t.Fatalf("registration received incomplete/wrong manifest: %+v, %v", manifest, err)
		}
		registration.installed = append(registration.installed, nativeRegistrationCall{target.id, path})
		return nil
	}
	deregisterNativeManifest = func(target browserTarget) (bool, error) {
		registration.removed = append(registration.removed, target.id)
		return true, nil
	}
	configDir := config.Dir()
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.Browser.ExtensionID = extensionID
	cfg.Browser.FirefoxExtensionID = firefoxExtensionID
	if err := config.Save(cfg, ""); err != nil {
		t.Fatalf("save config: %v", err)
	}
	// Install pins the host symlink to the invocation path (not the fully
	// symlink-resolved path), so the expected target is os.Executable() as-is.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	return configDir, exe, registration
}

func TestNativeHostInstallWritesBrowserManifestsAndSymlink(t *testing.T) {
	extID := strings.Repeat("a", 32) // valid 32-char a-p extension ID
	const firefoxID = "papio@orgmentem.com"
	_, exe, registration := writeTestConfig(t, extID, firefoxID)
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()

	_, stderr, err := runCLI(t, "--json", "native-host", "install", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err != nil {
		t.Fatalf("install: %v (%s)", err, stderr)
	}

	manifestPath := filepath.Join(manifestDir, nativeHostManifestName+".json")
	firefoxManifestPath := filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")
	wantRegistration := []nativeRegistrationCall{{"chrome", manifestPath}, {"firefox", firefoxManifestPath}}
	if !slices.Equal(registration.installed, wantRegistration) {
		t.Fatalf("registration calls = %v, want %v", registration.installed, wantRegistration)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read Chrome manifest: %v", err)
	}
	firefoxData, err := os.ReadFile(firefoxManifestPath)
	if err != nil {
		t.Fatalf("read Firefox manifest: %v", err)
	}
	var chromeKeys, firefoxKeys map[string]json.RawMessage
	if err := json.Unmarshal(data, &chromeKeys); err != nil {
		t.Fatalf("decode Chrome manifest keys: %v", err)
	}
	if err := json.Unmarshal(firefoxData, &firefoxKeys); err != nil {
		t.Fatalf("decode Firefox manifest keys: %v", err)
	}
	if _, ok := chromeKeys["allowed_extensions"]; ok {
		t.Fatal("Chrome manifest contains allowed_extensions")
	}
	if _, ok := firefoxKeys["allowed_origins"]; ok {
		t.Fatal("Firefox manifest contains allowed_origins")
	}

	var chromeManifest, firefoxManifest nativeHostManifest
	if err := json.Unmarshal(data, &chromeManifest); err != nil {
		t.Fatalf("decode Chrome manifest: %v (%q)", err, string(data))
	}
	if err := json.Unmarshal(firefoxData, &firefoxManifest); err != nil {
		t.Fatalf("decode Firefox manifest: %v (%q)", err, string(firefoxData))
	}
	symlinkPath := nativehost.ExecPath()
	for name, manifest := range map[string]nativeHostManifest{
		"Chrome":  chromeManifest,
		"Firefox": firefoxManifest,
	} {
		if manifest.Name != nativeHostManifestName {
			t.Fatalf("%s manifest name = %q", name, manifest.Name)
		}
		if manifest.Type != "stdio" {
			t.Fatalf("%s manifest type = %q", name, manifest.Type)
		}
		if manifest.Path != symlinkPath {
			t.Fatalf("%s manifest path = %q, want %q", name, manifest.Path, symlinkPath)
		}
	}
	wantOrigins := []string{"chrome-extension://" + extID + "/"}
	if len(chromeManifest.AllowedOrigins) != 1 || chromeManifest.AllowedOrigins[0] != wantOrigins[0] {
		t.Fatalf("Chrome allowed_origins = %v, want %v", chromeManifest.AllowedOrigins, wantOrigins)
	}
	if len(firefoxManifest.AllowedExtensions) != 1 || firefoxManifest.AllowedExtensions[0] != firefoxID {
		t.Fatalf("Firefox allowed_extensions = %v, want [%s]", firefoxManifest.AllowedExtensions, firefoxID)
	}

	// Manifest files are regular, public metadata. Windows permissions are
	// inherited ACLs; 0644 is the Unix-specific publication contract.
	for _, path := range []string{manifestPath, firefoxManifestPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("manifest is not regular: %v", info.Mode())
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
			t.Fatalf("manifest mode = %v, want 0644", info.Mode().Perm())
		}
	}

	// Unix installs a symlink. Windows installs a complete executable copy
	// and records its original path so daemon autostart resolves separately.
	target, exists := nativehost.ExecTarget()
	if !exists || target != exe {
		t.Fatalf("host target = %q, exists=%v; want %q", target, exists, exe)
	}
	if runtime.GOOS == "windows" {
		digest := func(path string) [32]byte {
			t.Helper()
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			h := sha256.New()
			if _, err := io.Copy(h, f); err != nil {
				t.Fatal(err)
			}
			return [32]byte(h.Sum(nil))
		}
		if digest(symlinkPath) != digest(exe) {
			t.Fatal("installed host differs from the original executable")
		}
	} else if linked, err := os.Readlink(symlinkPath); err != nil || linked != exe {
		t.Fatalf("host symlink = %q, %v; want %q", linked, err, exe)
	}

	// A second install is idempotent: no error, same manifests.
	if _, stderr, err := runCLI(t, "native-host", "install", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir); err != nil {
		t.Fatalf("second install: %v (%s)", err, stderr)
	}
	data2, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	firefoxData2, err := os.ReadFile(firefoxManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, data2) || !bytes.Equal(firefoxData, firefoxData2) {
		t.Fatal("manifest changed on re-install")
	}
	if !slices.Equal(registration.installed, append(wantRegistration, wantRegistration...)) {
		t.Fatalf("reinstallation registration calls = %v", registration.installed)
	}
}

func TestNativeHostStatusAndUninstall(t *testing.T) {
	extID := strings.Repeat("b", 32)
	const firefoxID = "papio@orgmentem.com"
	_, _, registration := writeTestConfig(t, extID, firefoxID)
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()
	manifestPath := filepath.Join(manifestDir, nativeHostManifestName+".json")
	firefoxManifestPath := filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")
	symlinkPath := nativehost.ExecPath()

	// Status before install: both manifests absent.
	before := statusJSON(t, manifestDir, firefoxManifestDir)
	if before["manifest_present"] != false || before["firefox_manifest_present"] != false {
		t.Fatalf("pre-install manifest presence = Chrome:%v Firefox:%v", before["manifest_present"], before["firefox_manifest_present"])
	}
	if before["extension_id"] != extID || before["firefox_extension_id"] != firefoxID {
		t.Fatalf("pre-install extension IDs = Chrome:%v Firefox:%v", before["extension_id"], before["firefox_extension_id"])
	}
	if before["target_exists"] != false {
		t.Fatalf("pre-install target_exists = %v", before["target_exists"])
	}

	if _, stderr, err := runCLI(t, "native-host", "install", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir); err != nil {
		t.Fatalf("install: %v (%s)", err, stderr)
	}

	// Status after install: both manifests present, target exists.
	after := statusJSON(t, manifestDir, firefoxManifestDir)
	if after["manifest_present"] != true || after["firefox_manifest_present"] != true {
		t.Fatalf("post-install manifest presence = Chrome:%v Firefox:%v", after["manifest_present"], after["firefox_manifest_present"])
	}
	if after["firefox_manifest_path"] != firefoxManifestPath {
		t.Fatalf("post-install firefox_manifest_path = %v", after["firefox_manifest_path"])
	}
	if after["target_exists"] != true {
		t.Fatalf("post-install target_exists = %v", after["target_exists"])
	}
	if after["symlink_path"] != symlinkPath {
		t.Fatalf("post-install symlink_path = %v", after["symlink_path"])
	}

	// Uninstall removes both manifests and the symlink.
	if _, stderr, err := runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir, "--remove-host"); err != nil {
		t.Fatalf("uninstall: %v (%s)", err, stderr)
	}
	for _, path := range []string{manifestPath, firefoxManifestPath, symlinkPath} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("artifact still present after uninstall %s: %v", path, err)
		}
	}

	// Repeat uninstall is idempotent.
	if _, stderr, err := runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir); err != nil {
		t.Fatalf("second uninstall: %v (%s)", err, stderr)
	}

	// Status after uninstall: both manifests absent again.
	gone := statusJSON(t, manifestDir, firefoxManifestDir)
	if gone["manifest_present"] != false || gone["firefox_manifest_present"] != false {
		t.Fatalf("post-uninstall manifest presence = Chrome:%v Firefox:%v", gone["manifest_present"], gone["firefox_manifest_present"])
	}
	if gone["target_exists"] != false {
		t.Fatalf("post-uninstall target_exists = %v", gone["target_exists"])
	}
	if !slices.Equal(registration.installed, []nativeRegistrationCall{{"chrome", manifestPath}, {"firefox", firefoxManifestPath}}) ||
		!slices.Equal(registration.removed, []string{"chrome", "firefox", "chrome", "firefox"}) {
		t.Fatalf("registration lifecycle = %+v", registration)
	}
}

func TestNativeHostInstallWithoutFirefoxWritesChromeOnly(t *testing.T) {
	extID := strings.Repeat("c", 32)
	_, _, registration := writeTestConfig(t, extID, "")
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()

	stdout, stderr, err := runCLI(t, "--json", "native-host", "install", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err != nil {
		t.Fatalf("install: %v (%s)", err, stderr)
	}
	if _, err := os.Stat(filepath.Join(manifestDir, nativeHostManifestName+".json")); err != nil {
		t.Fatalf("Chrome manifest missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")); !os.IsNotExist(err) {
		t.Fatalf("Firefox manifest written without Firefox extension ID: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode install result: %v", err)
	}
	if result["firefox_manifest_path"] != "" {
		t.Fatalf("firefox_manifest_path = %v, want empty", result["firefox_manifest_path"])
	}
	if !slices.Equal(registration.installed, []nativeRegistrationCall{{"chrome", filepath.Join(manifestDir, nativeHostManifestName+".json")}}) {
		t.Fatalf("Chrome-only registration = %+v", registration)
	}
}

func TestNativeHostInstallRequiresExtensionID(t *testing.T) {
	_, _, registration := writeTestConfig(t, "", "papio@orgmentem.com") // no Chrome extension_id
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()

	_, _, err := runCLI(t, "native-host", "install", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err == nil {
		t.Fatal("install without extension_id succeeded")
	}
	if !strings.Contains(err.Error(), "extension_id") {
		t.Fatalf("error does not mention extension_id: %v", err)
	}
	// Nothing should have been written.
	if _, statErr := os.Stat(filepath.Join(manifestDir, "com.orgmentem.papio.json")); !os.IsNotExist(statErr) {
		t.Fatalf("manifest written despite missing extension_id: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")); !os.IsNotExist(statErr) {
		t.Fatalf("Firefox manifest written despite missing Chrome extension_id: %v", statErr)
	}
	if len(registration.installed) != 0 || len(registration.removed) != 0 {
		t.Fatalf("invalid setup changed registration: %+v", registration)
	}
}

// Install and uninstall change one browser at a time and do not roll back.
// When a later browser failed, the error used to name only that failure, so
// the operator could not tell that an earlier browser now launched this binary
// (or no longer reached any host). The error must name what already changed.
func TestNativeHostPartialFailureNamesChangedRegistrations(t *testing.T) {
	extID := strings.Repeat("d", 32)
	const firefoxID = "papio@orgmentem.com"
	_, _, _ = writeTestConfig(t, extID, firefoxID)
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()
	manifestPath := filepath.Join(manifestDir, nativeHostManifestName+".json")
	firefoxManifestPath := filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")

	registerNativeManifest = func(target browserTarget, _ string) error {
		if target.id == "firefox" {
			return errors.New("registry write denied")
		}
		return nil
	}
	_, _, err := runCLI(t, "native-host", "install", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err == nil || !strings.Contains(err.Error(), "registry write denied") {
		t.Fatalf("install err = %v, want the Firefox failure", err)
	}
	for _, want := range []string{nativehost.ExecPath(), manifestPath, firefoxManifestPath + " (written, not registered)"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("install err = %q, want it to name already changed %q", err, want)
		}
	}

	deregisterNativeManifest = func(target browserTarget) (bool, error) {
		if target.id == "firefox" {
			return false, errors.New("registry delete denied")
		}
		return true, nil
	}
	_, _, err = runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err == nil || !strings.Contains(err.Error(), "registry delete denied") {
		t.Fatalf("uninstall err = %v, want the Firefox failure", err)
	}
	for _, want := range []string{manifestPath + " removed", firefoxManifestPath + " removed"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("uninstall err = %q, want it to name already removed %q", err, want)
		}
	}
}

// When the host executable step removes one path and then fails on the next
// (the Windows two-path removal), the partial-failure error must name the
// executable path already deleted, alongside the manifests removed before it.
func TestNativeHostUninstallFailureNamesRemovedExecutable(t *testing.T) {
	extID := strings.Repeat("e", 32)
	const firefoxID = "papio@orgmentem.com"
	_, _, _ = writeTestConfig(t, extID, firefoxID)
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()
	manifestPath := filepath.Join(manifestDir, nativeHostManifestName+".json")
	firefoxManifestPath := filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")
	for _, path := range []string{manifestPath, firefoxManifestPath} {
		if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	previousRemove := removeHostExecutable
	t.Cleanup(func() { removeHostExecutable = previousRemove })
	removeHostExecutable = func() ([]string, error) {
		return []string{nativehost.ExecPath()}, errors.New("target file locked")
	}
	_, _, err := runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir, "--remove-host")
	if err == nil || !strings.Contains(err.Error(), "target file locked") {
		t.Fatalf("uninstall err = %v, want the executable failure", err)
	}
	for _, want := range []string{
		manifestPath + " removed",
		firefoxManifestPath + " removed",
		"host executable " + nativehost.ExecPath() + " removed",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("uninstall err = %q, want it to name already removed %q", err, want)
		}
	}
}

// A deregistration that removed no key must not be reported as a removal. On
// Windows an already-absent registry key is success without deletion, so a
// later browser's failure must not claim that key as removed.
func TestNativeHostUninstallOmitsUnremovedRegistryKey(t *testing.T) {
	extID := strings.Repeat("f", 32)
	const firefoxID = "papio@orgmentem.com"
	_, _, _ = writeTestConfig(t, extID, firefoxID)
	manifestDir := t.TempDir()
	firefoxManifestDir := t.TempDir()
	manifestPath := filepath.Join(manifestDir, nativeHostManifestName+".json")
	firefoxManifestPath := filepath.Join(firefoxManifestDir, nativeHostManifestName+".json")
	for _, path := range []string{manifestPath, firefoxManifestPath} {
		if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	deregisterNativeManifest = func(target browserTarget) (bool, error) {
		if target.id == "firefox" {
			return false, errors.New("registry delete denied")
		}
		// Chrome's key was already absent: success, nothing removed.
		return false, nil
	}
	_, _, err := runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err == nil || !strings.Contains(err.Error(), "registry delete denied") {
		t.Fatalf("uninstall err = %v, want the Firefox failure", err)
	}
	if !strings.Contains(err.Error(), manifestPath+" removed") {
		t.Fatalf("uninstall err = %q, want it to name the removed Chrome manifest", err)
	}
	if strings.Contains(err.Error(), "registry key removed") {
		t.Fatalf("uninstall err = %q, claims a registry removal that did not happen", err)
	}
}

// A directory override must clean only that directory: the other browser's
// registration and the shared host executable stay unless --remove-host says so.
func TestNativeHostUninstallOverrideKeepsOtherBrowsersAndHost(t *testing.T) {
	_, _, registration := writeTestConfig(t, strings.Repeat("d", 32), "papio@orgmentem.com")
	manifestDir := t.TempDir()
	manifestPath := filepath.Join(manifestDir, nativeHostManifestName+".json")
	if err := os.WriteFile(manifestPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := nativehost.ExecPath()
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(host, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir, "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v (%s)", err, stderr)
	}
	if !strings.Contains(out, manifestPath) || strings.Contains(out, host) {
		t.Fatalf("dry run output = %q, want only the overridden manifest", out)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("dry run removed the manifest: %v", err)
	}
	if len(registration.removed) != 0 {
		t.Fatalf("dry run deregistered %v", registration.removed)
	}
	out, stderr, err = runCLI(t, "native-host", "uninstall", "--manifest-dir", manifestDir)
	if err != nil {
		t.Fatalf("uninstall: %v (%s)", err, stderr)
	}
	if !strings.Contains(out, manifestPath) {
		t.Fatalf("output = %q, want the removed path named", out)
	}
	if _, err := os.Lstat(host); err != nil {
		t.Fatalf("host executable was removed by a directory override: %v", err)
	}
	if !slices.Equal(registration.removed, []string{"chrome"}) {
		t.Fatalf("deregistered %v, want only chrome", registration.removed)
	}
}

func statusJSON(t *testing.T, manifestDir, firefoxManifestDir string) map[string]any {
	t.Helper()
	stdout, stderr, err := runCLI(t, "--json", "native-host", "status", "--manifest-dir", manifestDir, "--firefox-manifest-dir", firefoxManifestDir)
	if err != nil {
		t.Fatalf("status: %v (%s)", err, stderr)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("decode status: %v (%q)", err, stdout)
	}
	return out
}

func TestNativeHostInstallMultipleChromiumIDs(t *testing.T) {
	const primary = "abcdefghijklmnopabcdefghijklmnop"
	const secondary = "ponmlkjihgfedcbaponmlkjihgfedcba"
	writeTestConfig(t, primary, "")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Browser.ExtensionIDs = []string{secondary}
	if err := config.Save(cfg, ""); err != nil {
		t.Fatalf("save config: %v", err)
	}
	manifestDir := t.TempDir()
	if _, stderr, err := runCLI(t, "native-host", "install", "--manifest-dir", manifestDir); err != nil {
		t.Fatalf("install: %v (%s)", err, stderr)
	}
	data, err := os.ReadFile(filepath.Join(manifestDir, nativeHostManifestName+".json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m nativeHostManifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	want := []string{"chrome-extension://" + primary + "/", "chrome-extension://" + secondary + "/"}
	if strings.Join(m.AllowedOrigins, ",") != strings.Join(want, ",") {
		t.Fatalf("allowed_origins = %v, want %v", m.AllowedOrigins, want)
	}
}

func TestNativeHostSingleOriginProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support per-profile registration")
	}
	primary := strings.Repeat("a", 32)
	_, exe, registration := writeTestConfig(t, primary, "papio@orgmentem.com")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := chromeUnpackedID(dir)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Browser.ExtensionIDs = []string{id}
	if err := config.Save(cfg, ""); err != nil {
		t.Fatal(err)
	}
	hosts := filepath.Join(t.TempDir(), "NativeMessagingHosts")
	path := filepath.Join(hosts, nativeHostManifestName+".json")
	install := func() error {
		_, _, err := runCLI(t, "native-host", "install", "--manifest-dir", hosts, "--extension-id", dir)
		return err
	}
	if err := install(); err == nil || !strings.Contains(err.Error(), "no installed native host") {
		t.Fatalf("profile install without an existing host: %v", err)
	}
	host, err := nativehost.InstallExecutable(exe)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(host)
	if err != nil {
		t.Fatal(err)
	}
	if err := install(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(host)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("profile install replaced the shared host: %v", err)
	}
	if !slices.Equal(registration.installed, []nativeRegistrationCall{{"chrome", path}}) {
		t.Fatalf("unexpected registrations: %v", registration.installed)
	}
	for name, mode := range map[string]os.FileMode{hosts: 0o700, path: 0o600} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("expected %s mode %o, got %v (%v)", name, mode, info, err)
		}
	}
	var m nativeHostManifest
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &m) != nil || m.Path != host ||
		!slices.Equal(m.AllowedOrigins, []string{"chrome-extension://" + id + "/"}) {
		t.Fatalf("profile manifest = %s (%v)", data, err)
	}
	check := func(match bool) {
		t.Helper()
		out, _, err := runCLI(t, "native-host", "status", "--json", "--manifest-dir", hosts, "--extension-id", id)
		var status map[string]any
		if err != nil || json.Unmarshal([]byte(out), &status) != nil ||
			status["manifest_matches"] != match || status["extension_id"] != id ||
			status["firefox_manifest_path"] != nil || (!match && status["manifest_problem"] == nil) {
			t.Fatalf("wanted manifest_matches=%v, got %s (%v)", match, out, err)
		}
	}
	check(true)
	for _, wrong := range []nativeHostManifest{
		chromiumManifest(host, []string{id, primary}),
		chromiumManifest(host+"-old", []string{id}),
	} {
		if err := writeManifestAtomic(path, wrong, 0o600); err != nil {
			t.Fatal(err)
		}
		check(false)
	}
}

func TestNativeHostRejectsAmbiguousScopeBeforeChangingAnything(t *testing.T) {
	id := strings.Repeat("a", 32)
	_, _, registration := writeTestConfig(t, id, "papio@orgmentem.com")
	dir := t.TempDir()
	for _, args := range [][]string{
		{"install", "--extension-id", id},
		{"install", "--manifest-dir", dir, "--extension-id", strings.Repeat("c", 32)},
		{"install", "--manifest-dir", dir, "--extension-id", ""},
		{"install", "--manifest-dir", dir, "--firefox-manifest-dir", t.TempDir(), "--extension-id", id},
		{"install", "--manifest-dir", ""},
		{"uninstall", "--firefox-manifest-dir", " "},
	} {
		if _, _, err := runCLI(t, append([]string{"native-host"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := os.Lstat(nativehost.ExecPath()); !os.IsNotExist(err) || len(registration.installed)+len(registration.removed) != 0 {
		t.Fatalf("invalid scope changed host or browsers: %v, %+v", err, registration)
	}
}

func TestNativeHostDirectoryOverridesSelectOnlyNamedBrowser(t *testing.T) {
	_, _, registration := writeTestConfig(t, strings.Repeat("a", 32), "papio@orgmentem.com")
	for _, tc := range []struct{ flag, browser string }{
		{"--manifest-dir", "chrome"}, {"--firefox-manifest-dir", "firefox"},
	} {
		dir := t.TempDir()
		registration.installed = nil
		if _, _, err := runCLI(t, "native-host", "install", tc.flag, dir); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(registration.installed, []nativeRegistrationCall{{tc.browser, filepath.Join(dir, nativeHostManifestName+".json")}}) {
			t.Fatalf("%s affected other browsers: %v", tc.flag, registration.installed)
		}
		out, _, err := runCLI(t, "native-host", "status", "--json", tc.flag, dir)
		var status struct{ Browsers []struct{ ID string } }
		if err != nil || json.Unmarshal([]byte(out), &status) != nil || len(status.Browsers) != 1 || status.Browsers[0].ID != tc.browser {
			t.Fatalf("%s status: %s (%v)", tc.flag, out, err)
		}
	}
}

func TestBrowserTargetsDetectsInstalledForks(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("fork detection assertions are unix-path specific")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	targets, err := browserTargets()
	if err != nil {
		t.Fatalf("browserTargets: %v", err)
	}
	edge, ok := findTarget(targets, "edge")
	if !ok {
		t.Fatal("edge is not modeled")
	}
	if edge.present {
		t.Fatal("edge must be absent before its profile dir exists")
	}
	if err := os.MkdirAll(filepath.Dir(edge.dir), 0o755); err != nil {
		t.Fatalf("create edge profile dir: %v", err)
	}

	targets, err = browserTargets()
	if err != nil {
		t.Fatalf("browserTargets: %v", err)
	}
	for _, tc := range []struct {
		id          string
		wantPresent bool
	}{
		{"chrome", true},   // baseline, always present
		{"firefox", true},  // baseline, always present
		{"edge", true},     // profile dir now exists
		{"brave", false},   // no profile dir
		{"vivaldi", false}, // no profile dir
	} {
		target, ok := findTarget(targets, tc.id)
		if !ok {
			t.Fatalf("%s not modeled", tc.id)
		}
		if target.present != tc.wantPresent {
			t.Fatalf("%s present = %t, want %t", tc.id, target.present, tc.wantPresent)
		}
	}
}
