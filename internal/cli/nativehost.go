// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/config"
	"papio/internal/nativehost"
)

// Native-host registration constants. The runtime dispatches to native-host
// mode by executable basename (nativehost.ExecName); browsers launch the host
// through the manifest named nativeHostManifestName.
const (
	nativeHostManifestName = "com.orgmentem.papio"
	nativeHostDescription  = "papio native-messaging host for institutional paper-acquisition handoff"
)

// Keep OS registration separate from manifest publication so fixture installs
// can exercise the complete file path without changing the user's registry.
// removeHostExecutable is nativehost.RemoveExecutable, swappable so uninstall
// tests can fail the executable step without touching the real install.
var (
	registerNativeManifest   = registerManifest
	deregisterNativeManifest = deregisterManifest
	removeHostExecutable     = nativehost.RemoveExecutable
)

// browserFamily determines a browser's native-messaging manifest format and how
// the daemon's origin check identifies it.
type browserFamily int

const (
	// familyChromium browsers (Chrome, Edge, Vivaldi, Brave, Opera, Chromium)
	// use allowed_origins with chrome-extension://<id>/ and share one allowlist.
	familyChromium browserFamily = iota
	// familyGecko browsers (Firefox and forks) use allowed_extensions with the
	// Gecko add-on id.
	familyGecko
)

// browserTarget is one browser's native-messaging registration site. Each
// Chromium fork and Firefox reads its own location, so papio registers the host
// with every browser the user has installed.
type browserTarget struct {
	id      string // stable id: "chrome","edge","vivaldi","brave","opera","chromium","firefox"
	label   string // human label
	family  browserFamily
	dir     string // directory holding the manifest file
	present bool   // browser appears installed (base profile dir exists)
}

// nativeHostManifest is a browser native-messaging host manifest. Metadata
// only: no secrets cross this file. Each browser receives exactly its own
// allowlist field so its native-messaging parser rejects the other format.
type nativeHostManifest struct {
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	Path              string   `json:"path"`
	Type              string   `json:"type"`
	AllowedOrigins    []string `json:"allowed_origins,omitempty"`
	AllowedExtensions []string `json:"allowed_extensions,omitempty"`
}

type manifestScope struct {
	chromeDir, firefoxDir string
	extensionID           string // optional restriction to one already authorized Chrome extension
}

// A directory override selects only the named browser(s), even when another
// browser has a registration in the user's default profile.
func (s manifestScope) targets() ([]browserTarget, error) {
	all, err := browserTargets()
	if err != nil || (s.chromeDir == "" && s.firefoxDir == "") {
		return all, err
	}
	targets := all[:0]
	for _, t := range all {
		switch t.id {
		case "chrome":
			t.dir = s.chromeDir
		case "firefox":
			t.dir = s.firefoxDir
		default:
			continue
		}
		if t.dir != "" {
			t.present = true
			targets = append(targets, t)
		}
	}
	return targets, nil
}

func (s manifestScope) chromeIDs(cfg config.Config) ([]string, error) {
	ids := cfg.Browser.ChromiumExtensionIDs()
	if s.extensionID == "" {
		return ids, nil
	}
	if s.chromeDir == "" || s.firefoxDir != "" {
		return nil, errors.New("--extension-id requires --manifest-dir alone")
	}
	if runtime.GOOS == "windows" {
		return nil, errors.New("Windows registers one native host for all Chrome profiles; --extension-id requires macOS or Linux")
	}
	id, _, err := resolveChromeExtensionID(s.extensionID)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(ids, id) {
		return nil, fmt.Errorf("extension %s is not in browser.extension_id or browser.extension_ids; check the ID in chrome://extensions", id)
	}
	return []string{id}, nil
}

// pathLines lists paths one per line under a heading line break.
func pathLines(paths []string) string {
	out := ""
	for _, p := range paths {
		out += "\n  " + p
	}
	return out
}

func findTarget(targets []browserTarget, id string) (browserTarget, bool) {
	for _, t := range targets {
		if t.id == id {
			return t, true
		}
	}
	return browserTarget{}, false
}

func chromiumManifest(hostPath string, chromeIDs []string) nativeHostManifest {
	origins := make([]string, len(chromeIDs))
	for i, id := range chromeIDs {
		origins[i] = "chrome-extension://" + id + "/"
	}
	return nativeHostManifest{
		Name:           nativeHostManifestName,
		Description:    nativeHostDescription,
		Path:           hostPath,
		Type:           "stdio",
		AllowedOrigins: origins,
	}
}

func geckoManifest(hostPath, firefoxID string) nativeHostManifest {
	return nativeHostManifest{
		Name:              nativeHostManifestName,
		Description:       nativeHostDescription,
		Path:              hostPath,
		Type:              "stdio",
		AllowedExtensions: []string{firefoxID},
	}
}

func newNativeHostCommand(opt *options) *cobra.Command {
	command := &cobra.Command{
		Use:         "native-host",
		Short:       "Manage browser native-messaging host registration",
		Annotations: map[string]string{"mcp:hidden": "true"},
	}
	var scope manifestScope
	var removeHost, dryRun bool

	install := &cobra.Command{
		Use:   "install",
		Short: "Register native-messaging host manifests and the host executable",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			result, err := installNativeHost(cfg, scope)
			if err != nil {
				return err
			}
			browsers := make([]map[string]any, 0, len(result.Installed))
			lines := ""
			for _, m := range result.Installed {
				browsers = append(browsers, map[string]any{"id": m.ID, "label": m.Label, "manifest_path": m.Path})
				lines += fmt.Sprintf("  %-16s %s\n", m.Label+":", m.Path)
			}
			return opt.printResult(map[string]any{
				"manifest_path":         result.ManifestPath,
				"firefox_manifest_path": result.FirefoxManifestPath,
				"symlink_path":          result.SymlinkPath,
				"executable":            result.Executable,
				"extension_id":          result.ExtensionID,
				"extension_ids":         result.ExtensionIDs,
				"firefox_extension_id":  result.FirefoxExtensionID,
				"browsers":              browsers,
			}, "Installed native host for %d browser(s):\n%s  host:            %s -> %s",
				len(result.Installed), lines, result.SymlinkPath, result.Executable)
		},
	}
	install.Flags().StringVar(&scope.chromeDir, "manifest-dir", "", "install the Chrome manifest here; skip other browsers unless named")
	install.Flags().StringVar(&scope.firefoxDir, "firefox-manifest-dir", "", "install the Firefox manifest here; skip other browsers unless named")
	install.Flags().StringVar(&scope.extensionID, "extension-id", "", "with --manifest-dir, reuse the installed host and allow only this configured Chrome ID or unpacked folder (macOS/Linux)")

	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove native-messaging host manifests and the host executable",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			targets, err := scope.targets()
			if err != nil {
				return err
			}
			overridden := scope.chromeDir != "" || scope.firefoxDir != ""
			// The shared host executable serves every installed browser, so an
			// override removes it only on request.
			withHost := !overridden || removeHost
			if dryRun {
				would := []string{}
				for _, t := range targets {
					path := filepath.Join(t.dir, nativeHostManifestName+".json")
					if _, err := os.Lstat(path); err == nil {
						would = append(would, path)
					}
				}
				if withHost {
					if _, err := os.Lstat(nativehost.ExecPath()); err == nil {
						would = append(would, nativehost.ExecPath())
					}
				}
				return opt.printResult(map[string]any{"dry_run": true, "would_remove": would},
					"Dry run: would remove %d native host artifact(s)%s", len(would), pathLines(would))
			}
			removed := make([]string, 0, len(targets)+2)
			// Uninstall is not atomic across browsers. When one fails, the
			// error names every manifest and registration already removed,
			// so the operator can tell which browsers still reach the host.
			var changed []string
			for _, t := range targets {
				path := filepath.Join(t.dir, nativeHostManifestName+".json")
				if err := os.Remove(path); err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						return partialNativeHostError("uninstall", t.label, err, changed)
					}
				} else {
					removed = append(removed, path)
					changed = append(changed, t.label+" manifest "+path+" removed")
				}
				removedKey, err := deregisterNativeManifest(t)
				if err != nil {
					return partialNativeHostError("uninstall", t.label, err, changed)
				}
				if removedKey {
					// Only Windows registers through HKCU; elsewhere the
					// manifest file is the whole registration.
					changed = append(changed, t.label+" registry key removed")
				}
			}
			var hostRemoved []string
			if withHost {
				hostRemoved, err = removeHostExecutable()
			}
			for _, path := range hostRemoved {
				changed = append(changed, "host executable "+path+" removed")
			}
			if err != nil {
				return partialNativeHostError("uninstall", "host executable", err, changed)
			}
			removed = append(removed, hostRemoved...)
			chromeT, _ := findTarget(targets, "chrome")
			firefoxT, _ := findTarget(targets, "firefox")
			result := map[string]any{
				"symlink_path": nativehost.ExecPath(),
				"removed":      removed,
			}
			if chromeT.dir != "" {
				result["manifest_path"] = filepath.Join(chromeT.dir, nativeHostManifestName+".json")
			}
			if firefoxT.dir != "" {
				result["firefox_manifest_path"] = filepath.Join(firefoxT.dir, nativeHostManifestName+".json")
			}
			return opt.printResult(result, "Removed %d native host artifact(s)%s", len(removed), pathLines(removed))
		},
	}
	uninstall.Long = "Remove the native-messaging manifests of every known browser (Chrome, Edge, Vivaldi, Brave, Opera, Chromium, Firefox) and the shared host executable. With --manifest-dir or --firefox-manifest-dir, act only on the named directories (Chrome manifest, Firefox manifest) and keep the host executable unless --remove-host is given. It asks for no confirmation. --dry-run lists the files it would remove; on Windows the run also removes each browser's HKCU registry key, which the dry run does not list. `papio native-host install` restores the registrations; after an uninstall with --manifest-dir or --firefox-manifest-dir, reinstall with the same directory flags."
	uninstall.Flags().StringVar(&scope.chromeDir, "manifest-dir", "", "remove only the Chrome manifest in this directory; other browsers and the host executable stay")
	uninstall.Flags().StringVar(&scope.firefoxDir, "firefox-manifest-dir", "", "remove only the Firefox manifest in this directory; other browsers and the host executable stay")
	uninstall.Flags().BoolVar(&removeHost, "remove-host", false, "with a directory override, also remove the shared host executable that every browser uses")
	uninstall.Flags().BoolVar(&dryRun, "dry-run", false, "list what would be removed without removing it")

	status := &cobra.Command{
		Use:   "status",
		Short: "Report native-messaging host registration state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			chromeIDs, err := scope.chromeIDs(cfg)
			if err != nil {
				return err
			}
			targets, err := scope.targets()
			if err != nil {
				return err
			}
			symlinkPath := nativehost.ExecPath()
			symlinkTarget, targetExists := nativehost.ExecTarget()
			result := map[string]any{
				"symlink_path":   symlinkPath,
				"symlink_target": symlinkTarget,
				"target_exists":  targetExists,
			}
			var text string
			browsers := make([]map[string]any, 0, len(targets))
			for _, t := range targets {
				path := filepath.Join(t.dir, nativeHostManifestName+".json")
				_, statErr := os.Stat(path)
				present := statErr == nil
				browsers = append(browsers, map[string]any{
					"id":               t.id,
					"label":            t.label,
					"installed":        t.present,
					"manifest_path":    path,
					"manifest_present": present,
				})
				switch t.id {
				case "chrome":
					id := cfg.Browser.ExtensionID
					if scope.extensionID != "" {
						id = chromeIDs[0]
					}
					result["manifest_path"], result["manifest_present"] = path, present
					result["extension_id"], result["extension_ids"] = id, chromeIDs
					text += fmt.Sprintf("manifest: %s (present=%t)\nextension_id: %s\n", path, present, id)
					if scope.extensionID != "" {
						err := verifyNativeHost(path, chromiumManifest(symlinkPath, chromeIDs))
						result["manifest_matches"] = err == nil
						if err != nil {
							result["manifest_problem"] = err.Error()
							text += "problem: " + err.Error() + "\n"
						} else {
							text += "manifest allows only this extension and points to the installed host\n"
						}
					}
				case "firefox":
					result["firefox_manifest_path"], result["firefox_manifest_present"] = path, present
					result["firefox_extension_id"] = cfg.Browser.FirefoxExtensionID
					text += fmt.Sprintf("firefox manifest: %s (present=%t)\nfirefox_extension_id: %s\n", path, present, cfg.Browser.FirefoxExtensionID)
				}
			}
			result["browsers"] = browsers
			text += fmt.Sprintf("symlink: %s -> %s (target_exists=%t)", symlinkPath, symlinkTarget, targetExists)
			if problem := nativehost.ExecTargetProblem(); problem != "" {
				result["target_problem"] = problem
				text += "\nproblem: " + problem
			}
			return opt.printResult(result, "%s", text)
		},
	}
	status.Flags().StringVar(&scope.chromeDir, "manifest-dir", "", "check the Chrome manifest here; skip other browsers unless named")
	status.Flags().StringVar(&scope.firefoxDir, "firefox-manifest-dir", "", "check the Firefox manifest here; skip other browsers unless named")
	status.Flags().StringVar(&scope.extensionID, "extension-id", "", "with --manifest-dir, verify the host path and exactly one configured Chrome ID or unpacked folder (macOS/Linux)")

	// An empty shell variable must not turn a scoped operation into a global one.
	for _, child := range []*cobra.Command{install, uninstall, status} {
		child.PreRunE = func(cmd *cobra.Command, _ []string) error {
			for _, name := range []string{"manifest-dir", "firefox-manifest-dir", "extension-id"} {
				if flag := cmd.Flags().Lookup(name); flag != nil && flag.Changed && strings.TrimSpace(flag.Value.String()) == "" {
					return fmt.Errorf("--%s must not be empty", name)
				}
			}
			return nil
		}
	}
	command.AddCommand(install, uninstall, status)
	return command
}

type installedManifest struct {
	ID    string
	Label string
	Path  string
}

type nativeHostInstallResult struct {
	ManifestPath        string
	FirefoxManifestPath string
	SymlinkPath         string
	Executable          string
	ExtensionID         string
	ExtensionIDs        []string
	FirefoxExtensionID  string
	Installed           []installedManifest
}

// installNativeHost is the shared registration implementation used by both the
// native-host subcommand and first-run setup. A single-origin manifest uses
// the existing host so it cannot repoint other profiles to a different binary.
func installNativeHost(cfg config.Config, scope manifestScope) (nativeHostInstallResult, error) {
	chromeIDs, err := scope.chromeIDs(cfg)
	if err != nil {
		return nativeHostInstallResult{}, err
	}
	targets, err := scope.targets()
	if err != nil {
		return nativeHostInstallResult{}, err
	}
	if scope.chromeDir == "" && scope.firefoxDir != "" {
		if cfg.Browser.FirefoxExtensionID == "" {
			return nativeHostInstallResult{}, errors.New("browser.firefox_extension_id is not set")
		}
	} else if len(chromeIDs) == 0 {
		return nativeHostInstallResult{}, fmt.Errorf("browser.extension_id is not set in %s: set it before installing the native host (32 chars a-p; the fixed Chrome extension ID)", cfg.Path)
	}

	// Pin the host symlink to the path this binary was invoked as, NOT the fully
	// symlink-resolved path. Resolving all the way turns a stable launcher (e.g.
	// Homebrew's /opt/homebrew/bin/papio, relinked on every upgrade) into a
	// versioned Caskroom path that `brew upgrade` later deletes, dangling the
	// host symlink and disconnecting the extension. The host's own launch-time
	// resolution (resolveExecutablePath) canonicalizes to the real binary, so
	// pinning the stable invocation path is both correct and upgrade-proof.
	var changed []string
	var exe, hostPath string
	dirMode, fileMode := os.FileMode(0o755), os.FileMode(0o644)
	if scope.extensionID != "" {
		var ok bool
		exe, ok = nativehost.ExecTarget()
		if !ok {
			return nativeHostInstallResult{}, errors.New("no installed native host; first run papio native-host install without --extension-id")
		}
		hostPath = nativehost.ExecPath()
		dirMode, fileMode = 0o700, 0o600
	} else {
		exe, err = os.Executable()
		if err != nil {
			return nativeHostInstallResult{}, err
		}
		hostPath, err = nativehost.InstallExecutable(exe)
		if err != nil {
			return nativeHostInstallResult{}, err
		}
		changed = append(changed, "host executable "+hostPath)
	}
	fail := func(label string, err error) (nativeHostInstallResult, error) {
		return nativeHostInstallResult{}, partialNativeHostError("install", label, err, changed)
	}

	firefoxID := cfg.Browser.FirefoxExtensionID

	result := nativeHostInstallResult{
		SymlinkPath: hostPath,
		Executable:  exe,
	}
	for _, t := range targets {
		if !t.present {
			continue
		}
		var manifest nativeHostManifest
		switch t.family {
		case familyChromium:
			result.ExtensionID, result.ExtensionIDs = chromeIDs[0], chromeIDs
			manifest = chromiumManifest(hostPath, chromeIDs)
		case familyGecko:
			if firefoxID == "" {
				continue
			}
			result.FirefoxExtensionID = firefoxID
			manifest = geckoManifest(hostPath, firefoxID)
		default:
			continue
		}
		if err := os.MkdirAll(t.dir, dirMode); err != nil {
			return fail(t.label, err)
		}
		path := filepath.Join(t.dir, nativeHostManifestName+".json")
		if err := writeManifestAtomic(path, manifest, fileMode); err != nil {
			return fail(t.label, err)
		}
		if err := registerNativeManifest(t, path); err != nil {
			changed = append(changed, t.label+" manifest "+path+" (written, not registered)")
			return fail(t.label, err)
		}
		if err := verifyNativeHost(path, manifest); err != nil {
			changed = append(changed, t.label+" manifest "+path+" (registered, failed verification)")
			return fail(t.label, err)
		}
		changed = append(changed, t.label+" manifest "+path)
		result.Installed = append(result.Installed, installedManifest{ID: t.id, Label: t.label, Path: path})
		switch t.id {
		case "chrome":
			result.ManifestPath = path
		case "firefox":
			result.FirefoxManifestPath = path
		}
	}
	return result, nil
}

// partialNativeHostError reports a native-host install or uninstall that
// stopped partway, naming every registration change already made. Those
// changes are not rolled back: restoring another binary's registration is not
// something papio can do safely, and the operator can re-run the command once
// the named browser's failure is fixed.
func partialNativeHostError(action, at string, err error, changed []string) error {
	if len(changed) == 0 {
		return fmt.Errorf("native-host %s: %s: %w", action, at, err)
	}
	return fmt.Errorf("native-host %s stopped at %s: %w; already changed: %s. Run `papio native-host status` to see each browser's state, then re-run `papio native-host %s` once %s is fixed",
		action, at, err, strings.Join(changed, "; "), action, at)
}

// Publish via a same-directory rename so Chrome never sees a partial manifest.
func writeManifestAtomic(path string, manifest nativeHostManifest, mode os.FileMode) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".papio-native-host-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// Presence alone does not establish which host or extension a browser will use.
func verifyNativeHost(manifestPath string, want nativeHostManifest) error {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("verifying native host manifest: %w", err)
	}
	var manifest nativeHostManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("verifying native host manifest %s: %w", manifestPath, err)
	}
	if manifest.Name != want.Name || manifest.Type != want.Type || manifest.Path != want.Path {
		return fmt.Errorf("manifest %s must name %s and use stdio with %s", manifestPath, want.Name, want.Path)
	}
	if !slices.Equal(manifest.AllowedOrigins, want.AllowedOrigins) || !slices.Equal(manifest.AllowedExtensions, want.AllowedExtensions) {
		return fmt.Errorf("manifest %s does not allow exactly the selected extension IDs", manifestPath)
	}
	if _, ok := nativehost.ExecTarget(); !ok {
		return fmt.Errorf("native host executable %s does not resolve to a real target", nativehost.ExecPath())
	}
	return nil
}
