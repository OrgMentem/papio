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

	"papio/internal/artifact"
	"papio/internal/bundle"
	"papio/internal/job"
	"papio/internal/store"
)

const (
	replayRefusal = `{"kind":"precondition_unmet","code":9,"precondition":"stored_import_replay"}`
	// attachmentLostApply is zotio's answer when Zotero desktop saved the item
	// and received its PDF, but the reply to the PDF request never came.
	attachmentLostApply = `{"schema_version":1,"ok":false,"operation":"import.apply","mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"attempted":1,"applied":0,"no_op":0,"conflicts":1,"failed":0},"items":[{"op_id":"import.apply:001:create","key":"","status":"conflict","reason":{"via":"connector","committed":true,"session":"S1","connector_key":"C1","title":"Example Paper","attachment_url":"https://doi.org/10.1002/example","recovery_target":"parent_attachment_keys","message":"the attachment reply was lost"}}]}}`
	unconfirmedReport   = `{"results":[{"entry":1,"status":"unconfirmed","reason":"no live pair"}]}`
)

type recoveryCLI struct {
	*planCLI
	legacy        bool
	refusePreview bool
	report        string
	reportErr     error
	// check answers "import reconcile" from the manifest path; nil uses report.
	check  func(manifest string) string
	reads  int
	path   string
	staged string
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
		if c.check != nil {
			return json.RawMessage(c.check(c.path)), c.reportErr
		}
		return json.RawMessage(c.report), c.reportErr
	case c.refusePreview && slices.Contains(args, "apply") && !slices.Contains(args, "--yes"):
		return json.RawMessage(replayRefusal), &definiteFailure{errors.New("exit 9")}
	}
	return c.planCLI.RunJSON(ctx, args...)
}

// connectorDesktop holds what Zotero desktop stored, which outlives a papio
// restart. Each save makes one parent with one PDF.
type connectorDesktop struct {
	t    *testing.T
	cli  *recoveryCLI
	pdfs []string
}

func newConnectorDesktop(t *testing.T) (*connectorDesktop, *recoveryCLI) {
	cli := &recoveryCLI{planCLI: &planCLI{preview: reconcilePreview}}
	desktop := &connectorDesktop{t: t, cli: cli}
	cli.check = desktop.receipt
	return desktop, cli
}

func (d *connectorDesktop) manifestPDF(manifest string) string {
	d.t.Helper()
	data, err := os.ReadFile(manifest)
	if err != nil {
		d.t.Fatal(err)
	}
	var m importManifest
	if err := json.Unmarshal(data, &m); err != nil || len(m.Entries) != 1 {
		d.t.Fatalf("manifest %s: %v", data, err)
	}
	sha, _, err := artifact.HashFile(m.Entries[0].Path)
	if err != nil {
		d.t.Fatal(err)
	}
	return sha
}

func (d *connectorDesktop) save() {
	d.t.Helper()
	at := slices.Index(d.cli.applyArgs, "apply")
	if at < 0 {
		d.t.Fatalf("not a manifest import: %v", d.cli.applyArgs)
	}
	d.pdfs = append(d.pdfs, d.manifestPDF(d.cli.applyArgs[at+1]))
}

func (d *connectorDesktop) receipt(manifest string) string {
	d.t.Helper()
	if d.cli.desktopDown || len(d.pdfs) != 1 || d.pdfs[0] != d.manifestPDF(manifest) {
		return unconfirmedReport
	}
	return `{"results":[` + confirmedEntry + `]}`
}

// reopenService is a daemon restart: only the data directory, the clock and
// Zotero survive it.
func reopenService(t *testing.T, old *Service) *Service {
	t.Helper()
	if err := old.Store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), old.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	artifacts, err := artifact.New(old.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{
		CLI: old.CLI, Store: db, DataDir: old.DataDir, Now: old.Now,
		Bundle: &bundle.Exporter{Jobs: &job.Store{S: db}, Artifacts: artifacts, DataDir: old.DataDir},
	}
}

func importedTransitions(t *testing.T, svc *Service, id string) []map[string]any {
	t.Helper()
	events, err := svc.Bundle.Jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var imported []map[string]any
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		if event["kind"] == "job.transition" && detail["to"] == job.StateImported {
			imported = append(imported, detail)
		}
	}
	return imported
}

// Zotero stored the parent and its PDF, but papio never learned it. After a
// restart papio must deliver that pair, and must not write to Zotero again.
func TestConnectorDeliveryAcrossRestart(t *testing.T) {
	for _, scenario := range []string{"lost reply", "killed zotio", "papio crash"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			desktop, cli := newConnectorDesktop(t)
			cli.applyFn = func(context.Context) (json.RawMessage, error) {
				desktop.save()
				cli.desktopDown = true
				switch scenario {
				case "lost reply":
					return json.RawMessage(attachmentLostApply), errMutationIncomplete
				case "killed zotio":
					return nil, context.DeadlineExceeded
				}
				panic(scenario) // leaves the claim in progress
			}
			svc, id := readyPlanService(t, "", cli)
			err := func() (err error) {
				defer func() {
					if r := recover(); r != nil {
						if r != any("papio crash") {
							panic(r)
						}
						err = errors.New("papio crash")
					}
				}()
				_, _, _, err = svc.PlanAndApply(ctx, id)
				return err
			}()
			if err == nil || len(desktop.pdfs) != 1 || jobState(t, svc, id) != job.StateReady {
				t.Fatalf("interrupted import: %v, PDFs=%d", err, len(desktop.pdfs))
			}

			// The mirror shows a parent without its PDF. That must not invite
			// an attach while the closed desktop cannot show the receipt.
			cli.found = reconcileFound
			cli.missing = func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil }
			advance(svc, applyClaimLease+time.Minute)
			for range 2 {
				svc = reopenService(t, svc)
				if _, _, _, err := svc.PlanAndApply(ctx, id); !isUnconfirmed(err) || jobState(t, svc, id) != job.StateReady || cli.applyCalls != 1 {
					t.Fatalf("closed desktop: %v, writes=%d", err, cli.applyCalls)
				}
			}

			cli.desktopDown = false
			svc = reopenService(t, svc)
			status, parent, child, err := svc.PlanAndApply(ctx, id)
			if err != nil || status != "applied" || parent != "PARENT23" || child != "ATTACH23" || jobState(t, svc, id) != job.StateImported {
				t.Fatalf("delivery = %s %s %s, %v", status, parent, child, err)
			}

			reads := cli.reads
			for range 2 {
				svc = reopenService(t, svc)
				status, parent, child, err := svc.PlanAndApply(ctx, id)
				if err != nil || status != "applied" || parent != "PARENT23" || child != "ATTACH23" {
					t.Fatalf("repeated import = %s %s %s, %v", status, parent, child, err)
				}
				plans, err := svc.PlanJobs(ctx, []string{id})
				if err != nil {
					t.Fatal(err)
				}
				again, err := svc.Apply(ctx, plans[0].ID, plans[0].ConfirmationSHA256)
				if err != nil || again.ParentKey != "PARENT23" || again.AttachmentKey != "ATTACH23" {
					t.Fatalf("repeated apply = %+v, %v", again, err)
				}
			}
			if len(desktop.pdfs) != 1 || cli.applyCalls != 1 || cli.resolveCalls != 1 || cli.reads != reads {
				t.Fatalf("PDFs=%d writes=%d resolves=%d reads=%d, want one save and %d reads", len(desktop.pdfs), cli.applyCalls, cli.resolveCalls, cli.reads, reads)
			}
			imported := importedTransitions(t, svc, id)
			if len(imported) != 1 || imported[0]["parent_key"] != "PARENT23" || imported[0]["attachment_key"] != "ATTACH23" {
				t.Fatalf("imported transitions = %v, want one with both keys", imported)
			}
		})
	}
}

// A report that is not exactly one well-formed receipt for this save proves
// nothing: papio keeps the plan, writes nothing and waits for a valid one.
func TestConnectorDeliveryRefusesWrongReceipts(t *testing.T) {
	for name, tc := range map[string]struct {
		report string
		err    error
	}{
		"two receipts":  {report: `{"results":[` + confirmedEntry + `,` + confirmedEntry + `]}`},
		"another entry": {report: `{"results":[` + strings.Replace(confirmedEntry, `"entry":1`, `"entry":2`, 1) + `]}`},
		"one key twice": {report: `{"results":[` + strings.Replace(confirmedEntry, "ATTACH23", "PARENT23", 1) + `]}`},
		"no PDF key":    {report: `{"results":[` + strings.Replace(confirmedEntry, "ATTACH23", "", 1) + `]}`},
		"failed read":   {report: `{"results":[` + confirmedEntry + `]}`, err: errors.New("exit 9")},
		// zotio answers "unconfirmed" for each of these while the PDF is there.
		"unread attachments": {report: `{"results":[{"entry":1,"status":"unconfirmed","reason":"reading attachments: HTTP 500"}]}`},
		"another library":    {report: `{"results":[{"entry":1,"status":"unconfirmed","reason":"the file or library differs from the pending import"}]}`},
		"duplicate PDF":      {report: `{"results":[{"entry":1,"status":"unconfirmed","reason":"multiple live item and attachment pairs match this file"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			desktop, cli := newConnectorDesktop(t)
			cli.applyFn = func(context.Context) (json.RawMessage, error) {
				desktop.save()
				return json.RawMessage(attachmentLostApply), errMutationIncomplete
			}
			cli.check = func(string) string { return tc.report }
			cli.reportErr = tc.err
			svc, id := readyPlanService(t, "", cli)
			// The mirror then shows a matching item without a PDF, and later
			// with one. Neither says whether this save stored its PDF.
			for _, missing := range [][]MissingPDFItem{{{Key: "AB12CD34"}}, nil, nil} {
				if _, _, _, err := svc.PlanAndApply(ctx, id); !isUnconfirmed(err) || jobState(t, svc, id) != job.StateReady || cli.applyCalls != 1 {
					t.Fatalf("wrong receipt: %v, writes=%d", err, cli.applyCalls)
				}
				plan, err := svc.priorDelivery(ctx, id)
				if err != nil || plan == nil || recordedStatus(t, svc, plan) != "ambiguous" {
					t.Fatalf("wrong receipt retired the plan: %+v, %v", plan, err)
				}
				cli.found = reconcileFound
				cli.missing = func() ([]MissingPDFItem, error) { return missing, nil }
				svc = reopenService(t, svc)
				advance(svc, ambiguousSettleWindow+time.Minute)
			}
			cli.check, cli.reportErr = desktop.receipt, nil
			status, parent, child, err := svc.PlanAndApply(ctx, id)
			if err != nil || status != "applied" || parent != "PARENT23" || child != "ATTACH23" || len(desktop.pdfs) != 1 || cli.applyCalls != 1 {
				t.Fatalf("valid receipt = %s %s %s, %v; PDFs=%d writes=%d", status, parent, child, err, len(desktop.pdfs), cli.applyCalls)
			}
		})
	}
}

// An older zotio has no receipt to ask for. The job must still finish on the
// parent that Zotero saved instead of waiting forever, and must not attach
// when that parent has a PDF after all.
func TestConnectorDeliveryFinishesParentWithoutReceiptSupport(t *testing.T) {
	for _, tc := range []struct {
		name, status, attachment string
		missing                  []MissingPDFItem
		writes                   int
	}{
		{"PDF missing", "applied", "AT56CH90", []MissingPDFItem{{Key: "AB12CD34"}}, 2},
		{"PDF present", "duplicate", "", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, cli := newConnectorDesktop(t)
			cli.legacy = true
			cli.applyFn = func(context.Context) (json.RawMessage, error) {
				if cli.applyCalls == 1 {
					return json.RawMessage(attachmentLostApply), errMutationIncomplete
				}
				return json.RawMessage(reconcileAttached), nil
			}
			svc, id := readyPlanService(t, "", cli)
			for _, when := range []string{"lost reply", "parent not synced"} {
				if _, _, _, err := svc.PlanAndApply(ctx, id); err == nil || jobState(t, svc, id) != job.StateReady || cli.applyCalls != 1 {
					t.Fatalf("%s: %v, writes=%d", when, err, cli.applyCalls)
				}
				svc = reopenService(t, svc)
			}
			cli.found = reconcileFound
			cli.missing = func() ([]MissingPDFItem, error) { return tc.missing, nil }
			status, parent, child, err := svc.PlanAndApply(ctx, id)
			if err != nil || status != tc.status || parent != "AB12CD34" || child != tc.attachment || jobState(t, svc, id) != job.StateImported {
				t.Fatalf("delivery = %s %s %s, %v", status, parent, child, err)
			}
			if cli.reads != 0 || cli.applyCalls != tc.writes || (tc.writes == 2 && (!slices.Contains(cli.applyArgs, "attachments") || !slices.Contains(cli.applyArgs, "AB12CD34"))) {
				t.Fatalf("writes=%d, last=%v", cli.applyCalls, cli.applyArgs)
			}
		})
	}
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
