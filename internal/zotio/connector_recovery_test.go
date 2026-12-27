// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
)

const replayRefusal = `{"kind":"precondition_unmet","code":9,"precondition":"stored_import_replay"}`

type recoveryCLI struct {
	*planCLI
	legacy        bool
	refusePreview bool
	report        string
	reportErr     error
	reads         int
	path          string
	staged        string
}

func (c *recoveryCLI) Preflight(ctx context.Context) (*PreflightResult, error) {
	p, err := c.planCLI.Preflight(ctx)
	if !c.legacy {
		p.Capabilities = []Capability{{Path: "import reconcile", Operation: "read"}}
	}
	return p, err
}

func (c *recoveryCLI) RunJSON(ctx context.Context, args ...string) (json.RawMessage, error) {
	switch {
	case slices.Contains(args, "resolve"):
		dir := args[len(args)-1]
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		c.staged = filepath.Join(dir, entries[0].Name())
		path, _ := json.Marshal(c.staged)
		c.manifest = strings.Replace(reconcileManifest, `"paper.pdf"`, string(path), 1)
	case slices.Contains(args, "reconcile"):
		c.reads++
		c.path = args[2]
		return json.RawMessage(c.report), c.reportErr
	case c.refusePreview && slices.Contains(args, "apply") && !slices.Contains(args, "--yes"):
		return json.RawMessage(replayRefusal), &definiteFailure{errors.New("exit 9")}
	}
	return c.planCLI.RunJSON(ctx, args...)
}

func TestConnectorRecovery(t *testing.T) {
	const confirmed = `{"results":[` + confirmedEntry + `]}`
	for _, scenario := range []string{"timeout", "expired claim", "preview refusal", "apply refusal", "manifest lost", "staging changed", "nonzero exit", "older claim"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			cli := &recoveryCLI{planCLI: &planCLI{preview: reconcilePreview, applyErr: context.DeadlineExceeded}, report: `{"results":[{"entry":1,"status":"unconfirmed","reason":"pending"}]}`}
			svc, id := readyPlanService(t, "", cli)
			cli.refusePreview = scenario == "preview refusal"
			cli.legacy = scenario == "older claim"
			plans, err := svc.PlanJobs(ctx, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			p := plans[0]
			writes := 1
			if cli.refusePreview {
				writes = 0
				if slices.Contains(p.ApplyArgs, "--yes") {
					t.Fatal("refusal authorized a create")
				}
			}
			if scenario == "apply refusal" {
				cli.apply = replayRefusal
				cli.applyErr = &definiteFailure{errors.New("exit 9")}
			}
			if scenario == "expired claim" {
				writes = 0
				if ok, err := svc.claimApply(ctx, applyKey(p), id, true); !ok || err != nil {
					t.Fatalf("claim: %v %v", ok, err)
				}
				advance(svc, applyClaimLease+time.Minute)
			} else {
				_, err = svc.Apply(ctx, p.ID, p.ConfirmationSHA256)
				if !isUnconfirmed(err) && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("initial apply: %v", err)
				}
			}
			cli.legacy = false
			advance(svc, ambiguousSettleWindow+time.Hour)
			if scenario == "nonzero exit" {
				cli.report = confirmed
				cli.reportErr = errors.New("exit 9")
			}
			if scenario == "manifest lost" || scenario == "staging changed" {
				path := p.ManifestPath
				if scenario == "staging changed" {
					path = cli.staged
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(`{"entries":[]}`), 0600); err != nil {
					t.Fatal(err)
				}
				again, err := svc.PlanJobs(ctx, []string{id})
				if err != nil || again[0].ID != p.ID {
					t.Fatalf("lost outstanding plan: %v", err)
				}
				if _, err := svc.Apply(ctx, p.ID, p.ConfirmationSHA256); !isUnconfirmed(err) || cli.reads != 0 {
					t.Fatalf("changed input: %v, reads=%d", err, cli.reads)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cli.found = reconcileFound
			cli.missing = func() ([]MissingPDFItem, error) { return nil, nil }
			if _, _, _, err := svc.PlanAndApply(ctx, id); !isUnconfirmed(err) || recordedStatus(t, svc, p) != "ambiguous" || jobState(t, svc, id) != job.StateReady || cli.applyCalls != writes {
				t.Fatalf("ambiguous: %v, writes=%d", err, cli.applyCalls)
			}
			cli.legacy = true
			if _, _, _, err := svc.PlanAndApply(ctx, id); !isUnconfirmed(err) {
				t.Fatalf("downgrade: %v", err)
			}
			cli.legacy = false
			cli.report = confirmed
			cli.reportErr = nil
			svc.AttachmentMode = "linked-file"
			status, parent, child, err := svc.PlanAndApply(ctx, id)
			if err != nil || status != "applied" || parent != "PARENT23" || child != "ATTACH23" || cli.path != p.ManifestPath || jobState(t, svc, id) != job.StateImported {
				t.Fatalf("receipt: %s %s %s %v", status, parent, child, err)
			}
			reads := cli.reads
			if _, err := svc.Apply(ctx, p.ID, p.ConfirmationSHA256); err != nil || cli.reads != reads || cli.applyCalls != writes || cli.resolveCalls != 1 {
				t.Fatalf("replay: %v, reads=%d, writes=%d, resolves=%d", err, cli.reads, cli.applyCalls, cli.resolveCalls)
			}
		})
	}
}
