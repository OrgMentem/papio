// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/resolvers/libkey"
	"papio/internal/syspause"
)

type accessFixture struct {
	t     *testing.T
	calls int
}

func (f *accessFixture) Do(req *http.Request) (*http.Response, error) {
	f.calls++
	if req.URL.Host != "public-api.thirdiron.com" || req.URL.Path != "/public/v1/libraries/42/articles/doi/10.1287/example" || req.URL.RawQuery != "" || req.Header.Get("Authorization") != "Bearer fixture-profile-key" {
		f.t.Fatal("lookup did not use the selected library, path and profile credential")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"type":"articles","doi":"10.1287/example","fullTextFile":"https://libkey.io/libraries/42/articles/123/full-text-file","contentLocation":"https://libkey.io/libraries/42/articles/123/content-location","linkResolverOpenUrl":"https://resolver.example.edu/catalogue"}}`))}, nil
}

func TestEZproxyLibKeyCombinedHandoff(t *testing.T) {
	ctx := context.Background()
	b, jobs, cfg, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(c *config.Config) {
		c.Browser.Resolvers = map[string]config.Institution{"alternate": {
			OpenURLBase: "https://resolver.example.edu/openurl", EZproxyPrefix: "https://proxy.example.edu/login?auth=sso&qurl=",
			LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: 42, LibKeyAPIKey: "fixture-profile-key",
		}}
		source := c.Sources[config.SourceLibKey]
		source.APIKey = "fixture-global-key"
		c.Sources[config.SourceLibKey] = source
	})
	fixture := &accessFixture{t: t}
	budgets := budget.New(jobs.S)
	restart := func() {
		b.svc.LibKey = libkey.NewRouter(libkey.Options{Client: fixture, Budgets: budgets, Credentials: &cfg})
	}
	restart()
	b.svc.Pause = syspause.New(jobs)
	b.svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		t.Fatal("an institutional route must never reach the daemon downloader")
		return fetch.Result{}, nil
	}
	id, err := b.svc.Submit(ctx, protocol.WorkRequest{SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_combined_access", Resolver: "alternate", Identifiers: &protocol.Identifiers{DOI: "10.1287/example"}})
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	row, err = jobs.Get(ctx, id)
	if err != nil || row.State != job.StateAwaitingHuman || fixture.calls != 1 {
		t.Fatalf("after acquisition: %+v, requests=%d, err=%v", row, fixture.calls, err)
	}
	runSync(t, b, helloWithFeatures(t, "0.21.0", institutionalMaterializationFeature, effectPermitFeature, "provider_drive_epoch_v1"))
	for i, want := range []string{
		"https://proxy.example.edu/login?auth=sso&qurl=https%3A%2F%2Fdoi.org%2F10.1287%2Fexample",
		"https://libkey.io/libraries/42/articles/123/full-text-file",
		"https://libkey.io/libraries/42/articles/123/content-location",
		"https://resolver.example.edu/catalogue",
		"https://resolver.example.edu/openurl?",
	} {
		action, err := b.openHandoffForJob(ctx, id)
		if err != nil || action == nil {
			t.Fatalf("step %d: %v, %v", i, action, err)
		}
		if i == 1 {
			restart()
			if _, err := b.svc.Pause.Pause(ctx, "fixture"); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := b.svc.ResolveActionURL(ctx, action, *row, app.RouteRefresh); err != nil || !ok || fixture.calls != 1 {
				t.Fatal("paused refresh contacted provider")
			}
			if _, err := b.svc.Pause.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			if target, _, err := b.svc.ResolveActionURL(ctx, action, *row, app.RoutePreview); err != nil || !strings.HasPrefix(target, "https://resolver.example.edu/openurl?") || fixture.calls != 1 {
				t.Fatal("cold preview should use OpenURL without a request")
			}
			if target, _, err := b.svc.ResolveActionURL(ctx, action, *row, app.RouteRefresh); err != nil || target != want || fixture.calls != 2 {
				t.Fatalf("explicit refresh: %q (%d requests)", target, fixture.calls)
			}
			for _, schema := range []int64{2, 3, 5} {
				frames, err := b.triageSnapshot(ctx, &protocol.TriageSnapshotRequestPayload{RequestID: "req_combined_access", SchemaVersions: []int64{schema}})
				if err != nil || len(frames) != 1 {
					t.Fatalf("snapshot: %v", err)
				}
				msg, err := protocol.DecodeBrowserMessage(frames[0])
				if err != nil {
					t.Fatal(err)
				}
				payload, ok := msg.Payload.(*protocol.TriageSnapshotResponsePayload)
				if !ok || len(payload.Items) != 1 || payload.Items[0].RequiresAuth != nil || (schema >= 3 && payload.Items[0].AuthRequirement != "unknown") {
					t.Fatalf("schema %d: %s", schema, frames[0])
				}
			}
		}
		raw, err := b.offer(*row, *action, config.ModeDelegated)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := protocol.DecodeBrowserMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		offer := msg.Payload.(*protocol.JobOfferPayload)
		target, ok, err := b.svc.ResolveActionURL(ctx, action, *row, app.RoutePreview)
		if err != nil || !ok || target != offer.OpenURL || !strings.HasPrefix(target, want) || offer.RequiresAuth != (i == 0 || i == 4) {
			t.Fatalf("step %d: preview=%s offer=%+v", i, target, offer)
		}
		t.Logf("attempt %d: %s", i+1, target)
		if i == 4 {
			break
		}
		if err := jobs.RecordEvent(ctx, id, "browser.job_accept", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		for j := range 2 {
			if err := b.outcome(ctx, id, fmt.Sprintf("refusal-%d-%d", i, j), &protocol.ProviderOutcomePayload{Outcome: "no_entitlement"}); err != nil {
				t.Fatal(err)
			}
		}
		if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != int64(i+2) {
			t.Fatalf("duplicate outcome advanced attempt: %d, %v", attempt, err)
		}
	}
}
