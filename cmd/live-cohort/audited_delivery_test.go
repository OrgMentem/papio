// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"testing"
	"time"

	"papio/internal/bench"
	"papio/internal/livecohort"
	"papio/internal/store/storetest"
	"papio/internal/zotio"
)

func parseImports(opts *livecohort.Options, args ...string) error {
	fs := flag.NewFlagSet("live-cohort", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerImportFlags(fs, opts)
	return fs.Parse(args)
}

func TestAuditedImportFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zotio")
	const key, exe, auto = "-audited-import-key", "-delivery-executable", "-auto-import-key"
	for _, args := range [][]string{
		{key, "paper"}, {exe, path}, {key, "", exe, path}, {key, " ", exe, path},
		{key, "paper", key, "paper", exe, path}, {key, "paper", exe, path, exe, path},
		{key, "paper", exe, "zotio"}, {exe, ""}, {key, "paper", exe, path, auto, "other"},
	} {
		var opts livecohort.Options
		if parseImports(&opts, args...) == nil && checkRunFlags(&opts, time.Second, false, false) == nil {
			t.Errorf("accepted %q", args)
		}
	}
	opts := livecohort.Options{Resolver: "wanted"}
	if err := parseImports(&opts, key, "paper", key, "other", exe, path); err != nil {
		t.Fatal(err)
	}
	if err := checkRunFlags(&opts, time.Second, true, false); err != nil {
		t.Fatal(err)
	}
	if len(opts.AutoImportKeys) != 0 || len(opts.AuditedImportKeys) != 2 || !opts.AuditedImportKeys["paper"] || !opts.AuditedImportKeys["other"] || opts.DeliveryExecutable != path {
		t.Fatal("audited import changed the exact selection, executable or daemon auto-import policy")
	}
	if checkRunFlags(&opts, time.Second, false, true) == nil {
		t.Error("accepted -no-store")
	}
	opts.Force = true
	if checkRunFlags(&opts, time.Second, false, false) == nil {
		t.Error("accepted -force")
	}
}

type deliveryDaemon struct {
	check zotio.DeliveryCheck
	calls int
}

func (d *deliveryDaemon) Call(_ context.Context, method string, _, out any) error {
	d.calls++
	if method != "zotio.preflight_delivery_v1" {
		return errors.New("unexpected RPC")
	}
	*out.(*zotio.DeliveryCheck) = d.check
	return nil
}

func TestAuditedDeliveryPreflight(t *testing.T) {
	dir := storetest.DataDir(t)
	path := filepath.Join(dir, "zotio")
	d := &deliveryDaemon{check: zotio.DeliveryCheck{
		Executable: path, AttachmentMode: "stored", Connector: "ready", NewItemVia: "connector", ExistingItemVia: "connector",
	}}
	opts := livecohort.Options{Caller: d, RunID: "test", Cohort: bench.Cohort{
		SchemaVersion: bench.CohortSchemaVersion, ID: "panel",
		Works: []bench.Work{{Key: "paper", Request: bench.Request{DOI: "10.5555/paper"}, ExpectedClass: bench.AutonomousReady}},
	}}
	closeSafety, err := wireSafety(&opts, dir, filepath.Join(dir, "journal.json"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSafety()
	if err := parseImports(&opts, "-audited-import-key", "Paper", "-delivery-executable", path); err != nil {
		t.Fatal(err)
	}
	if err := preflightAuditedDelivery(t.Context(), &opts); err == nil || d.calls != 0 {
		t.Fatalf("unknown key reached the connector or passed: %v, calls=%d", err, d.calls)
	}
	opts.AuditedImportKeys = map[string]bool{"paper": true}
	if err := preflightAuditedDelivery(t.Context(), &opts); err != nil || d.calls != 1 {
		t.Fatalf("ready connector: %v, calls=%d", err, d.calls)
	}
	ready := d.check
	for _, change := range []func(*zotio.DeliveryCheck){
		func(c *zotio.DeliveryCheck) { c.Executable = filepath.Join(dir, "other", "zotio") },
		func(c *zotio.DeliveryCheck) { c.AttachmentMode = "linked-file" },
		func(c *zotio.DeliveryCheck) { c.Connector = "unknown" },
		func(c *zotio.DeliveryCheck) { c.NewItemVia = "" },
		func(c *zotio.DeliveryCheck) { c.ExistingItemVia = "web_api" },
	} {
		d.check = ready
		change(&d.check)
		if err := preflightAuditedDelivery(t.Context(), &opts); err == nil {
			t.Errorf("accepted delivery through %+v", d.check)
		}
	}
}
