// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/work"
)

func TestRedriveRequiresRevisionAndReportsNewAction(t *testing.T) {
	var out, errOut bytes.Buffer
	calls := 0
	actionID := int64(42)
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
		calls++
		if method != "jobs.redrive" {
			t.Fatalf("method=%s", method)
		}
		got := params.(map[string]any)
		if got["job_id"] != "job_01" || got["expected_revision"] != int64(1) {
			t.Fatalf("redrive params=%+v", got)
		}
		*result.(*api.RedriveResult) = api.RedriveResult{JobID: "job_01", ActionID: actionID}
		return nil
	})
	root.SetArgs([]string{"jobs", "redrive", "job_01"})
	if err := root.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "--revision is required") || calls != 0 {
		t.Fatalf("unguarded redrive err=%v calls=%d", err, calls)
	}
	out.Reset()
	root.SetArgs([]string{"jobs", "redrive", "job_01", "--revision", "1"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "job_01\topenurl_handoff\t42\n" || calls != 1 {
		t.Fatalf("redrive output=%q calls=%d", got, calls)
	}
	// A redrive that returned the job to resolving opened no action; action
	// 0 must not read as a handoff to open.
	out.Reset()
	actionID = 0
	root.SetArgs([]string{"jobs", "redrive", "job_01", "--revision", "1"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "job_01\tresolving\n" {
		t.Fatalf("rediscovery redrive output=%q", got)
	}
}

func TestAccessHintClassifiesOpenAndInstitutionalAccess(t *testing.T) {
	tests := []struct {
		name   string
		action job.HumanAction
		want   string
	}{
		{
			name:   "open access",
			action: job.HumanAction{RequiresAuth: false, BlockedBy: "anti_bot"},
			want:   "\topen access — no login needed",
		},
		{
			name:   "unknown LibKey session",
			action: job.HumanAction{Kind: "openurl_handoff", Detail: job.LibKeyLandingDetail},
			want:   "\trun 'papio actions open'; sign in if the library asks",
		},
		{
			name:   "institutional handoff",
			action: job.HumanAction{Kind: "openurl_handoff", RequiresAuth: true, BlockedBy: "paywall"},
			want:   "\tsign in to your institution first, then 'papio actions open'",
		},
		{
			// An earlier round named the command here while actionURL still
			// rejected the kind, so the command silently did nothing for eight
			// rows on one machine and the mention was removed. actionURL now
			// resolves a manual download's institutional route, so naming it is
			// true again — and it is the only way to reach the page the
			// instruction talks about.
			name:   "manual download behind a paywall",
			action: job.HumanAction{Kind: "manual_download", RequiresAuth: true, BlockedBy: "paywall"},
			want:   "\t'papio actions open', sign in to your institution, then download the PDF yourself — papio will adopt it",
		},
		{
			name:   "manual download, open access",
			action: job.HumanAction{Kind: "manual_download", RequiresAuth: false, BlockedBy: "landing_page"},
			want:   "\t'papio actions open', then download the PDF yourself — papio will adopt it; no login needed",
		},
		{
			name:   "manual download without blocker",
			action: job.HumanAction{Kind: "manual_download", RequiresAuth: false},
			want:   "\t'papio actions open', then download the PDF yourself — papio will adopt it; no login needed",
		},
		{
			name: "unclassified",
			want: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := accessHint(test.action); got != test.want {
				t.Fatalf("access hint = %q, want %q", got, test.want)
			}
		})
	}
}

func localActionRoute(instFor func(string) (config.Institution, bool)) resolveActionRoute {
	return func(action job.HumanAction, row job.Row) (api.ActionRouteResult, error) {
		target, _ := actionURL(action, row, instFor)
		return api.ActionRouteResult{URL: target}, nil
	}
}

func TestActionURLsSelectAwaitingActionsMostRecentAndDryRun(t *testing.T) {
	base := "https://openurl.example.test/resolve"
	instituteBase := "https://institute.example.test/resolve"
	instFor := func(name string) (config.Institution, bool) {
		switch name {
		case "", "default":
			return config.Institution{OpenURLBase: base}, true
		case "institute":
			return config.Institution{OpenURLBase: instituteBase}, true
		case "libkeyed":
			return config.Institution{OpenURLBase: instituteBase, LibKeyMode: "link", LibKeyLibraryID: 1234}, true
		}
		return config.Institution{}, false
	}
	oaURL := "https://oa.example.test/paper.pdf"
	rows := []job.Row{
		{ID: "oa", State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1000/oa"}},
		{ID: "institutional", State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1000/institutional", Title: "Institutional"}},
		{ID: "review", State: job.StateNeedsReview, Work: work.Work{DOI: "10.1000/review"}},
		{ID: "manual", State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1000/manual"}},
		{ID: "profiled", State: job.StateAwaitingHuman, Policy: job.Policy{Resolver: "institute"}, Work: work.Work{DOI: "10.1000/profiled"}},
		{ID: "unknownprofile", State: job.StateAwaitingHuman, Policy: job.Policy{Resolver: "gone"}, Work: work.Work{DOI: "10.1000/unknown"}},
		{ID: "libkeyrouted", State: job.StateAwaitingHuman, Policy: job.Policy{Resolver: "libkeyed"}, Work: work.Work{DOI: "10.1000/libkey"}},
	}
	actions := []job.HumanAction{
		{ID: 7, JobID: "libkeyrouted", Kind: "openurl_handoff", Status: "open"},
		{ID: 6, JobID: "profiled", Kind: "openurl_handoff", Status: "open"},
		{ID: 5, JobID: "unknownprofile", Kind: "openurl_handoff", Status: "open"},
		{ID: 4, JobID: "oa", Kind: "openurl_handoff", Status: "open", Detail: app.OABrowserHandoffActionDetail(oaURL)},
		{ID: 3, JobID: "institutional", Kind: "openurl_handoff", Status: "open"},
		{ID: 2, JobID: "review", Kind: "openurl_handoff", Status: "open", Detail: app.OABrowserHandoffActionDetail("https://oa.example.test/review.pdf")},
		{ID: 1, JobID: "manual", Kind: "manual_download", Status: "open", Detail: "choose a file"},
	}

	// The manual download resolves its institution's route too: papio asked the
	// human for the file, so it must hand over the page the file is on.
	want := []string{
		"https://libkey.io/libraries/1234/10.1000/libkey",
		app.OpenURL(instituteBase, rows[4].Work), oaURL, app.OpenURL(base, rows[1].Work),
		app.OpenURL(base, rows[3].Work),
	}
	targets, dropped, droppedNoURL, err := actionHandoffTargets(actions, rows, localActionRoute(instFor), 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(targets))
	for _, target := range targets {
		got = append(got, target.URL)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("URLs = %#v, want %#v", got, want)
	}
	if dropped != 0 || droppedNoURL != 0 {
		t.Fatalf("dropped = %d, noURL = %d, want 0, 0 — every action's job id is present in rows with a buildable URL", dropped, droppedNoURL)
	}
	limitedTargets, limitedDropped, limitedNoURL, err := actionHandoffTargets(actions, rows, localActionRoute(instFor), 1)
	if err != nil {
		t.Fatal(err)
	}
	limited := make([]string, 0, len(limitedTargets))
	for _, target := range limitedTargets {
		limited = append(limited, target.URL)
	}
	if !reflect.DeepEqual(limited, want[:1]) || limitedDropped != 0 || limitedNoURL != 0 {
		t.Fatalf("limited URLs = %#v, dropped = %d, noURL = %d, want %#v, 0, 0", limited, limitedDropped, limitedNoURL, want[:1])
	}

	var out bytes.Buffer
	if err := openActionURLs(context.Background(), want, true, &out, nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != strings.Join(want, "\n")+"\n" {
		t.Fatalf("dry-run output = %q", got)
	}
}

func TestBrowserOpenCommandCarriesTargetOnEveryPlatform(t *testing.T) {
	const target = "https://resolver.example.test/open"
	name, args := browserOpenCommand(target)
	if name == "" {
		t.Fatal("browserOpenCommand returned empty launcher")
	}
	if len(args) == 0 || args[len(args)-1] != target {
		t.Fatalf("browserOpenCommand args = %v, want target last", args)
	}
	if runtime.GOOS == "darwin" && (name != "open" || args[0] != "-b" || args[1] != chromeBundleID) {
		t.Fatalf("darwin launcher = %s %v, want Chrome-pinned open", name, args)
	}
}

func TestOpenActionURLsReportsActionableBrowserFailure(t *testing.T) {
	runErr := errors.New("open: exit status 1")
	err := openActionURLs(context.Background(), []string{"https://resolver.example.test/open"}, false, &bytes.Buffer{}, func(context.Context, string, ...string) error {
		return runErr
	})
	if !errors.Is(err, runErr) {
		t.Fatalf("open error = %v, want wrapped runner error", err)
	}
	for _, fragment := range []string{"browser handoff could not open", "papio extension enabled", "papio doctor"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("open error = %q, missing %q", err, fragment)
		}
	}
}

func TestFocusOrOpenActionURLsPrefersLiveCompatibleHolder(t *testing.T) {
	const target = "https://resolver.example.test/open"
	var out bytes.Buffer
	focusCalls := 0
	openCalls := 0
	err := focusOrOpenActionURLs(context.Background(), []string{target}, []string{}, []string{"job_focus_001"}, false, &out,
		func(_ context.Context, ids []string) (api.ActionsOpenResult, error) {
			focusCalls++
			if !reflect.DeepEqual(ids, []string{"job_focus_001"}) {
				t.Fatalf("focus job IDs = %v", ids)
			}
			return api.ActionsOpenResult{Queued: 1, SessionLive: true}, nil
		},
		func(context.Context, string, ...string) error {
			openCalls++
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if focusCalls != 1 || openCalls != 0 {
		t.Fatalf("focus/open calls = %d/%d, want 1/0", focusCalls, openCalls)
	}

	const manual = "https://manual.example.test/open"
	focusCalls, openCalls = 0, 0
	err = focusOrOpenActionURLs(context.Background(), []string{target, manual}, []string{manual}, []string{"job_focus_001"}, false, &out,
		func(context.Context, []string) (api.ActionsOpenResult, error) {
			focusCalls++
			return api.ActionsOpenResult{Queued: 1, SessionLive: true}, nil
		},
		func(_ context.Context, _ string, args ...string) error {
			openCalls++
			if args[len(args)-1] != manual {
				t.Fatalf("untracked fallback args = %v, want %q last", args, manual)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if focusCalls != 1 || openCalls != 1 {
		t.Fatalf("mixed focus/open calls = %d/%d, want 1/1", focusCalls, openCalls)
	}

	focusCalls, openCalls = 0, 0
	err = focusOrOpenActionURLs(context.Background(), []string{target}, []string{}, []string{"job_focus_001"}, false, &out,
		func(context.Context, []string) (api.ActionsOpenResult, error) {
			focusCalls++
			return api.ActionsOpenResult{}, nil
		},
		func(context.Context, string, ...string) error {
			openCalls++
			return nil
		},
	)
	if !errors.Is(err, errNoConnectedBrowserSession) {
		t.Fatalf("no-session error = %v, want %q", err, errNoConnectedBrowserSession)
	}
	if got, want := err.Error(), "no connected browser extension session - open Chrome with the papio extension enabled; check papio doctor"; got != want {
		t.Fatalf("no-session error = %q, want %q", got, want)
	}
	if focusCalls != 1 || openCalls != 0 {
		t.Fatalf("no-session focus/open calls = %d/%d, want 1/0", focusCalls, openCalls)
	}

	out.Reset()
	err = focusOrOpenActionURLs(context.Background(), []string{target}, []string{}, []string{"job_focus_001"}, true, &out,
		func(context.Context, []string) (api.ActionsOpenResult, error) {
			t.Fatal("dry-run must not request a browser focus")
			return api.ActionsOpenResult{}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != target+"\n" {
		t.Fatalf("dry-run output = %q, want URL list unchanged", got)
	}
}

func TestActionsOpenFocusesTrackedHandoffWithoutChangingJSONURLs(t *testing.T) {
	const target = "https://oa.example.test/focus.pdf"
	action := job.HumanAction{
		ID: 1, JobID: "job_focus_001", Kind: "openurl_handoff", Status: "open",
		Detail: app.OABrowserHandoffActionDetail(target),
	}
	row := job.Row{ID: action.JobID, State: job.StateAwaitingHuman}
	var out, errOut bytes.Buffer
	var focusParams map[string]any
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "actions.list":
			*result.(*[]job.HumanAction) = []job.HumanAction{action}
		case "jobs.list_v2":
			*result.(*api.JobsPage) = api.JobsPage{Jobs: []job.Row{row}}
		case "actions.open":
			focusParams = params.(map[string]any)
			*result.(*api.ActionsOpenResult) = api.ActionsOpenResult{Queued: 1, SessionLive: true}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	})
	root.SetArgs([]string{"--json", "actions", "open"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("actions open: %v (%s)", err, errOut.String())
	}
	if !reflect.DeepEqual(focusParams, map[string]any{"job_ids": []string{action.JobID}}) {
		t.Fatalf("actions.open params = %#v", focusParams)
	}
	var page struct {
		URLs      []string `json:"urls"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(page.URLs, []string{target}) || page.Truncated {
		t.Fatalf("JSON URLs = %+v, want [%q] without truncation", page, target)
	}
}

// TestActionsOpenFocusesAManualDownloadThroughTheBrowser pins the CLI half of
// the widening internal/browser's FocusHandoffs already made. The bridge
// accepts manual_download; this predicate named only openurl_handoff, so the
// job id never reached actions.open — the URL went to the OS launcher, no
// frame was queued, no event was recorded, and papio reported a handoff it had
// not made. Reproduced live at f20db3a on a parked delegated manual download
// with a live holder: zero events.
//
// The assertion is the job id reaching actions.open, not the printed URL. A
// test checking only the URL passes under the defect, because the launcher path
// prints the same string.
func TestActionsOpenFocusesAManualDownloadThroughTheBrowser(t *testing.T) {
	action := job.HumanAction{
		ID: 1, JobID: "job_manual_001", Kind: "manual_download", Status: "open",
		Detail: "download the PDF yourself",
	}
	row := job.Row{
		ID:    action.JobID,
		State: job.StateAwaitingHuman,
		Work:  work.Work{DOI: "10.1097/nne.0000000000001879"},
	}
	cfg := config.Config{Browser: config.Browser{OpenURLBase: "https://resolver.example.test/openurl"}}
	var out, errOut bytes.Buffer
	var focusParams map[string]any
	root := NewInProcessRoot(&out, &errOut, cfg, func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "actions.list":
			*result.(*[]job.HumanAction) = []job.HumanAction{action}
		case "jobs.list_v2":
			*result.(*api.JobsPage) = api.JobsPage{Jobs: []job.Row{row}}
		case "actions.route_v1":
			return &ipc.RemoteError{Code: "unknown_method"}
		case "actions.open_plan":
			// A manual download with no open-access route behind it keeps
			// its library route.
			*result.(*api.ActionsOpenPlanResult) = api.ActionsOpenPlanResult{Rediscover: []string{}}
		case "actions.open":
			focusParams = params.(map[string]any)
			*result.(*api.ActionsOpenResult) = api.ActionsOpenResult{Queued: 1, SessionLive: true}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	})
	root.SetArgs([]string{"--json", "actions", "open"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("actions open: %v (%s)", err, errOut.String())
	}
	if !reflect.DeepEqual(focusParams, map[string]any{"job_ids": []string{action.JobID}}) {
		t.Fatalf("actions.open params = %#v, want the manual download focused through the browser", focusParams)
	}
	var page struct {
		URLs      []string `json:"urls"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.URLs) != 1 || !strings.HasPrefix(page.URLs[0], "https://resolver.example.test/openurl") {
		t.Fatalf("JSON URLs = %+v, want the institution's route", page)
	}
}

// Live 2026-09-24 (job_49a7…): the manual download the PMC open-access page
// left behind resolved, like every manual download, to the library's OpenURL
// route, and that library had already reported no entitlement. `papio actions
// open` must not open it there. The daemon says which jobs it sends back to
// resolving instead (actions.open_plan); --dry-run prints that, and a real
// open asks actions.open for those jobs without any library link.
func TestActionsOpenRediscoversAnOpenAccessManualDownloadInsteadOfTheLibrary(t *testing.T) {
	action := job.HumanAction{
		ID: 1490, JobID: "job_oa_manual", Kind: "manual_download", Status: "open", Revision: 1,
		Detail: "papio has no adapter for this provider yet; download the PDF yourself for now",
	}
	row := job.Row{ID: action.JobID, State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1001/jamaophthalmol.2025.2413"}}
	cfg := config.Config{Browser: config.Browser{OpenURLBase: "https://resolver.example.test/openurl"}}
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry_run=%t", dryRun), func(t *testing.T) {
			var out, errOut bytes.Buffer
			var opened [][]string
			planned := false
			root := NewInProcessRoot(&out, &errOut, cfg, func(_ context.Context, method string, params any, result any) error {
				switch method {
				case "actions.list":
					*result.(*[]job.HumanAction) = []job.HumanAction{action}
				case "jobs.list_v2":
					*result.(*api.JobsPage) = api.JobsPage{Jobs: []job.Row{row}}
				case "actions.route_v1":
					return &ipc.RemoteError{Code: "unknown_method"}
				case "actions.open_plan":
					planned = true
					if got := params.(map[string]any)["job_ids"]; !reflect.DeepEqual(got, []string{action.JobID}) {
						t.Fatalf("plan asked for %v", got)
					}
					*result.(*api.ActionsOpenPlanResult) = api.ActionsOpenPlanResult{Rediscover: []string{action.JobID}}
				case "actions.open":
					opened = append(opened, params.(map[string]any)["job_ids"].([]string))
					*result.(*api.ActionsOpenResult) = api.ActionsOpenResult{SessionLive: true}
				default:
					t.Fatalf("unexpected method %q", method)
				}
				return nil
			})
			args := []string{"actions", "open"}
			if dryRun {
				args = append(args, "--dry-run")
			}
			root.SetArgs(args)
			if err := root.ExecuteContext(context.Background()); err != nil {
				t.Fatalf("actions open: %v (%s)", err, errOut.String())
			}
			if !planned || strings.Contains(out.String(), "resolver.example.test") {
				t.Fatalf("output %q (planned=%t); want no library link", out.String(), planned)
			}
			want := action.JobID + "\treturned to resolving: papio looks up its open-access route again; no library link opens\n"
			wantOpened := [][]string{{action.JobID}}
			if dryRun {
				want = action.JobID + "\twould return to resolving: papio looks up its open-access route again; no library link opens\n"
				wantOpened = nil
			}
			if out.String() != want || !reflect.DeepEqual(opened, wantOpened) {
				t.Fatalf("output %q, actions.open %v; want %q and %v", out.String(), opened, want, wantOpened)
			}
		})
	}
}

func TestCommandGroupsRejectUnknownVerbs(t *testing.T) {
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(context.Context, string, any, any) error {
		t.Fatal("unknown command must not call the daemon")
		return nil
	})
	root.SetArgs([]string{"--json", "jobs", "frobnicate", "job_01"})

	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("unknown jobs verb succeeded, want an unknown-verb error")
	}
	for _, fragment := range []string{`unknown jobs command "frobnicate"`, "valid verbs:", "get", "show"} {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("unknown jobs verb error = %q, missing %q", err, fragment)
		}
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("unknown verb wrote output: stdout=%q stderr=%q", out.String(), errOut.String())
	}
}

func TestBareCommandGroupPrintsHelpNotSilence(t *testing.T) {
	// Regression: the unknown-verb validator installs a RunE on non-runnable
	// groups; a no-op there made bare `papio jobs` exit 0 with no output —
	// the same silent class the validator exists to kill.
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(context.Context, string, any, any) error {
		t.Fatal("bare group must not call the daemon")
		return nil
	})
	root.SetArgs([]string{"jobs"})

	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("bare jobs = %v, want help output with nil error", err)
	}
	if !strings.Contains(out.String()+errOut.String(), "Usage:") {
		t.Fatalf("bare jobs printed no help: stdout=%q stderr=%q", out.String(), errOut.String())
	}
}

func TestRunnableParentKeepsPositionalArgs(t *testing.T) {
	// Regression: the unknown-verb validator must not touch runnable parents.
	// `watch digest <id>` owns the `clear` subcommand AND takes a positional
	// id; rejecting its argument as an unknown verb broke the documented read.
	probe := errors.New("digest rpc reached")
	var method string
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, m string, _, _ any) error {
		method = m
		return probe
	})
	root.SetArgs([]string{"watch", "digest", "7"})

	err := root.ExecuteContext(context.Background())
	if !errors.Is(err, probe) {
		t.Fatalf("watch digest 7 = %v, want the probe RPC error (dispatch to RunE)", err)
	}
	if method != "watch.digest" {
		t.Fatalf("RPC method = %q, want watch.digest", method)
	}
}

func TestJobsFailuresCommandOutputsGroups(t *testing.T) {
	want := jobsFailuresResult{
		Failures: []job.FailureGroup{{Count: 2, State: job.StateFailed, Provider: "api.example.test", Reason: "timeout", Sample: "job_01"}},
	}
	tests := []struct {
		name string
		json bool
	}{
		{name: "aligned rows"},
		{name: "json", json: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			var gotParams map[string]any
			root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
				if method == "jobs.incidents" {
					return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
				}
				if method != "jobs.failures" {
					t.Fatalf("method = %q, want jobs.failures", method)
				}
				gotParams = params.(map[string]any)
				*result.(*jobsFailuresResult) = want
				return nil
			})
			args := []string{"jobs", "failures", "--since", "30d", "--limit", "2"}
			if tc.json {
				args = append([]string{"--json"}, args...)
			}
			root.SetArgs(args)
			if err := root.ExecuteContext(context.Background()); err != nil {
				t.Fatalf("jobs failures: %v", err)
			}
			if !reflect.DeepEqual(gotParams, map[string]any{"since": "30d", "limit": 2}) {
				t.Fatalf("params = %#v", gotParams)
			}
			if tc.json {
				// Compare the exact document. Decoding back into the result
				// struct is what let a stray `since,omitempty` key ride along
				// unnoticed: a struct decode ignores keys it has no field for,
				// so it cannot see the page shape a consumer actually receives.
				const wantJSON = `{"failures":[{"state":"failed","provider":"api.example.test","reason":"timeout","count":2,"sample":"job_01"}],"incidents":[],"truncated":false}` + "\n"
				if got := out.String(); got != wantJSON {
					t.Fatalf("JSON = %s, want %s", got, wantJSON)
				}
				return
			}
			if got := out.String(); got != "2 | failed | api.example.test | timeout (sample: job_01)\n" {
				t.Fatalf("output = %q", got)
			}
		})
	}

	command := newJobsCommand(&options{})
	failures, _, err := command.Find([]string{"failures"})
	if err != nil {
		t.Fatalf("find failures command: %v", err)
	}
	if failures.Annotations["mcp:read-only"] != "true" {
		t.Fatalf("failures annotations = %#v", failures.Annotations)
	}
}

func TestJobsFailureHelpDescribesIncidentPrivacyContract(t *testing.T) {
	command := newJobsCommand(&options{})
	for _, name := range []string{"failures", "incidents"} {
		subcommand, _, err := command.Find([]string{name})
		if err != nil {
			t.Fatalf("find %s command: %v", name, err)
		}
		for _, phrase := range []string{
			"fingerprint",
			"raw hosts and identifiers",
			"keyed per installation",
			"safety_domain",
			"host_family",
			"local output intentionally includes",
		} {
			if !strings.Contains(subcommand.Long, phrase) {
				t.Fatalf("%s help = %q, missing %q", name, subcommand.Long, phrase)
			}
		}
	}
}

func TestJobsFailuresKeepsMixedLegacyRowsAndNeverSubstitutesIncidents(t *testing.T) {
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method == "jobs.incidents" {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		}
		if method != "jobs.failures" {
			t.Fatalf("method = %q, want jobs.failures", method)
		}
		*result.(*jobsFailuresResult) = jobsFailuresResult{Failures: []job.FailureGroup{
			{Count: 2, State: job.StateFailed, Provider: "api.example.test", Reason: "timeout", Sample: "job_01"},
			{Count: 1, State: job.StateUnavailable, Provider: "example.edu", Reason: "login_required", Sample: "job_02"},
		}}
		return nil
	})
	root.SetArgs([]string{"--json", "jobs", "failures"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	const want = `{"failures":[{"state":"failed","provider":"api.example.test","reason":"timeout","count":2,"sample":"job_01"},{"state":"unavailable","provider":"example.edu","reason":"login_required","count":1,"sample":"job_02"}],"incidents":[],"truncated":false}
`
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

// TestJobsFailuresDecodesTheDaemonsSinceField drives the real JSON decode
// path — ipc.DecodeResult, which DisallowUnknownFields (internal/ipc/
// protocol.go) — with the exact payload internal/api/failures.go emits when
// --since resolves to a window. Every other stub in this file assigns
// *result.(*jobsFailuresResult) = want directly and so structurally cannot
// see a decode-time "unknown field" error; this one can, and does fail
// before jobsFailuresResult regained its Since field (confirmed locally by
// deleting the field and re-running: the command errors with
// `decode ipc result: json: unknown field "since"`).
func TestJobsFailuresDecodesTheDaemonsSinceField(t *testing.T) {
	const daemonJSON = `{"failures":[{"state":"failed","provider":"api.example.test","reason":"timeout","count":1,"sample":"job_01"}],"since":"2026-06-25T00:00:00Z"}`
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method == "jobs.incidents" {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		}
		if method != "jobs.failures" {
			t.Fatalf("method = %q, want jobs.failures", method)
		}
		return ipc.DecodeResult(json.RawMessage(daemonJSON), result)
	})
	root.SetArgs([]string{"--json", "jobs", "failures", "--since", "30d"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("jobs failures with a since-bearing daemon payload: %v (stderr: %s)", err, errOut.String())
	}
	var page map[string]any
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatalf("decode JSON: %v (%q)", err, out.String())
	}
	if len(page) != 3 {
		t.Fatalf("page = %v, want exactly the 3 stable output keys — since must be decoded but never re-emitted on the output side", page)
	}
	if _, ok := page["since"]; ok {
		t.Fatalf("page = %v, since leaked into the output envelope", page)
	}
	if _, ok := page["failures"]; !ok {
		t.Fatalf("page = %v, failures collection missing", page)
	}
	if _, ok := page["incidents"]; !ok {
		t.Fatalf("page = %v, incidents collection missing", page)
	}
}

// TestJobsListReportsProvenTruncation pins the ADR-0007 contract: `truncated`
// comes from the daemon, which reached one row past the limit to answer it, so a
// full page is no longer assumed to be truncated. agentjson.Capped could not
// express the second case — it infers truncation from a full page and so lies
// about an exactly-full final page.
func TestJobsListReportsProvenTruncation(t *testing.T) {
	rows := make([]job.Row, job.ListLimitDefault)
	for i := range rows {
		rows[i] = job.Row{ID: fmt.Sprintf("job_%03d", i), State: job.StateQueued}
	}
	for _, daemonSaysTruncated := range []bool{true, false} {
		t.Run(fmt.Sprintf("truncated_%t", daemonSaysTruncated), func(t *testing.T) {
			var out, errOut bytes.Buffer
			var gotLimit int
			root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params any, result any) error {
				if method != "jobs.list_v3" {
					t.Fatalf("method = %q, want jobs.list_v3", method)
				}
				gotLimit = params.(map[string]any)["limit"].(int)
				page := api.JobsPageV3{Jobs: make([]api.JobRow, 0, len(rows)), Truncated: daemonSaysTruncated}
				for _, row := range rows {
					page.Jobs = append(page.Jobs, api.JobRow{Row: row})
				}
				*result.(*api.JobsPageV3) = page
				return nil
			})
			root.SetArgs([]string{"--json", "jobs", "list", "--limit", "5000"})
			if err := root.ExecuteContext(context.Background()); err != nil {
				t.Fatalf("jobs list --limit 5000: %v (%s)", err, errOut.String())
			}
			if gotLimit != job.ListLimitMax {
				t.Fatalf("limit param = %d, want the daemon-effective %d: an over-large limit clamps DOWN to the maximum, it does not reset to the default", gotLimit, job.ListLimitMax)
			}
			var page struct {
				Jobs      []job.Row `json:"jobs"`
				Truncated bool      `json:"truncated"`
			}
			if err := json.Unmarshal(out.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if page.Truncated != daemonSaysTruncated {
				t.Fatalf("truncated = %t with a full page of %d rows, want the daemon's proof %t",
					page.Truncated, len(page.Jobs), daemonSaysTruncated)
			}
		})
	}
}

// An older daemon predates jobs.list_v3 and jobs.list_v2. The CLI must walk the
// chain down rather than fail, degrading to Capped's "there may be more" — the
// remedy is the same. Attribution is simply absent on the older rows, which is
// the truth: a daemon without the column recorded none.
func TestJobsListFallsBackToOlderDaemonMethods(t *testing.T) {
	rows := make([]job.Row, job.ListLimitDefault)
	for i := range rows {
		rows[i] = job.Row{ID: fmt.Sprintf("job_%03d", i), State: job.StateQueued}
	}
	var out, errOut bytes.Buffer
	var sawV3, sawV2, sawV1 bool
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		switch method {
		case "jobs.list_v3":
			sawV3 = true
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		case "jobs.list_v2":
			sawV2 = true
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		case "jobs.list":
			sawV1 = true
			*result.(*[]job.Row) = rows
			return nil
		}
		t.Fatalf("unexpected method %q", method)
		return nil
	})
	root.SetArgs([]string{"--json", "jobs", "list"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("jobs list: %v (%s)", err, errOut.String())
	}
	if !sawV3 || !sawV2 || !sawV1 {
		t.Fatalf("v3 attempted = %t, v2 attempted = %t, v1 fallback used = %t; want all three", sawV3, sawV2, sawV1)
	}
	var page struct {
		Jobs      []job.Row `json:"jobs"`
		Truncated bool      `json:"truncated"`
	}
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Jobs) != len(rows) || !page.Truncated {
		t.Fatalf("fallback page = %d rows truncated %t, want %d and the conservative true", len(page.Jobs), page.Truncated, len(rows))
	}
}

func TestJobsGetModelDecisionAndLaterRefusal(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		var out, errOut bytes.Buffer
		root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, _ string, _ any, result any) error {
			d := jobDetailV3Fixture("job_model", job.StateAwaitingHuman)
			d.Events = []map[string]any{
				{"kind": "browser.agent_admission", "detail": map[string]any{"reason": "generic_selected"}},
				{"kind": "browser.agent_decision_completed", "detail": map[string]any{"outcome": "decision"}},
				{"kind": "browser.agent_gate_refused", "detail": map[string]any{"gate": "permission_missing"}},
			}
			*result.(*api.JobDetailV3) = d
			return nil
		})
		root.SetArgs([]string{"jobs", "get", "job_model", fmt.Sprintf("--json=%t", jsonOutput)})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("jobs get: %v (%s)", err, errOut.String())
		}
		if jsonOutput {
			var got struct {
				Admission string `json:"model_admission"`
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Admission != "decision" {
				t.Fatalf("model admission: %s, %v", out.String(), err)
			}
		} else if text := out.String(); !strings.Contains(text, "model admission: decision") ||
			!strings.Contains(text, "worker:generic_selected") || !strings.Contains(text, "gate:permission_missing") {
			t.Fatalf("lost decision or downstream refusal: %s", text)
		}
	}
}

// jobs.get_v3 is `jobs get`'s ADR-0017 Decision 5 addition: a delivery
// section on top of jobs.get_v2's attribution. An older daemon that predates
// it answers unknown_method, and the CLI must fall back to jobs.get_v2 rather
// than fail — the fallback simply renders no delivery section, which is the
// truth: a daemon without the table recorded nothing.
func TestJobsGetFallsBackToOlderDaemonMethodWhenV3Unknown(t *testing.T) {
	detail := api.JobDetailV2{
		Job: &api.JobRow{Row: job.Row{ID: "job_fallback", State: job.StateReady, Work: work.Work{Title: "Fallback title"}}},
	}
	var out, errOut bytes.Buffer
	var sawV3, sawV2 bool
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		switch method {
		case "jobs.get_v3":
			sawV3 = true
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		case "jobs.get_v2":
			sawV2 = true
			*result.(*api.JobDetailV2) = detail
			return nil
		}
		t.Fatalf("unexpected method %q", method)
		return nil
	})
	root.SetArgs([]string{"jobs", "get", "job_fallback"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("jobs get: %v (%s)", err, errOut.String())
	}
	if !sawV3 || !sawV2 {
		t.Fatalf("v3 attempted = %t, v2 fallback used = %t; want both", sawV3, sawV2)
	}
	want := "job_fallback\tready\ttitle:Fallback title\n"
	if out.String() != want {
		t.Fatalf("stdout = %q, want %q — the v2 fallback must render with no delivery section", out.String(), want)
	}
}

// jobs.get_v3's delivery section renders as labeled human-output lines when
// present (ADR-0017 Decision 5), and is entirely absent from the fallback
// case above.
func TestJobsGetRendersDeliverySection(t *testing.T) {
	detail := api.JobDetailV3{
		Job: &api.JobRow{Row: job.Row{ID: "job_delivery", State: job.StateRetryWait, Work: work.Work{Title: "Delivery title"}}},
		Delivery: &api.DeliverySummary{
			Provider: "illiad", Reference: "REF-9", State: "submitted",
			NextCheckAt: "2026-08-08T00:00:00Z", GateClass: "prefill_only",
			GateBlockers: []string{"api_credential_missing"},
		},
	}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method != "jobs.get_v3" {
			t.Fatalf("method = %q, want jobs.get_v3", method)
		}
		*result.(*api.JobDetailV3) = detail
		return nil
	})
	root.SetArgs([]string{"jobs", "get", "job_delivery"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("jobs get: %v (%s)", err, errOut.String())
	}
	want := "job_delivery\tretry_wait\ttitle:Delivery title\n" +
		"  delivery provider: illiad\n" +
		"  delivery reference: REF-9\n" +
		"  delivery state: submitted\n" +
		"  delivery next check: 2026-08-08T00:00:00Z\n" +
		"  delivery gate: prefill_only (blocked by: api_credential_missing)\n"
	if out.String() != want {
		t.Fatalf("stdout = %q, want %q", out.String(), want)
	}
}

// row.Work.Describe() falls back to a raw Title when no strong identifier
// narrows it further, and that Title is third-party bibliographic metadata
// normalized with only strings.TrimSpace by internal/discovery (see the
// search-row comment in search.go). Before this fix, the text-mode `jobs
// list` row printed it straight to the terminal.
func TestJobsListStripsTerminalControlBytes(t *testing.T) {
	rows := []api.JobRow{
		{Row: job.Row{ID: "job-1", State: job.StateQueued, Work: work.Work{Title: "Evil\x1b]0;pwned\x07 Title\u009b31m"}}},
	}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		// jobs.list_v3 is tried first; the jobs.list_v2 fallback is reserved
		// for a daemon that predates attribution.
		if method != "jobs.list_v3" {
			t.Fatalf("method = %q, want jobs.list_v3", method)
		}
		*result.(*api.JobsPageV3) = api.JobsPageV3{Jobs: rows}
		return nil
	})
	root.SetArgs([]string{"jobs", "list"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("jobs list: %v (%s)", err, errOut.String())
	}
	got := out.String()
	want := "job-1\tqueued\ttitle:Evil]0;pwned Title31m\n"
	if got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	for _, r := range got {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			t.Errorf("control byte %#U survived in %q", r, got)
		}
	}
}

// A missing exact job lookup remains visible as an incomplete view instead of
// making an orphaned open action disappear behind truncated:false.
func TestActionsOpenFoldsMissingJobIntoTruncated(t *testing.T) {
	action := job.HumanAction{ID: 1, JobID: "old_job", Kind: "openurl_handoff", Status: "open"}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "actions.list":
			*result.(*[]job.HumanAction) = []job.HumanAction{action}
		case "jobs.list_v2":
			*result.(*api.JobsPage) = api.JobsPage{}
		case "jobs.get":
			if !reflect.DeepEqual(params, map[string]string{"job_id": action.JobID}) {
				t.Fatalf("jobs.get params = %#v", params)
			}
			return &ipc.RemoteError{Code: "not_found", Message: "job not found"}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	})
	root.SetArgs([]string{"--json", "actions", "open", "--dry-run"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	var page struct {
		URLs      []string `json:"urls"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.URLs) != 0 || !page.Truncated {
		t.Fatalf("missing job page = %s, want empty URLs and truncated:true", out.String())
	}
}

// An action papio itself cannot build a URL for is counted as skipped and
// marks the page truncated, instead of silently vanishing from a mixed queue.
func TestActionsOpenCountsURLLessHandoffsAsSkipped(t *testing.T) {
	oaURL := "https://oa.example.test/paper.pdf"
	actions := []job.HumanAction{
		{ID: 2, JobID: "job_dotty", Kind: "openurl_handoff", Status: "open", Detail: job.PublisherHandoffDetail},
		{ID: 1, JobID: "job_oa", Kind: "openurl_handoff", Status: "open", Detail: app.OABrowserHandoffActionDetail(oaURL)},
	}
	rows := []job.Row{
		{ID: "job_dotty", State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1234/../10.5555/x"}},
		{ID: "job_oa", State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1000/oa"}},
	}
	stubInstFor := func(string) (config.Institution, bool) { return config.Institution{}, false }
	targets, dropped, droppedNoURL, err := actionHandoffTargets(actions, rows, localActionRoute(stubInstFor), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || dropped != 0 || droppedNoURL != 1 {
		t.Fatalf("targets = %d, dropped = %d, noURL = %d; want 1, 0, 1", len(targets), dropped, droppedNoURL)
	}
	if targets[0].JobID != "job_oa" || targets[0].URL != oaURL {
		t.Fatalf("targets = %+v, want only the openable OA handoff", targets)
	}
	serve := func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "actions.list":
			*result.(*[]job.HumanAction) = actions
		case "actions.route_v1":
			return &ipc.RemoteError{Code: "unknown_method"}
		case "jobs.list_v2":
			*result.(*api.JobsPage) = api.JobsPage{Jobs: rows}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(ctx context.Context, method string, params any, result any) error {
		return serve(ctx, method, params, result)
	})
	root.SetArgs([]string{"--json", "actions", "open", "--dry-run"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	var page struct {
		URLs      []string `json:"urls"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.URLs) != 1 || page.URLs[0] != oaURL || !page.Truncated {
		t.Fatalf("mixed page = %s, want one URL with truncated:true", out.String())
	}
	out.Reset()
	errOut.Reset()
	root = NewInProcessRoot(&out, &errOut, config.Config{}, func(ctx context.Context, method string, params any, result any) error {
		return serve(ctx, method, params, result)
	})
	root.SetArgs([]string{"actions", "open", "--dry-run"})
	err = root.ExecuteContext(context.Background())
	if !errors.Is(err, errHandoffsSkipped) {
		t.Fatalf("err = %v, want errHandoffsSkipped for the URL-less handoff", err)
	}
	if !strings.Contains(out.String(), oaURL) || !strings.Contains(out.String(), "1 handoff(s) had no openable URL and were skipped") {
		t.Fatalf("output = %q, want the openable URL and the skipped-handoff notice", out.String())
	}
}

// When every selected handoff is URL-less the early "none openable" exit still
// prints its pointer, but must exit nonzero: a script must not read a handoff
// papio could not open as an empty queue.
func TestActionsOpenSingleURLLessHandoffExitsSkipped(t *testing.T) {
	action := job.HumanAction{ID: 2, JobID: "job_dotty", Kind: "openurl_handoff", Status: "open", Detail: job.PublisherHandoffDetail}
	row := job.Row{ID: "job_dotty", State: job.StateAwaitingHuman, Work: work.Work{DOI: "10.1234/../10.5555/x"}}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		switch method {
		case "actions.list":
			*result.(*[]job.HumanAction) = []job.HumanAction{action}
		case "jobs.get":
			*result.(*api.JobDetail) = api.JobDetail{Job: &row}
		case "actions.route_v1":
			return &ipc.RemoteError{Code: "unknown_method"}
		default:
			t.Fatalf("unexpected method %q: a URL-less handoff must reach no daemon mutation", method)
		}
		return nil
	})
	root.SetArgs([]string{"actions", "open", "--job", row.ID})
	err := root.ExecuteContext(context.Background())
	if !errors.Is(err, errHandoffsSkipped) {
		t.Fatalf("err = %v, want errHandoffsSkipped for a single URL-less handoff", err)
	}
	if !strings.Contains(out.String(), "none openable from here") {
		t.Fatalf("output = %q, want the none-openable pointer", out.String())
	}
}

// TestFocusReportsHandoffsTheDaemonWouldNotOpen covers the gap left when
// FocusHandoffs became honest about its queued count. The daemon skips a parked
// job whose access mode cannot be expressed as a handoff offer; the CLI used to
// branch only on SessionLive, so those jobs produced no frame, no browser tab,
// and no output — papio reporting success for something it had not done.
//
// The fallback must not open them either: they were skipped because their mode
// forbids institutional access, so launching the URL would defeat the ceiling.
func TestFocusReportsHandoffsTheDaemonWouldNotOpen(t *testing.T) {
	var opened []string
	var out bytes.Buffer
	focus := func(context.Context, []string) (api.ActionsOpenResult, error) {
		return api.ActionsOpenResult{Queued: 1, SessionLive: true}, nil
	}
	run := func(_ context.Context, _ string, args ...string) error {
		opened = append(opened, args[len(args)-1])
		return nil
	}
	err := focusOrOpenActionURLs(context.Background(),
		[]string{"https://a.test", "https://b.test"}, nil,
		[]string{"job_aaaaaaaaaaaaaaaaaaaaaaaaaa", "job_bbbbbbbbbbbbbbbbbbbbbbbbbb"},
		false, &out, focus, run)
	if !errors.Is(err, errHandoffsSkipped) {
		t.Fatalf("err = %v; want errHandoffsSkipped so scripts see the shortfall", err)
	}
	if len(opened) != 0 {
		t.Fatalf("opened %v; a skipped handoff must not be launched in the OS browser", opened)
	}
	if !strings.Contains(out.String(), "job_aaaaaaaaaaaaaaaaaaaaaaaaaa") || !strings.Contains(out.String(), "opened 1 handoffs") {
		t.Fatalf("output %q does not name the offered jobs or confirm what opened", out.String())
	}
	if !strings.Contains(out.String(), "1 of 2 handoffs were not opened") {
		t.Fatalf("output %q does not report the skipped handoff", out.String())
	}
}

func TestOpenActionURLsNamesTheTabsNotOpenedAfterLauncherFailure(t *testing.T) {
	calls := 0
	err := openActionURLs(context.Background(), []string{"https://a.test", "https://b.test", "https://c.test"}, false, &bytes.Buffer{},
		func(context.Context, string, ...string) error {
			calls++
			if calls == 2 {
				return errors.New("launcher failed")
			}
			return nil
		})
	if err == nil || !strings.Contains(err.Error(), "opened 1 of 3") || !strings.Contains(err.Error(), "not opened: https://b.test https://c.test") {
		t.Fatalf("partial launcher failure = %v; want opened count and the remaining urls", err)
	}
}
