// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/campaign"
	"papio/internal/config"
	"papio/internal/ipc"
)

// runTagged runs one command against a daemon stub that answers each method
// with fixed JSON and "unknown_method" for the rest. It returns the output and
// the params of every call, by method.
func runTagged(t *testing.T, replies map[string]string, args ...string) (string, map[string]string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	calls := map[string]string{}
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		calls[method] = string(raw)
		reply, ok := replies[method]
		if !ok {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		}
		return json.Unmarshal([]byte(reply), result)
	})
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), calls, err
}

func TestAcquireTagFlag(t *testing.T) {
	_, calls, err := runTagged(t, map[string]string{"acquire.submit_v2": `{"job_id":"job_1"}`},
		"acquire", "10.1000/tagged", "--tag", "lit-review", "--tag", "Smith, J.")
	if err != nil || !strings.Contains(calls["acquire.submit_v2"], `"tags":["lit-review","Smith, J."]`) {
		t.Fatalf("submit params = %s, %v; want both tags, the comma kept", calls["acquire.submit_v2"], err)
	}
	_, calls, err = runTagged(t, map[string]string{"acquire.submit_v2": `{"job_id":"job_1"}`}, "acquire", "10.1000/plain")
	if err != nil || strings.Contains(calls["acquire.submit_v2"], "tags") {
		t.Fatalf("untagged submit params = %s, %v; an older daemon rejects the key", calls["acquire.submit_v2"], err)
	}
	_, calls, err = runTagged(t, map[string]string{"zotio.queue": `{"queued":[],"skipped":[]}`}, "acquire", "--from-zotio", "--tag", "backfill")
	if err != nil || !strings.Contains(calls["zotio.queue"], `"tags":["backfill"]`) {
		t.Fatalf("queue params = %s, %v", calls["zotio.queue"], err)
	}
	for _, args := range [][]string{
		{"acquire", "10.1000/x", "--tag", "papio:needs-action"},
		{"acquire", "10.1000/x", "--tag", ""},
		{"acquire", "--from-digest", "1", "--tag", "x"},
	} {
		_, calls, err := runTagged(t, nil, args...)
		var usage *usageError
		if !errors.As(err, &usage) || len(calls) != 0 {
			t.Fatalf("%q = %v after %d calls, want a usage error before any call", args, err, len(calls))
		}
	}
}

func TestWatchTagCommands(t *testing.T) {
	const tagged = `{"id":4,"label":"trust","kind":"discovery","mode":"acquire","query":"trust","filters":{},"cadence_hours":24,"per_run_cap":10,"enabled":true,"created_at":"","consecutive_failures":0,"tags":["papio"]}`
	untagged := strings.Replace(tagged, `,"tags":["papio"]`, "", 1)

	out, calls, err := runTagged(t, map[string]string{"watch.add_v2": tagged}, "--json", "watch", "add", "trust", "--tag", "papio")
	if err != nil || !strings.Contains(calls["watch.add_v2"], `"tags":["papio"]`) || !strings.Contains(out, `"tags"`) {
		t.Fatalf("watch add = %s, params %s, %v", out, calls["watch.add_v2"], err)
	}
	if _, calls, err = runTagged(t, map[string]string{"watch.add": untagged}, "watch", "add", "trust"); err != nil || len(calls) != 1 {
		t.Fatalf("untagged watch add used %v, %v; want watch.add alone", calls, err)
	}
	if _, _, err = runTagged(t, nil, "watch", "add", "trust", "--tag", "papio"); err == nil || !strings.Contains(err.Error(), "daemon predates it") {
		t.Fatalf("older daemon error = %v, want the upgrade message", err)
	}

	if _, calls, err = runTagged(t, map[string]string{"watch.edit_v2": untagged}, "watch", "edit", "4", "--tag", ""); err != nil || !strings.Contains(calls["watch.edit_v2"], `"tags":[]`) {
		t.Fatalf("clearing edit params = %s, %v", calls["watch.edit_v2"], err)
	}

	if out, _, err = runTagged(t, map[string]string{"watch.list_v2": "[" + tagged + "]"}, "watch", "list"); err != nil || !strings.Contains(out, "tags: papio") {
		t.Fatalf("watch list = %q, %v", out, err)
	}
	if out, _, err = runTagged(t, map[string]string{"watch.list": "[" + untagged + "]"}, "watch", "list"); err != nil || !strings.Contains(out, "4 | trust") {
		t.Fatalf("watch list against an older daemon = %q, %v", out, err)
	}
}

func TestCampaignTagsReachEveryChunk(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Zotio.Executable = "zotio"
	export := filepath.Join(t.TempDir(), "refs.bib")
	if err := os.WriteFile(export, []byte("@article{a,\n  doi = {10.1000/alpha},\n  title = {Alpha},\n  year = {2020}\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runFlow(t, cfg, &flowDaemon{}, "campaign", "import", export, "--tag", "thesis")
	if err != nil {
		t.Fatal(err)
	}
	var imported struct {
		Manifest campaignManifest `json:"manifest"`
	}
	if err := json.Unmarshal([]byte(out), &imported); err != nil {
		t.Fatal(err)
	}
	path, err := campaign.Path(cfg.DataDir, imported.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := campaign.Load(path, imported.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := campaign.SubmitOptions(cfg, stored).Tags; len(got) != 1 || got[0] != "thesis" {
		t.Fatalf("chunk submission tags = %q, want the campaign's", got)
	}
}
