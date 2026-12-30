// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/browser"
	"papio/internal/config"
	"papio/internal/ipc"
)

func TestBrowserSessionsRendersBrowserFamily(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method != "browser.sessions_v3" {
			t.Fatalf("method = %q, want browser.sessions_v3", method)
		}
		*result.(*browserSessionsResult) = browserSessionsResult{Sessions: []browser.SessionSummary{
			{ID: "aaaa1111aaaa1111", Browser: "chrome", Holder: true, ExtensionVersion: "0.15.0", LastSyncAt: "2026-07-21T12:00:05Z"},
			{ID: "bbbb2222bbbb2222", Browser: "firefox", ExtensionVersion: "0.15.0", LastSyncAt: "2026-07-21T12:00:04Z"},
			{ID: "cccc3333cccc3333", Browser: "other", ExtensionVersion: "0.15.0", LastSyncAt: "2026-07-21T12:00:03Z"},
		}}
		return nil
	})
	root.SetArgs([]string{"browser", "sessions"})
	if err := root.Execute(); err != nil {
		t.Fatalf("sessions: %v (%s)", err, stderr.String())
	}
	for _, line := range []string{"aaaa1111aaaa\tchrome\tholder\t", "bbbb2222bbbb\tfirefox\tpending\t", "cccc3333cccc\t-\tpending\t"} {
		if !strings.Contains(stdout.String(), line) {
			t.Fatalf("sessions output = %q, missing %q", stdout.String(), line)
		}
	}
}

func TestBrowserSessionsShowsWorkerBuild(t *testing.T) {
	const a = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name     string
		features []string
		v2Only   bool
		want     string
	}{
		{name: "clean", features: []string{"page_capture_v1", "build_" + a}, want: "aaaaaaaaaaaa"},
		{name: "dirty", features: []string{"build_" + a + "_dirty"}, want: "aaaaaaaaaaaa (dirty)"},
		{name: "unstamped", features: []string{"page_capture_v1"}, want: "unknown"},
		{name: "two stamps", features: []string{"build_" + a, "build_" + b}, want: "unknown"},
		{name: "clean and dirty", features: []string{"build_" + a, "build_" + a + "_dirty"}, want: "unknown"},
		{name: "short", features: []string{"build_" + a[:39]}, want: "unknown"},
		{name: "uppercase", features: []string{"build_" + strings.ToUpper(a)}, want: "unknown"},
		{name: "extra suffix", features: []string{"build_" + a + "_dirty_dirty"}, want: "unknown"},
		{name: "malformed second stamp", features: []string{"build_" + a, "build_x"}, want: "unknown"},
		{name: "older daemon", v2Only: true, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
				if tc.v2Only && method == "browser.sessions_v3" {
					return &ipc.RemoteError{Code: "unknown_method"}
				}
				if want := map[bool]string{true: "browser.sessions_v2", false: "browser.sessions_v3"}[tc.v2Only]; method != want {
					t.Fatalf("method = %q, want %q", method, want)
				}
				*result.(*browserSessionsResult) = browserSessionsResult{Sessions: []browser.SessionSummary{
					{ID: "aaaa1111aaaa1111", Browser: "chrome", Holder: true, Features: tc.features},
				}}
				return nil
			})
			root.SetArgs([]string{"browser", "sessions"})
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(stdout.String(), "\tbuild "+tc.want+"\n") {
				t.Fatalf("sessions output = %q, want build %q", stdout.String(), tc.want)
			}
		})
	}
}

func TestBrowserSessionsJSONWithOlderDaemon(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method == "browser.sessions_v3" {
			return &ipc.RemoteError{Code: "unknown_method"}
		}
		if method != "browser.sessions_v2" {
			t.Fatalf("unexpected fallback to %s", method)
		}
		*result.(*browserSessionsResult) = browserSessionsResult{Sessions: []browser.SessionSummary{
			{ID: "original", Browser: "chrome", Holder: true},
		}}
		return nil
	})
	root.SetArgs([]string{"browser", "sessions", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	var result browserSessionsResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || len(result.Sessions) != 1 ||
		result.Sessions[0].ID != "original" || result.Sessions[0].AdapterVersions != nil {
		t.Fatalf("older daemon: %s, %v", stdout.String(), err)
	}
}

func TestBrowserUseLatestPicksNewestPendingSession(t *testing.T) {
	var claimed string
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "browser.sessions":
			*result.(*browserSessionsResult) = browserSessionsResult{Sessions: []browser.SessionSummary{
				{ID: "aaaa1111aaaa1111", Holder: true, ExtensionVersion: "0.3.1", LastSyncAt: "2026-07-21T12:00:05Z"},
				// Non-holder sessions arrive newest-sync first, per Bridge.Sessions.
				{ID: "bbbb2222bbbb2222", Holder: false, ExtensionVersion: "0.4.0", LastSyncAt: "2026-07-21T12:00:04Z"},
				{ID: "cccc3333cccc3333", Holder: false, ExtensionVersion: "0.2.0", LastSyncAt: "2026-07-21T11:00:00Z"},
			}}
			return nil
		case "browser.claim":
			claimed = params.(map[string]string)["session_id"]
			// The RunE decodes into an anonymous struct; round-trip through
			// JSON instead of type-asserting a private shape.
			encoded, err := json.Marshal(map[string]any{"claimed": true, "session_id": claimed})
			if err != nil {
				return err
			}
			return json.Unmarshal(encoded, result)
		default:
			t.Fatalf("unexpected method %q", method)
			return nil
		}
	})
	root.SetArgs([]string{"browser", "use", "--latest"})
	if err := root.Execute(); err != nil {
		t.Fatalf("browser use --latest: %v (%s)", err, stderr.String())
	}
	if claimed != "bbbb2222bbbb2222" {
		t.Fatalf("claimed = %q, want the newest pending session", claimed)
	}
}

func TestBrowserUseRequiresExactlyOneSelector(t *testing.T) {
	for _, args := range [][]string{
		{"browser", "use"},
		{"browser", "use", "abc123", "--latest"},
	} {
		var stdout, stderr bytes.Buffer
		root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, _ any) error {
			return errors.New("no RPC expected for " + method)
		})
		root.SetArgs(args)
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "exactly one") {
			t.Fatalf("args %v: err = %v, want selector error", args, err)
		}
	}
}

func TestBrowserUseLatestWithoutPendingErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method != "browser.sessions" {
			t.Fatalf("unexpected method %q", method)
		}
		*result.(*browserSessionsResult) = browserSessionsResult{Sessions: []browser.SessionSummary{
			{ID: "aaaa1111aaaa1111", Holder: true, ExtensionVersion: "0.4.0"},
		}}
		return nil
	})
	root.SetArgs([]string{"browser", "use", "--latest"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "no other browser session") {
		t.Fatalf("err = %v, want no-other-session error", err)
	}
}

func TestBrowserReloadAttributesObservedHolder(t *testing.T) {
	holderBefore := browser.SessionSummary{ID: "holder-old", Holder: true, ExtensionVersion: "0.15.0"}
	siblingBefore := browser.SessionSummary{ID: "sibling-old", ExtensionVersion: "0.15.0"}
	holderAfter := browser.SessionSummary{ID: "holder-new", Holder: true, ExtensionVersion: "0.15.0"}
	siblingAfter := browser.SessionSummary{ID: "sibling-old", ExtensionVersion: "0.15.0"}

	initialSessionsErr := errors.New("initial sessions unavailable")
	reloadVersionErr := errors.New("browser extension v0.14.0 does not support dev_reload (needs v0.15.0)")
	observationErr := errors.New("observed sessions unavailable")

	tests := []struct {
		name            string
		args            []string
		before          []browser.SessionSummary
		after           []browser.SessionSummary
		initialErr      error
		reloadErr       error
		observationErr  error
		cancelContext   bool
		wantErr         error
		wantErrContains string
		wantOutContains []string
	}{
		{
			name:            "attributed success",
			before:          []browser.SessionSummary{holderBefore, siblingBefore},
			after:           []browser.SessionSummary{holderAfter, siblingAfter},
			wantOutContains: []string{"holder-old", "holder-new"},
		},
		{
			name:            "already-known sibling theft",
			before:          []browser.SessionSummary{holderBefore, siblingBefore},
			after:           []browser.SessionSummary{{ID: "sibling-old", Holder: true}, {ID: "holder-new"}},
			wantErrContains: "already-connected browser",
		},
		{
			name:            "new holder is ambiguous when sibling disappeared",
			before:          []browser.SessionSummary{holderBefore, siblingBefore},
			after:           []browser.SessionSummary{{ID: "sibling-new", Holder: true}},
			wantErrContains: "cannot be attributed",
		},
		{
			name:            "zero timeout reports dispatch without observation",
			args:            []string{"--timeout=0"},
			before:          []browser.SessionSummary{holderBefore},
			wantOutContains: []string{"reload-123", "holder-old", "not waiting"},
		},
		{
			name:            "no holder",
			before:          []browser.SessionSummary{{ID: "sibling-old"}},
			wantErrContains: "no connected browser session is the current holder",
		},
		{
			name:       "initial session observation failure",
			before:     []browser.SessionSummary{holderBefore},
			initialErr: initialSessionsErr,
			wantErr:    initialSessionsErr,
		},
		{
			name:            "unsupported extension reload failure",
			before:          []browser.SessionSummary{holderBefore},
			reloadErr:       reloadVersionErr,
			wantErr:         reloadVersionErr,
			wantErrContains: "needs v0.15.0",
		},
		{
			name:           "reconnect observation failure",
			before:         []browser.SessionSummary{holderBefore},
			observationErr: observationErr,
			wantErr:        observationErr,
		},
		{
			name:            "no replacement holder before timeout",
			args:            []string{"--timeout=1ms"},
			before:          []browser.SessionSummary{holderBefore},
			after:           nil,
			wantErrContains: "no new session observed within 1ms; the reload may still complete",
		},
		{
			name:          "cancelled wait",
			before:        []browser.SessionSummary{holderBefore},
			cancelContext: true,
			wantErr:       context.Canceled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			sessionReads := 0
			root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
				switch method {
				case "browser.sessions":
					sessionReads++
					if sessionReads == 1 {
						if tc.initialErr != nil {
							return tc.initialErr
						}
						*result.(*browserSessionsResult) = browserSessionsResult{Sessions: tc.before}
						return nil
					}
					if tc.observationErr != nil {
						return tc.observationErr
					}
					*result.(*browserSessionsResult) = browserSessionsResult{Sessions: tc.after}
					return nil
				case "browser.dev_reload":
					if tc.reloadErr != nil {
						return tc.reloadErr
					}
					encoded, err := json.Marshal(map[string]string{
						"session_id": "holder-old",
						"reload_id":  "reload-123",
					})
					if err != nil {
						return err
					}
					return json.Unmarshal(encoded, result)
				default:
					t.Fatalf("unexpected method %q", method)
					return nil
				}
			})
			args := []string{"browser", "reload", "--timeout=1s"}
			if tc.args != nil {
				args = append([]string{"browser", "reload"}, tc.args...)
			}
			root.SetArgs(args)

			ctx := context.Background()
			if tc.cancelContext {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			}
			err := root.ExecuteContext(ctx)

			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErrContains != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrContains)) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErrContains)
			}
			if tc.wantErr == nil && tc.wantErrContains == "" && err != nil {
				t.Fatalf("browser reload: %v (stderr: %s)", err, stderr.String())
			}
			for _, substring := range tc.wantOutContains {
				if !strings.Contains(stdout.String(), substring) {
					t.Fatalf("stdout = %q, want substring %q", stdout.String(), substring)
				}
			}
		})
	}
}

func TestBrowserReloadTargetsPendingSessionByPrefix(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var target string
	reads := 0
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "browser.sessions":
			reads++
			sessions := []browser.SessionSummary{{ID: "chrome-old", Holder: true}, {ID: "firefox-old"}}
			if reads > 1 {
				sessions = []browser.SessionSummary{{ID: "firefox-new", Holder: true}, {ID: "chrome-old"}}
			}
			*result.(*browserSessionsResult) = browserSessionsResult{Sessions: sessions}
			return nil
		case "browser.dev_reload":
			target = params.(map[string]string)["session_id"]
			encoded, err := json.Marshal(map[string]string{"session_id": "firefox-old", "reload_id": "reload-123"})
			if err != nil {
				return err
			}
			return json.Unmarshal(encoded, result)
		default:
			t.Fatalf("unexpected method %q", method)
			return nil
		}
	})
	root.SetArgs([]string{"browser", "reload", "--session", "firefox", "--timeout=1s"})
	if err := root.Execute(); err != nil {
		t.Fatalf("targeted reload: %v (%s)", err, stderr.String())
	}
	if target != "firefox" || !strings.Contains(stdout.String(), "firefox-old reloaded; firefox-new") {
		t.Fatalf("reload target %q, output %q", target, stdout.String())
	}
}

// `browser reload --json` used to print the RPC result unchanged, whose
// session_id is the session the reload went to — the one that disconnects as
// it reloads — even after the command had watched the new session arrive. A
// script that took it as the live session aimed its next command at a session
// that no longer existed.
func TestBrowserReloadJSONNamesTheReconnectedHolder(t *testing.T) {
	for _, tc := range []struct {
		timeout    string
		wantHolder string
		verified   bool
	}{
		{timeout: "--timeout=1s", wantHolder: "holder-new", verified: true},
		{timeout: "--timeout=0"},
	} {
		var stdout, stderr bytes.Buffer
		reads := 0
		root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
			switch method {
			case "browser.sessions":
				reads++
				sessions := []browser.SessionSummary{{ID: "holder-old", Holder: true}}
				if reads > 1 {
					sessions = []browser.SessionSummary{{ID: "holder-new", Holder: true}}
				}
				*result.(*browserSessionsResult) = browserSessionsResult{Sessions: sessions}
				return nil
			case "browser.dev_reload":
				return json.Unmarshal([]byte(`{"session_id":"holder-old","reload_id":"reload-123"}`), result)
			default:
				t.Fatalf("unexpected method %q", method)
				return nil
			}
		})
		root.SetArgs([]string{"--json", "browser", "reload", tc.timeout})
		if err := root.Execute(); err != nil {
			t.Fatalf("%s: %v (%s)", tc.timeout, err, stderr.String())
		}
		var receipt struct {
			SessionID         string `json:"session_id"`
			ReloadID          string `json:"reload_id"`
			HolderSessionID   string `json:"holder_session_id"`
			ReconnectVerified bool   `json:"reconnect_verified"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
			t.Fatalf("%s: decode %q: %v", tc.timeout, stdout.String(), err)
		}
		if receipt.SessionID != "holder-old" || receipt.ReloadID != "reload-123" ||
			receipt.HolderSessionID != tc.wantHolder || receipt.ReconnectVerified != tc.verified {
			t.Fatalf("%s: receipt = %+v, want holder %q verified %t", tc.timeout, receipt, tc.wantHolder, tc.verified)
		}
	}
}

type browserReloadErrorWriter struct {
	err error
}

func (w browserReloadErrorWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestBrowserReloadPropagatesOutputFailure(t *testing.T) {
	outputErr := errors.New("reload output unavailable")
	for _, tc := range []struct {
		name  string
		args  []string
		after []browser.SessionSummary
	}{
		{
			name: "dispatch without waiting",
			args: []string{"browser", "reload", "--timeout=0"},
		},
		{
			name:  "attributed reconnect",
			args:  []string{"browser", "reload", "--timeout=1s"},
			after: []browser.SessionSummary{{ID: "holder-new", Holder: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionReads := 0
			var stderr bytes.Buffer
			root := NewInProcessRoot(browserReloadErrorWriter{err: outputErr}, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
				switch method {
				case "browser.sessions":
					sessionReads++
					sessions := []browser.SessionSummary{{ID: "holder-old", Holder: true}}
					if sessionReads > 1 {
						sessions = tc.after
					}
					*result.(*browserSessionsResult) = browserSessionsResult{Sessions: sessions}
					return nil
				case "browser.dev_reload":
					encoded, err := json.Marshal(map[string]string{
						"session_id": "holder-old",
						"reload_id":  "reload-123",
					})
					if err != nil {
						return err
					}
					return json.Unmarshal(encoded, result)
				default:
					t.Fatalf("unexpected method %q", method)
					return nil
				}
			})
			root.SetArgs(tc.args)
			if err := root.Execute(); !errors.Is(err, outputErr) {
				t.Fatalf("error = %v, want %v", err, outputErr)
			}
		})
	}
}

func TestBrowserSessionsEmptyPointsAtTheNativeHostLog(t *testing.T) {
	var stdout, stderr bytes.Buffer
	dataDir := t.TempDir()
	root := NewInProcessRoot(&stdout, &stderr, config.Config{DataDir: dataDir}, func(_ context.Context, _ string, _ any, result any) error {
		*result.(*browserSessionsResult) = browserSessionsResult{}
		return nil
	})
	root.SetArgs([]string{"browser", "sessions"})
	if err := root.Execute(); err != nil {
		t.Fatalf("sessions: %v", err)
	}
	for _, want := range []string{"no browser is connected now", filepath.Join(dataDir, "native-host.log"), "papio native-host status", "papio doctor"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	}
}

func TestBrowserReloadWithOnlyPendingSessionsSuggestsSession(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, _ string, _ any, result any) error {
		*result.(*browserSessionsResult) = browserSessionsResult{Sessions: []browser.SessionSummary{{ID: "bbbb2222bbbb2222"}}}
		return nil
	})
	root.SetArgs([]string{"browser", "reload"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "bbbb2222bbbb") || !strings.Contains(err.Error(), "--session") {
		t.Fatalf("err = %v, want the pending session and --session hint", err)
	}
}
