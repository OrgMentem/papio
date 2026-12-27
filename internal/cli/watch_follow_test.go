// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/watch"
)

func runWatchCLI(t *testing.T, rpc func(method string, params, result any) error, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		return rpc(method, params, result)
	})
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), err
}

func TestWatchAddUsesV2OnlyForFollowTargets(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		method string
		want   watch.Filters
	}{
		{[]string{"retrieval"}, "watch.add", watch.Filters{}},
		{[]string{"--cites", "10.1000/a"}, "watch.add", watch.Filters{Cites: "10.1000/a"}},
		{[]string{"asthma[mh]", "--related-to", "PMID:123"}, "watch.add", watch.Filters{RelatedTo: "PMID:123"}},
		{[]string{"asthma[mh]", "--cites", "10.1000/a", "--source", "pubmed"}, "watch.add", watch.Filters{Cites: "10.1000/a", Source: "pubmed"}},
		{[]string{"--author", "A1", "--venue", "2167-8359"}, "watch.add_v2", watch.Filters{AuthorID: "A1", SourceISSN: "2167-8359"}},
		{[]string{"--cites-library", "group"}, "watch.add_v2", watch.Filters{CitesLibrary: "group"}},
		{[]string{"--cites-collection", "ABCD2345"}, "watch.add_v2", watch.Filters{CitesCollection: "ABCD2345"}},
		{[]string{"retrieval", "--cites", "10.1000/a", "--source", "openalex"}, "watch.add", watch.Filters{Cites: "10.1000/a", Source: "openalex"}},
	} {
		called := ""
		_, err := runWatchCLI(t, func(method string, params, _ any) error {
			called = method
			if got := params.(watch.CreateInput).Filters; got != tc.want {
				t.Errorf("%v filters = %+v, want %+v", tc.args, got, tc.want)
			}
			return nil
		}, append([]string{"watch", "add"}, tc.args...)...)
		if err != nil || called != tc.method {
			t.Errorf("%v called %q, %v; want %q", tc.args, called, err, tc.method)
		}
	}
}

func TestWatchCommandsWithAnOlderDaemon(t *testing.T) {
	older := func(method string, _, result any) error {
		switch method {
		case "watch.list":
			*result.(*[]watch.Watch) = []watch.Watch{{ID: 3, Label: "trust", CadenceHours: 24, Enabled: true}}
			return nil
		case "watch.edit_v1", "watch.resume":
			return nil
		}
		return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
	}
	out, err := runWatchCLI(t, older, "watch", "list")
	if err != nil || !strings.Contains(out, "trust") {
		t.Fatalf("watch list = %q, %v", out, err)
	}
	if _, err := runWatchCLI(t, older, "watch", "edit", "3", "--label", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := runWatchCLI(t, older, "watch", "resume", "3"); err != nil {
		t.Fatal(err)
	}
	if _, err := runWatchCLI(t, older, "watch", "add", "--author", "A1"); err == nil || !strings.Contains(err.Error(), "papio daemon stop") {
		t.Fatalf("watch add --author = %v, want the daemon remedy", err)
	}
}

func TestWatchListShowsFollowTargets(t *testing.T) {
	out, err := runWatchCLI(t, func(_ string, _, result any) error {
		*result.(*[]watch.Watch) = []watch.Watch{{ID: 3, Label: "x", CadenceHours: 24, Enabled: true, Filters: watch.Filters{AuthorID: "A1", SourceISSN: "S2", Source: "openalex"}}}
		return nil
	}, "watch", "list")
	if err != nil || !strings.Contains(out, "enabled | author A1, venue S2, source openalex") {
		t.Fatalf("watch list = %q, %v", out, err)
	}
}
