// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package watch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/job"
	"papio/internal/work"
	"papio/internal/zotio"
)

func TestWatchTagsPersistAndEdit(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{Query: "tags", CadenceHours: 24, Tags: []string{" papio ", "papio", "lit-review"}})
	if want := []string{"papio", "lit-review"}; !reflect.DeepEqual(created.Tags, want) {
		t.Fatalf("created tags = %q, want %q", created.Tags, want)
	}
	if wire, _ := json.Marshal(created.V1()); strings.Contains(string(wire), `"tags":`) {
		t.Fatalf("Watch carries a tags key an older client rejects: %s", wire)
	}
	if wire, _ := json.Marshal(created); !strings.Contains(string(wire), `"tags":["papio","lit-review"]`) {
		t.Fatalf("Watch = %s, want the tags", wire)
	}

	label := "renamed"
	kept, err := watches.Edit(ctx, EditInput{ID: created.ID, Label: &label})
	if err != nil || !reflect.DeepEqual(kept.Tags, created.Tags) {
		t.Fatalf("an unrelated edit left tags %q, %v", kept.Tags, err)
	}
	cleared, err := watches.Edit(ctx, EditInput{ID: created.ID, Tags: &[]string{}})
	if err != nil || len(cleared.Tags) != 0 {
		t.Fatalf("cleared tags = %q, %v", cleared.Tags, err)
	}
	if _, err := watches.Edit(ctx, EditInput{ID: created.ID, Tags: &[]string{"papio:mine"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("reserved tag error = %v, want invalid input", err)
	}
}

func TestWatchTagsReachQueuedJobs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	for _, mode := range []string{ModeAcquire, ModeAlert} {
		t.Run(mode, func(t *testing.T) {
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{Mode: mode, Query: "tags", CadenceHours: 24, PerRunCap: 1, Tags: []string{"from-watch"}})
			cfg := config.Default()
			cfg.AccessMode = "conservative"
			cfg.Zotio.ImportTags = []string{"papio"}
			runner := &Runner{
				Store: watches, Notifier: &fakeNotifier{}, DataDir: t.TempDir(), Now: func() time.Time { return now },
				Discovery: &fakeDiscovery{works: []discovery.DiscoveredWork{{Work: work.Work{DOI: "10.1000/tagged", Title: "Tagged", Authors: []string{"Ada"}, Year: 2026}}}},
				Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
				Submitter: &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}},
			}
			if mode == ModeAcquire {
				if result, err := runner.Run(ctx, watched.ID); err != nil || result.Queued != 1 {
					t.Fatalf("run = %+v, %v; want one queued job", result, err)
				}
			} else {
				if _, err := watches.RecordDigest(ctx, watched.ID, now, []DigestEntry{{WorkKey: "10.1000/tagged", Title: "Tagged", DOI: "10.1000/tagged"}}); err != nil {
					t.Fatal(err)
				}
				if queued, err := runner.AcquireDigest(ctx, watched.ID, nil); err != nil || queued != 1 {
					t.Fatalf("AcquireDigest = %d, %v; want 1", queued, err)
				}
			}
			var tags string
			var class job.QueueClass
			if err := watches.S.DB().QueryRowContext(ctx, `SELECT queue_class, json_extract(policy_json, '$.import_tags') FROM jobs`).Scan(&class, &tags); err != nil || tags != `["papio","from-watch"]` {
				t.Fatalf("job import tags = %s, %v; want the configured and the watch tags", tags, err)
			}
			if class != job.QueueBackground {
				t.Fatalf("watch job class = %q; want background", class)
			}
		})
	}
}
