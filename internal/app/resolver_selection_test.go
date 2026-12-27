// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/config"
)

func TestResolverSelection(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	svc.Config.Browser.OpenURLBase = "https://default.example/open"
	svc.Config.Browser.Resolvers = map[string]config.Institution{"a": {OpenURLBase: "https://a.example/open"}, "z": {OpenURLBase: "https://z.example/open"}}
	ctx := context.Background()
	ranks := map[string]int{}
	svc.ResolverAvailability = func(context.Context, []string) map[string]int { return ranks }
	check := func(id, pin, mode, want string, auto bool) {
		t.Helper()
		wr := doiRequestFor(id)
		wr.Resolver = pin
		wr.AccessModeOverride = mode
		jid, err := svc.Submit(ctx, wr)
		if err != nil {
			t.Fatal(err)
		}
		row, err := jobs.Get(ctx, jid)
		if err != nil {
			t.Fatal(err)
		}
		if row.Policy.Resolver != want || (len(row.Policy.ResolverChoices) > 0) != auto {
			t.Fatalf("%s: %+v", id, row.Policy)
		}
		wire, err := json.Marshal(row)
		if err != nil || strings.Contains(string(wire), "resolver_choices") {
			t.Fatalf("private choices on wire: %v", err)
		}
	}
	check("wr_no_browser", "", "", "default", true)
	svc.Config.Browser.DefaultResolver = "z"
	check("wr_preferred", "", "", "z", true)
	ranks["a"] = 2
	check("wr_active", "", "", "a", true)
	check("wr_pinned", "default", "", "default", false)
	check("wr_conservative", "", config.ModeConservative, "z", false)
	check("wr_assisted", "", config.ModeAssisted, "z", false)
	wr := doiRequestFor("wr_replay")
	first, err := svc.SubmitOnceWithAutoImport(ctx, wr, nil)
	if err != nil {
		t.Fatal(err)
	}
	delete(ranks, "a")
	again, err := svc.SubmitOnceWithAutoImport(ctx, wr, nil)
	if err != nil || again != first {
		t.Fatalf("unstable replay: %s %v", again, err)
	}
	wr.Resolver = "a"
	if _, err := svc.SubmitOnceWithAutoImport(ctx, wr, nil); err == nil {
		t.Fatal("pin conflated with automatic selection")
	}
	svc.Config.Browser.DefaultResolver = ""
	svc.Config.Browser.OpenURLBase = ""
	check("wr_named_only", "", "", "a", true)
	delete(svc.Config.Browser.Resolvers, "a")
	check("wr_single_named", "", "", "z", true)
	delete(svc.Config.Browser.Resolvers, "z")
	check("wr_no_profiles", "", "", "", false)
}
