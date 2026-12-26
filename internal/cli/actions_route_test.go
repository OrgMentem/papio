// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/resolvers/libkey"
	"papio/internal/work"
)

const actionFullText = "https://libkey.io/libraries/1234/articles/555/full-text-file"

type actionLookup struct{ calls int }

func (lookup *actionLookup) Do(*http.Request) (*http.Response, error) {
	lookup.calls++
	body := `{"data":{"id":555,"type":"articles","doi":"10.1000/demo","fullTextFile":"` + actionFullText + `"}}`
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestActionsOpenRunningProfile(t *testing.T) {
	ctx := context.Background()
	cfg := mcpTestConfig(t)
	inst := config.Institution{
		OpenURLBase: "https://resolver.example.test/openurl", EZproxyPrefix: "https://proxy.example.test/login?url=",
		LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: 1234, LibKeyAPIKey: "synthetic-test-only",
	}
	cfg.Browser.Resolvers = map[string]config.Institution{"demo": inst}
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	lookup := &actionLookup{}
	system.App.LibKey = libkey.NewRouter(libkey.Options{Client: lookup, Budgets: system.Budgets, Credentials: &cfg})
	call := routerCall(api.Router(system))
	var reply json.RawMessage
	if err := call(ctx, "system.pause", map[string]string{"reason": "test explicit opens"}, &reply); err != nil {
		t.Fatal(err)
	}
	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-focus-001","seq":0,"payload":{"extension_version":"0.8.0"}}`)
	if err := call(ctx, "browser.sync", map[string]any{"session_id": "aaaabbbbccccddddeeeeffff00001111", "messages": []json.RawMessage{hello}}, &reply); err != nil {
		t.Fatal(err)
	}
	park := func(name, detail string) string {
		t.Helper()
		id, err := system.Jobs.CreateRequest(ctx, "request_"+name, work.Work{DOI: "10.1000/" + name}, "", "", job.Policy{
			Resolver: "demo", AccessMode: config.ModeDelegated, DesiredVersion: "any",
		}, nil, job.PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "openurl_handoff", detail, nil, job.Access(false, "")); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// The CLI sees the edited profile before the daemon restarts.
	pending := cfg
	pending.Browser.Resolvers = map[string]config.Institution{"demo": {OpenURLBase: "https://pending.example.test/openurl"}}
	run := func(id, want string, dry bool, calls int) {
		t.Helper()
		var out, stderr bytes.Buffer
		root := NewInProcessRoot(&out, &stderr, pending, call)
		args := []string{"actions", "open", "--job", id, "--json"}
		if dry {
			args = append(args, "--dry-run")
		}
		root.SetArgs(args)
		if err := root.ExecuteContext(ctx); err != nil {
			t.Fatalf("%v: %v (%s)", args, err, stderr.String())
		}
		t.Logf("papio %s\n%s%s", strings.Join(args, " "), out.String(), stderr.String())
		var page struct {
			URLs      []string `json:"urls"`
			Truncated bool     `json:"truncated"`
		}
		if err := json.Unmarshal(out.Bytes(), &page); err != nil || page.Truncated || len(page.URLs) != 1 || page.URLs[0] != want || lookup.calls != calls {
			t.Fatalf("page=%+v err=%v lookups=%d, want %q and %d lookups", page, err, lookup.calls, want, calls)
		}
	}
	t.Logf("[browser.resolvers.demo]\nopenurl_base_url = %q\nlibkey_mode = %q\nlibkey_library_id = %d\nezproxy_prefix = %q", inst.OpenURLBase, inst.LibKeyMode, inst.LibKeyLibraryID, inst.EZproxyPrefix)
	paused := park("paused", job.LibKeyHandoffDetail)
	run(paused, app.OpenURL(inst.OpenURLBase, work.Work{DOI: "10.1000/paused"}), false, 0)
	if !system.Pause.Paused(ctx) {
		t.Fatal("an explicit open resumed acquisition")
	}
	if err := call(ctx, "system.resume", struct{}{}, &reply); err != nil {
		t.Fatal(err)
	}
	id := park("demo", job.LibKeyHandoffDetail)
	run(id, app.OpenURL(inst.OpenURLBase, work.Work{DOI: "10.1000/demo"}), true, 0)
	run(id, actionFullText, false, 1)
	run(id, actionFullText, true, 1)
	publisher := park("publisher", job.PublisherHandoffDetail)
	proxyURL := inst.EZproxyPrefix + "https://doi.org/10.1000/publisher"
	run(publisher, proxyURL, true, 1)

	// Capture launcher arguments instead of starting the OS browser when
	// focus is unsupported. Neither URL may come from the pending profile.
	opt := inProcessOptions(io.Discard, io.Discard, nil, call)
	resolve := actionRouteResolver(ctx, opt, "", pending.InstitutionFor, true)
	for jobID, want := range map[string]string{id: actionFullText, publisher: proxyURL} {
		actions, err := system.Jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
		if err != nil || len(actions) != 1 {
			t.Fatalf("open actions: %+v, %v", actions, err)
		}
		row, err := system.Jobs.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		route, err := resolve(actions[0], *row)
		if err != nil {
			t.Fatal(err)
		}
		var launched string
		err = focusOrOpenActionURLs(ctx, []string{route.URL}, nil, []string{jobID}, false, io.Discard,
			func(context.Context, []string) (api.ActionsOpenResult, error) {
				return api.ActionsOpenResult{}, &ipc.RemoteError{Code: "unknown_method"}
			},
			func(_ context.Context, _ string, args ...string) error {
				launched = args[len(args)-1]
				return nil
			})
		if err != nil || launched != want || lookup.calls != 1 {
			t.Fatalf("launcher target %q, want %q; lookups=%d, err=%v", launched, want, lookup.calls, err)
		}
	}
}
