// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/watch"
	"papio/internal/zotio"
)

func TestParseWatchCadence(t *testing.T) {
	for _, test := range []struct {
		input string
		want  int
	}{
		{"daily", 24}, {"weekly", 168}, {"6h", 6}, {" 48H ", 48},
	} {
		got, err := parseWatchCadence(test.input)
		if err != nil || got != test.want {
			t.Fatalf("parseWatchCadence(%q) = %d, %v; want %d, nil", test.input, got, err, test.want)
		}
	}
	for _, input := range []string{"", "hourly", "0h", "-1h", "1d"} {
		if _, err := parseWatchCadence(input); err == nil {
			t.Fatalf("parseWatchCadence(%q) succeeded", input)
		}
	}
}

func TestWatchCommandExposesRequestedFlags(t *testing.T) {
	command := newWatchCommand(&options{})
	add, _, err := command.Find([]string{"add"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"label", "collection", "kind", "mode", "cadence", "limit-per-run", "year-from", "year-to", "oa-only", "cites", "cited-by"} {
		if add.Flags().Lookup(name) == nil {
			t.Fatalf("watch add missing --%s", name)
		}
	}
	if add.Flags().Lookup("related-to") != nil {
		t.Fatal("watch add still registers --related-to, which every watch refuses")
	}
}

func TestWatchAddRefusesConflictingSnowballInputsLocally(t *testing.T) {
	for _, args := range [][]string{
		{"watch", "add", "--cites", "10.1000/a", "--cited-by", "10.1000/b"},
		{"watch", "add", "retrieval", "--cites", "10.1000/a"},
	} {
		var stdout, stderr bytes.Buffer
		root := NewRoot(&stdout, &stderr)
		root.SetArgs(args)
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		if err := root.Execute(); err == nil {
			t.Fatalf("%v error = %v, want a local refusal", args, err)
		}
	}
}

func TestWatchCommandBackfillArgsAndDigestMetadata(t *testing.T) {
	command := newWatchCommand(&options{})
	add, _, err := command.Find([]string{"add"})
	if err != nil {
		t.Fatal(err)
	}
	if err := add.Flags().Set("kind", "backfill"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args    []string
		wantErr bool
	}{
		{args: nil},
		{args: []string{"query"}, wantErr: true},
	} {
		if err := add.Args(add, test.args); (err != nil) != test.wantErr {
			t.Fatalf("backfill Args(%q) error = %v, want error %v", test.args, err, test.wantErr)
		}
	}
	digest, _, err := command.Find([]string{"digest"})
	if err != nil {
		t.Fatal(err)
	}
	if digest.Annotations["mcp:read-only"] != "true" || digest.Flags().Lookup("limit") == nil {
		t.Fatalf("watch digest metadata = %#v, flags = %#v", digest.Annotations, digest.Flags())
	}
}

func TestWatchAddAllowsCitationSnowballWithoutQuery(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		if method != "watch.add" {
			t.Fatalf("method = %q, want watch.add", method)
		}
		input, ok := params.(watch.CreateInput)
		if !ok {
			t.Fatalf("params = %T, want watch.CreateInput", params)
		}
		if input.Query != "" || input.Filters.Cites != "HTTPS://DOI.ORG/10.1000/Seed." {
			t.Fatalf("watch input = %+v, want cites-only filter", input)
		}
		*result.(*watch.Watch) = watch.Watch{ID: 1, Label: "cites: 10.1000/seed"}
		return nil
	})
	root.SetArgs([]string{"watch", "add", "--cites", "HTTPS://DOI.ORG/10.1000/Seed."})
	if err := root.Execute(); err != nil {
		t.Fatalf("watch add --cites: %v (%s)", err, stderr.String())
	}
}

func TestWatchAddQueryOrCitationSnowballArgs(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		cites   string
		wantErr string
	}{
		{name: "missing query and snowball", wantErr: "query is required unless a citation snowball"},
		{name: "cites without query", cites: "10.1000/seed"},
		{name: "query", args: []string{"retrieval"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := newWatchCommand(&options{})
			add, _, err := command.Find([]string{"add"})
			if err != nil {
				t.Fatal(err)
			}
			if test.cites != "" {
				if err := add.Flags().Set("cites", test.cites); err != nil {
					t.Fatal(err)
				}
			}
			err = add.Args(add, test.args)
			if test.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("watch add Args(%q) error = %v, want %q", test.args, err, test.wantErr)
			}
		})
	}
}

func TestWatchListRendersCitationFilters(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method != "watch.list_v2" {
			t.Fatalf("method = %q, want watch.list_v2", method)
		}
		*result.(*[]watch.TaggedWatch) = []watch.TaggedWatch{{Watch: watch.Watch{
			ID: 1, Label: "seed", CadenceHours: 24, Enabled: true, Filters: watch.Filters{Cites: "10.1000/seed"},
		}}}
		return nil
	})
	root.SetArgs([]string{"watch", "list"})
	if err := root.Execute(); err != nil {
		t.Fatalf("watch list: %v (%s)", err, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "cites 10.1000/seed") {
		t.Fatalf("watch list output = %q, want citation filter", got)
	}
}

func TestWatchListJSONIncludesCitationFilters(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method != "watch.list_v2" {
			t.Fatalf("method = %q, want watch.list_v2", method)
		}
		*result.(*[]watch.TaggedWatch) = []watch.TaggedWatch{{Watch: watch.Watch{
			ID: 1, Filters: watch.Filters{CitedBy: "10.1000/seed"},
		}}}
		return nil
	})
	root.SetArgs([]string{"--json", "watch", "list"})
	if err := root.Execute(); err != nil {
		t.Fatalf("watch list --json: %v (%s)", err, stderr.String())
	}
	var listed struct {
		Watches   []watch.Watch `json:"watches"`
		Truncated bool          `json:"truncated"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Watches) != 1 || listed.Watches[0].Filters.CitedBy != "10.1000/seed" || listed.Truncated {
		t.Fatalf("JSON watch list = %+v, want cited_by filter", listed)
	}
}

func TestWatchRunDisplaysReportedAlertWorks(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		if method != "watch.run" {
			t.Fatalf("method = %q, want watch.run", method)
		}
		*result.(*watch.RunResult) = watch.RunResult{WatchID: 7, Reported: 2}
		return nil
	})
	root.SetArgs([]string{"watch", "run", "7"})
	if err := root.Execute(); err != nil {
		t.Fatalf("watch run: %v (%s)", err, stderr.String())
	}
	if got := stdout.String(); got != "Watch 7 reported 2 new work(s) — papio watch digest 7\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestWatchOutputShowsAnIncompleteScan(t *testing.T) {
	execute := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
			switch method {
			case "watch.list_v2":
				*result.(*[]watch.TaggedWatch) = []watch.TaggedWatch{{Watch: watch.Watch{
					ID: 3, Label: "trust", CadenceHours: 24, Enabled: true,
					LastError: "discovery scan incomplete: openalex: scan limit of 4 pages reached\x1b[31m",
				}}}
			case "watch.run":
				*result.(*watch.RunResult) = watch.RunResult{WatchID: 3, Degraded: true}
			default:
				t.Fatalf("method = %q", method)
			}
			return nil
		})
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v (%s)", args, err, stderr.String())
		}
		return stdout.String()
	}
	if got, want := execute("watch", "list"), "3 | trust | every 24h | enabled | last run: discovery scan incomplete: openalex: scan limit of 4 pages reached[31m\n"; got != want {
		t.Fatalf("watch list = %q, want %q", got, want)
	}
	if got, want := execute("watch", "run", "3"), "Watch 3 queued 0 paper(s); discovery scan incomplete — see papio watch list\n"; got != want {
		t.Fatalf("watch run = %q, want %q", got, want)
	}
}

func TestWatchResumeReportsResumedWatch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		if method != "watch.resume" {
			t.Fatalf("method = %q, want watch.resume", method)
		}
		if input, ok := params.(watch.IDInput); !ok || input.ID != 7 {
			t.Fatalf("params = %#v, want watch.IDInput{ID: 7}", params)
		}
		*result.(*watch.Watch) = watch.Watch{ID: 7, Label: "folding", CadenceHours: 24, Enabled: true}
		return nil
	})
	root.SetArgs([]string{"watch", "resume", "7"})
	if err := root.Execute(); err != nil {
		t.Fatalf("watch resume: %v (%s)", err, stderr.String())
	}
	if got := stdout.String(); got != "Resumed watch 7 (folding); it runs again every 24h\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestWatchResumeRefusalsNameTheNextStep(t *testing.T) {
	for _, test := range []struct {
		name   string
		remote *ipc.RemoteError
		want   string
	}{
		{
			name:   "no recovery run",
			remote: &ipc.RemoteError{Code: "precondition_failed", Message: "watch has no successful run since it was disabled", Detail: &ipc.ErrorDetail{ErrorClass: api.WatchResumeRecoveryNeededClass}},
			want:   "run `papio watch run 7` until it succeeds, then resume it",
		},
		{
			name:   "already enabled",
			remote: &ipc.RemoteError{Code: "precondition_failed", Message: "watch is not disabled", Detail: &ipc.ErrorDetail{ErrorClass: api.WatchResumeNotDisabledClass}},
			want:   "watch 7 is already enabled",
		},
		{
			name:   "missing watch",
			remote: &ipc.RemoteError{Code: "not_found", Message: "record not found"},
			want:   "watch 7 not found",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(context.Context, string, any, any) error {
				return test.remote
			})
			root.SetArgs([]string{"watch", "resume", "7"})
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("watch resume error = %v, want it to contain %q", err, test.want)
			}
			var remote *ipc.RemoteError
			if !errors.As(err, &remote) || remote.Code != test.remote.Code {
				t.Fatalf("watch resume error = %v, want the daemon's %s error wrapped", err, test.remote.Code)
			}
		})
	}
}

func TestAcquireFromDigestRejectsIncompatibleInputs(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "positional identifier", args: []string{"acquire", "--from-digest", "7", "10.1000/example"}, want: "positional"},
		{name: "batch", args: []string{"acquire", "--from-digest", "7", "--batch", "works.jsonl"}, want: "--batch"},
		{name: "zotio", args: []string{"acquire", "--from-digest", "7", "--from-zotio"}, want: "--from-zotio"},
		{name: "empty keys", args: []string{"acquire", "--from-digest", "7", "--keys", ""}, want: "at least one"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, _ any) error {
				t.Fatalf("unexpected RPC %q", method)
				return nil
			})
			root.SetArgs(test.args)
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("acquire %v error = %v, want message containing %q", test.args[1:], err, test.want)
			}
		})
	}
}

func TestAcquireFromDigestPreservesOpaqueRepeatedKeys(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		if method != "watch.digest_acquire" {
			t.Fatalf("method = %q, want watch.digest_acquire", method)
		}
		var request struct {
			ID   int64    `json:"id"`
			Keys []string `json:"keys"`
		}
		encoded, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		if err := json.Unmarshal(encoded, &request); err != nil {
			t.Fatalf("unmarshal params: %v", err)
		}
		if request.ID != 7 {
			t.Fatalf("digest ID = %d, want 7", request.ID)
		}
		if len(request.Keys) != 2 || request.Keys[0] != "a study, revisited" || request.Keys[1] != "another study" {
			t.Fatalf("digest keys = %#v, want opaque, trimmed repeated keys", request.Keys)
		}
		*result.(*api.WatchDigestAcquireResult) = api.WatchDigestAcquireResult{Queued: 2}
		return nil
	})
	root.SetArgs([]string{"acquire", "--from-digest", "7", "--keys", " a study, revisited ", "--keys", "\tanother study\n"})
	if err := root.Execute(); err != nil {
		t.Fatalf("acquire --from-digest --keys: %v (%s)", err, stderr.String())
	}
}

func TestAcquireSingleLabelDefaultsCollection(t *testing.T) {
	for _, test := range []struct {
		name           string
		args           []string
		wantCollection string
	}{
		{name: "label seeds collection", args: []string{"acquire", "--doi", "10.1000/x", "--label", "trust handoff"}, wantCollection: "trust handoff"},
		{name: "explicit collection wins", args: []string{"acquire", "--doi", "10.1000/x", "--label", "trust handoff", "--collection", "Reading"}, wantCollection: "Reading"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
				// acquire now submits through acquire.submit_v2, which reports
				// whether the request matched a live job. The legacy method is
				// still reachable as the older-daemon fallback and is covered
				// by the dedup tests; this one only asserts collection seeding.
				if method != "acquire.submit_v2" {
					t.Fatalf("method = %q, want acquire.submit_v2", method)
				}
				submit, ok := params.(acquireSubmitV2Params)
				if !ok {
					t.Fatalf("params = %T, want acquireSubmitV2Params", params)
				}
				request := submit.Request
				if request.Collection != test.wantCollection {
					t.Fatalf("collection = %q, want %q", request.Collection, test.wantCollection)
				}
				*result.(*api.SubmitV2Result) = api.SubmitV2Result{JobID: "job_test_0001"}
				return nil
			})
			root.SetArgs(test.args)
			if err := root.Execute(); err != nil {
				t.Fatalf("acquire --label: %v (%s)", err, stderr.String())
			}
		})
	}
}

func TestAcquireFromZotioParsesLimit(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		if method != "zotio.queue" {
			t.Fatalf("method = %q, want zotio.queue", method)
		}
		options, ok := params.(zotio.QueueOptions)
		if !ok {
			t.Fatalf("params = %T, want zotio.QueueOptions", params)
		}
		if options.Limit != 7 {
			t.Fatalf("queue limit = %d, want 7", options.Limit)
		}
		*result.(*zotio.QueueResult) = zotio.QueueResult{}
		return nil
	})
	root.SetArgs([]string{"acquire", "--from-zotio", "--limit", "7"})
	if err := root.Execute(); err != nil {
		t.Fatalf("acquire --from-zotio --limit: %v (%s)", err, stderr.String())
	}
}

// entry.Title/Authors/DOI are third-party bibliographic metadata: watch.Store
// normalizes them with only strings.TrimSpace before persisting a digest row
// (internal/watch/store.go), so whoever registers the record in a
// Crossref/OpenAlex/RSS feed that matches an operator's watch controls these
// strings verbatim. Before this fix, `papio watch digest` printed them
// straight to the terminal, reopening the same escape-injection hole
// store.StripTerminalControls closes for `papio activity`.
func TestWatchDigestStripsTerminalControlBytes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entry   watch.DigestEntry
		wantRow string
	}{
		{
			name: "escape and osc sequence in title and authors",
			entry: watch.DigestEntry{
				Year: 2026, Authors: "Evil\x1b]0;pwned\x07 Author", Title: "Evil\x1b[31mTitle", DOI: "10.1000/evil\u009b31m",
			},
			wantRow: "2026 | Evil]0;pwned Author | Evil[31mTitle | 10.1000/evil31m | —\n",
		},
		{
			name: "printable non-ASCII survives byte-for-byte",
			entry: watch.DigestEntry{
				Year: 2026, Authors: "Café Über", Title: "日本語のタイトル", DOI: "10.1000/plain", IsOA: true,
			},
			wantRow: "2026 | Café Über | 日本語のタイトル | 10.1000/plain | OA\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
				if method != "watch.digest" {
					t.Fatalf("method = %q, want watch.digest", method)
				}
				*result.(*struct {
					WatchID int64               `json:"watch_id"`
					Entries []watch.DigestEntry `json:"entries"`
				}) = struct {
					WatchID int64               `json:"watch_id"`
					Entries []watch.DigestEntry `json:"entries"`
				}{WatchID: 1, Entries: []watch.DigestEntry{tc.entry}}
				return nil
			})
			root.SetArgs([]string{"watch", "digest", "1"})
			if err := root.Execute(); err != nil {
				t.Fatalf("watch digest 1: %v (%s)", err, stderr.String())
			}
			got := stdout.String()
			if got != tc.wantRow {
				t.Fatalf("stdout = %q, want %q", got, tc.wantRow)
			}
			for _, r := range got {
				if r == '\n' {
					continue
				}
				if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
					t.Errorf("control byte %#U survived in %q", r, got)
				}
			}
		})
	}
}

// watchDigestStub serves watch.digest with `pending` entries and records
// every mutating method the command reached.
func watchDigestStub(t *testing.T, pending int, mutated *[]string) func(context.Context, string, any, any) error {
	t.Helper()
	return func(_ context.Context, method string, _ any, result any) error {
		switch method {
		case "watch.digest":
			entries := make([]watch.DigestEntry, pending)
			for i := range entries {
				entries[i] = watch.DigestEntry{WorkKey: fmt.Sprintf("doi:10.5555/%d", i)}
			}
			*result.(*api.WatchDigestResult) = api.WatchDigestResult{WatchID: 7, Entries: entries}
		case "watch.remove_v2", "watch.remove", "watch.digest_clear":
			*mutated = append(*mutated, method)
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	}
}

// watchRemoveV2Stub serves watch.remove_v2 the way the new daemon does:
// pending entries refuse unless the caller confirms the discard. watch.digest
// reports `pending` entries; every reached mutation is recorded.
func watchRemoveV2Stub(t *testing.T, pending int, mutated *[]string) func(context.Context, string, any, any) error {
	t.Helper()
	return func(_ context.Context, method string, params any, result any) error {
		switch method {
		case "watch.digest":
			entries := make([]watch.DigestEntry, pending)
			for i := range entries {
				entries[i] = watch.DigestEntry{WorkKey: fmt.Sprintf("doi:10.5555/%d", i)}
			}
			*result.(*api.WatchDigestResult) = api.WatchDigestResult{WatchID: 7, Entries: entries}
		case "watch.remove_v2":
			var discard bool
			if v2, ok := params.(api.WatchRemoveV2Params); ok {
				discard = v2.DiscardDigest
			}
			if pending > 0 && !discard {
				return &ipc.RemoteError{Code: "precondition_failed", Message: "watch has pending digest works", Detail: &ipc.ErrorDetail{ErrorClass: api.WatchRemoveDigestPendingClass}}
			}
			*mutated = append(*mutated, method)
		case "watch.remove", "watch.digest_clear":
			*mutated = append(*mutated, method)
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	}
}

func TestWatchRemoveRefusesToDeletePendingDigestWorks(t *testing.T) {
	var mutated []string
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, watchRemoveV2Stub(t, 3, &mutated))
	root.SetArgs([]string{"watch", "remove", "7"})
	if err := root.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "3 pending") || !strings.Contains(err.Error(), "--discard-digest") {
		t.Fatalf("remove with pending digest = %v, want a refusal naming the count and --discard-digest", err)
	}
	if len(mutated) != 0 {
		t.Fatalf("refused remove reached %v", mutated)
	}

	root = NewInProcessRoot(&out, &errOut, config.Config{}, watchRemoveV2Stub(t, 3, &mutated))
	root.SetArgs([]string{"watch", "remove", "7", "--discard-digest"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("remove --discard-digest: %v", err)
	}
	// A watch with nothing pending loses nothing, so it needs no confirmation.
	root = NewInProcessRoot(&out, &errOut, config.Config{}, watchRemoveV2Stub(t, 0, &mutated))
	root.SetArgs([]string{"watch", "remove", "7"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("remove with an empty digest: %v", err)
	}
	if len(mutated) != 2 || mutated[0] != "watch.remove_v2" || mutated[1] != "watch.remove_v2" {
		t.Fatalf("mutations = %v, want two atomic removals", mutated)
	}
}

// An older daemon answers watch.remove_v2 with unknown_method, and the CLI
// must fall back to today's two-step guard instead of failing the remove.
func TestWatchRemoveFallsBackOnOlderDaemons(t *testing.T) {
	var mutated []string
	var out, errOut bytes.Buffer
	oldDaemon := func(_ context.Context, method string, _ any, result any) error {
		if method == "watch.remove_v2" {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		}
		return watchDigestStub(t, 0, &mutated)(context.Background(), method, nil, result)
	}
	root := NewInProcessRoot(&out, &errOut, config.Config{}, oldDaemon)
	root.SetArgs([]string{"watch", "remove", "7"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("remove on an older daemon: %v", err)
	}
	if len(mutated) != 1 || mutated[0] != "watch.remove" {
		t.Fatalf("mutations = %v, want the legacy watch.remove fallback", mutated)
	}

	// The fallback still guards: pending digest works refuse without
	// --discard-digest, and nothing is removed.
	mutated = nil
	guarded := func(_ context.Context, method string, params any, result any) error {
		if method == "watch.remove_v2" {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		}
		return watchDigestStub(t, 2, &mutated)(context.Background(), method, params, result)
	}
	root = NewInProcessRoot(&out, &errOut, config.Config{}, guarded)
	root.SetArgs([]string{"watch", "remove", "7"})
	if err := root.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "2 pending") {
		t.Fatalf("fallback remove with pending digest = %v, want the pending refusal", err)
	}
	if len(mutated) != 0 {
		t.Fatalf("refused fallback remove reached %v", mutated)
	}
}

func TestWatchDigestClearRequiresAllAndPreviewsTheFullCount(t *testing.T) {
	var mutated []string
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, watchDigestStub(t, watch.DigestLimitMax, &mutated))
	root.SetArgs([]string{"watch", "digest", "clear", "7"})
	if err := root.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d or more", watch.DigestLimitMax)) || !strings.Contains(err.Error(), "--all") {
		t.Fatalf("clear without --all = %v, want a refusal naming the pending count and --all", err)
	}

	out.Reset()
	root = NewInProcessRoot(&out, &errOut, config.Config{}, watchDigestStub(t, 120, &mutated))
	root.SetArgs([]string{"--json", "watch", "digest", "clear", "7", "--all", "--dry-run"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("clear --dry-run: %v", err)
	}
	var preview watchDigestClearPreview
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil || !preview.DryRun || preview.WouldClear != 120 || preview.Truncated {
		t.Fatalf("dry-run preview = %+v, %v; want 120 works, complete", preview, err)
	}
	if len(mutated) != 0 {
		t.Fatalf("refused or dry-run clear reached %v", mutated)
	}

	root = NewInProcessRoot(&out, &errOut, config.Config{}, watchDigestStub(t, 120, &mutated))
	root.SetArgs([]string{"watch", "digest", "clear", "7", "--all"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("clear --all: %v", err)
	}
	if len(mutated) != 1 || mutated[0] != "watch.digest_clear" {
		t.Fatalf("mutations = %v, want one clear", mutated)
	}
}

func TestWatchAddPinsADiscoverySource(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var input watch.CreateInput
	var reply error
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, _ string, params any, result any) error {
		input = params.(watch.CreateInput)
		*result.(*watch.Watch) = watch.Watch{ID: 1, Label: "asthma"}
		return reply
	})
	root.SetArgs([]string{"watch", "add", "asthma", "--source", "pubmed"})
	if err := root.Execute(); err != nil {
		t.Fatalf("watch add --source: %v (%s)", err, stderr.String())
	}
	if input.Filters.Source != "pubmed" || watchFilterSummary(input.Filters) != "source pubmed" {
		t.Fatalf("filters = %+v, summary %q", input.Filters, watchFilterSummary(input.Filters))
	}
	reply = &ipc.RemoteError{Code: "invalid_argument", Message: `json: unknown field "source"`}
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "requires a daemon running this papio version") {
		t.Fatalf("older daemon error = %v, want upgrade advice", err)
	}
}
