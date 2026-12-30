// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/browser"
)

// browserSessionsResult accepts all three versions of the session list.
type browserSessionsResult struct {
	Sessions     []browser.SessionSummary `json:"sessions"`
	DeniedHellos int                      `json:"denied_hellos"`
	Takeovers    int                      `json:"takeovers"`
}

// workerBuild shortens a worker's source revision for the text listing. JSON
// output carries the full stamp in features.
func workerBuild(features []string) string {
	revision, dirty := strings.CutSuffix(browser.WorkerRevision(features), "_dirty")
	if revision == "" {
		return "unknown"
	}
	if dirty {
		return revision[:12] + " (dirty)"
	}
	return revision[:12]
}

func newBrowserCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "browser", Short: "Inspect and switch connected browser sessions"}

	sessions := &cobra.Command{
		Use:         "sessions",
		Short:       "List currently connected browser sessions",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var result browserSessionsResult
			err := opt.call(cmd.Context(), "browser.sessions_v3", map[string]any{}, &result)
			if isUnknownMethod(err) {
				err = opt.call(cmd.Context(), "browser.sessions_v2", map[string]any{}, &result)
			}
			if err != nil {
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			if len(result.Sessions) == 0 {
				log := "<data_dir>/native-host.log"
				if cfg, err := opt.loadConfig(); err == nil && cfg.DataDir != "" {
					log = filepath.Join(cfg.DataDir, "native-host.log")
				}
				_, err := fmt.Fprintf(opt.out, "no browser is connected now; if one was, check %s, `papio native-host status` and `papio doctor`\n", log)
				return err
			}
			for _, session := range result.Sessions {
				role := "pending"
				if session.Holder {
					role = "holder"
				}
				browserName := session.Browser
				if browserName != "chrome" && browserName != "firefox" {
					browserName = "-"
				}
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\t%s\tv%s\tlast sync %s\tbuild %s\n",
					shortSessionID(session.ID), browserName, role, session.ExtensionVersion, sessionAge(session.LastSyncAt), workerBuild(session.Features)); err != nil {
					return err
				}
			}
			return nil
		},
	}

	var latest bool
	use := &cobra.Command{
		Use:   "use [session-id]",
		Short: "Give one browser session the papio offer/handoff flow",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (len(args) == 1) == latest {
				return usagef("pass exactly one of a session id or --latest")
			}
			target := ""
			if len(args) == 1 {
				target = args[0]
			} else {
				var result browserSessionsResult
				if err := opt.call(cmd.Context(), "browser.sessions", map[string]any{}, &result); err != nil {
					return err
				}
				for _, session := range result.Sessions {
					if !session.Holder {
						target = session.ID // sessions are ordered newest-sync first
						break
					}
				}
				if target == "" {
					return errors.New("no other browser session to switch to")
				}
			}
			var result struct {
				Claimed   bool   `json:"claimed"`
				SessionID string `json:"session_id"`
			}
			if err := opt.call(cmd.Context(), "browser.claim", map[string]string{"session_id": target}, &result); err != nil {
				return err
			}
			resolved := result.SessionID
			if resolved == "" {
				resolved = target
			}
			return opt.printResult(result, "browser session %s now holds the papio session", shortSessionID(resolved))
		},
	}
	use.Flags().BoolVar(&latest, "latest", false, "switch to the most recently active pending session")

	var resolveReason string
	resolvePermit := &cobra.Command{
		Use:   "resolve <permit-id>",
		Short: "Release one unknown-completion browser effect permit",
		Long:  "Release one exact unknown-completion effect permit after an operator has independently resolved whether its browser effect completed. This is break-glass recovery; it never releases a held permit.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			reason := strings.TrimSpace(resolveReason)
			if reason == "" {
				return usagef("--reason is required")
			}
			var result struct {
				Resolved bool   `json:"resolved"`
				PermitID string `json:"permit_id"`
			}
			if err := opt.call(cmd.Context(), "browser.effect_permit.resolve", map[string]string{
				"permit_id": args[0], "reason": reason,
			}, &result); err != nil {
				return err
			}
			return opt.printResult(result, "effect permit %s resolved", result.PermitID)
		},
	}
	resolvePermit.Flags().StringVar(&resolveReason, "reason", "", "operator reason recorded in the durable audit event")
	permit := &cobra.Command{
		Use:   "permit",
		Short: "Recover daemon-owned browser effect permits",
	}
	permit.AddCommand(resolvePermit)
	var reloadTimeout time.Duration
	var reloadSession string
	reload := &cobra.Command{
		Use:         "reload",
		Short:       "Reload the connected development-mode extension from disk",
		Long:        "Reload a development-mode extension from disk. --session selects a connected browser by unambiguous session-id prefix, promoting a pending session first. Without it, reload the current holder. The extension refuses reload unless chrome.management.getSelf() reports installType \"development\".",
		Annotations: map[string]string{"mcp:hidden": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			var before browserSessionsResult
			if err := opt.call(ctx, "browser.sessions", map[string]any{}, &before); err != nil {
				return err
			}
			var previous string
			known := map[string]bool{}
			for _, s := range before.Sessions {
				known[s.ID] = true
				if s.Holder {
					previous = s.ID
				}
			}
			if previous == "" && reloadSession == "" {
				if len(before.Sessions) == 0 {
					return errors.New("no browser extension is connected to the daemon")
				}
				ids := make([]string, 0, len(before.Sessions))
				for _, s := range before.Sessions {
					ids = append(ids, shortSessionID(s.ID))
				}
				return fmt.Errorf("no connected browser session is the current holder; pending sessions: %s; pick one with --session <id>", strings.Join(ids, ", "))
			}
			var result struct {
				SessionID string `json:"session_id"`
				ReloadID  string `json:"reload_id"`
			}
			params := map[string]string{}
			if reloadSession != "" {
				params["session_id"] = reloadSession
			}
			if err := opt.call(ctx, "browser.dev_reload", params, &result); err != nil {
				return err
			}
			previous = result.SessionID
			// The receipt is the CLI's own, not the RPC result: session_id is
			// the session the reload went to, which disconnects as it reloads,
			// so a script that took it for the live session aimed its next
			// command at a session that no longer exists. holder_session_id is
			// the reloaded extension's new session, and reconnect_verified
			// says whether the command saw it arrive.
			receipt := browserReloadReceipt{SessionID: result.SessionID, ReloadID: result.ReloadID}
			if reloadTimeout == 0 {
				return opt.printResult(receipt, "reload %s sent for browser session %s; not waiting for reconnect (--timeout=0)", result.ReloadID, shortSessionID(previous))
			}
			deadline := time.Now().Add(reloadTimeout)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("browser session %s: no new session observed within %s; the reload may still complete. Run `papio browser sessions` to check. A timeout does not establish the extension's installation mode", shortSessionID(previous), reloadTimeout)
				}
				var cur browserSessionsResult
				if err := opt.call(ctx, "browser.sessions", map[string]any{}, &cur); err != nil {
					return err
				}
				var current string
				live := map[string]bool{}
				for _, s := range cur.Sessions {
					live[s.ID] = true
					if s.Holder {
						current = s.ID
					}
				}
				if current != "" && current != previous {
					// A reload is only proven by the reloaded extension coming
					// back as a NEW session. A browser that was already
					// connected taking the vacant slot means the reload landed
					// somewhere the operator was not developing, so it must not
					// read as success.
					if known[current] {
						return fmt.Errorf("browser session %s reloaded but the already-connected browser %s captured the papio session; the reloaded extension is pending and its papio surfaces fail closed - run `papio browser sessions` then `papio browser use <id>` to hand the session back", shortSessionID(previous), shortSessionID(current))
					}
					// A sibling browser whose own worker restarted inside the
					// window also arrives as a new session id, so a new id is
					// not by itself proof. That sibling necessarily LOST its
					// old id, which is observable: if any session that was
					// connected before the reload has vanished, the new holder
					// cannot be attributed and must not read as success.
					for id := range known {
						if id != previous && !live[id] {
							return fmt.Errorf("browser session %s reloaded, but browser %s reconnected during the same window, so the new holder %s cannot be attributed to the reload; run `papio browser sessions` and `papio browser use <id>` to put the session on the browser you are developing in", shortSessionID(previous), shortSessionID(id), shortSessionID(current))
						}
					}
					receipt.HolderSessionID = current
					receipt.ReconnectVerified = true
					return opt.printResult(receipt, "browser session %s reloaded; %s now holds the papio session", shortSessionID(previous), shortSessionID(current))
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
				}
			}
		},
	}
	reload.Flags().DurationVar(&reloadTimeout, "timeout", 15*time.Second, "how long to wait for the reloaded extension to reconnect (0 waits not at all)")
	reload.Flags().StringVar(&reloadSession, "session", "", "reload this browser session (unambiguous id prefix); promote it if pending")

	command.AddCommand(sessions, use, permit, reload)
	return command
}

// browserReloadReceipt is `browser reload --json`. SessionID is the session
// the reload was sent to — the pre-reload extension, gone once it reloads —
// and HolderSessionID the new session that reconnected in its place, set only
// when ReconnectVerified (never with --timeout=0, which does not wait).
type browserReloadReceipt struct {
	SessionID         string `json:"session_id"`
	ReloadID          string `json:"reload_id"`
	HolderSessionID   string `json:"holder_session_id,omitempty"`
	ReconnectVerified bool   `json:"reconnect_verified"`
}

func shortSessionID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// sessionAge renders an RFC3339 timestamp as a coarse relative age.
func sessionAge(stamp string) string {
	parsed, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return stamp
	}
	age := time.Since(parsed)
	if age < 0 {
		age = 0
	}
	switch {
	case age < time.Minute:
		return fmt.Sprintf("%ds ago", int(age.Seconds()))
	case age < time.Hour:
		return fmt.Sprintf("%dm ago", int(age.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(age.Hours()))
	}
}
