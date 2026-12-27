// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/artifact"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/work"
)

func TestBundleExportTwoValidatedSupplements(t *testing.T) {
	system, id, main := readyBundleSystem(t)
	router := Router(system)
	jobParams := map[string]string{"job_id": id}
	dest := filepath.Join(t.TempDir(), "bundle")
	params := map[string]string{"job_id": id, "output_dir": dest}
	var initial BundleResult
	if err := callMethod(t, router, "bundle.export_v3", params, &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Bundle.SchemaVersion != protocol.AcquisitionBundleSchemaVersionV2 || initial.Bundle.Components != nil {
		t.Fatalf("main-only bundle changed: %+v", initial.Bundle)
	}

	// Run the real payload and structural gates on the synthetic PDF corpus.
	// Only the worker transport changes: the test executable is not papio.
	system.App.Validate = func(_ context.Context, path, _ string, _ work.Work) (pdf.ValidationReport, error) {
		var report pdf.ValidationReport
		payload, err := pdf.ValidatePayloadFile(path, "application/pdf")
		if err != nil {
			return report, err
		}
		report.Payload = payload
		req, err := json.Marshal(map[string]string{"path": path})
		if err != nil {
			return report, err
		}
		var out bytes.Buffer
		if err := pdf.RunStructuralWorker(bytes.NewReader(req), &out); err != nil {
			return report, err
		}
		err = json.Unmarshal(out.Bytes(), &report.Structural)
		return report, err
	}
	landing := filepath.Join(system.Config.EffectiveAdoptionRoot(), id, protocol.SupplementComponentsDir)
	if err := os.MkdirAll(landing, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hyphen_wrap.pdf", "ligature.pdf"} {
		data, err := os.ReadFile(filepath.Join("..", "pdf", "testdata", "candidatecorpus", "sentinels", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(landing, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := system.App.AdoptBrowserSupplement(t.Context(), id, name); err != nil {
			t.Fatal(err)
		}
	}
	var receipt Receipt
	if err := callMethod(t, router, "jobs.receipt", jobParams, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.State != job.StateReady || len(receipt.Components) != 3 || receipt.Components[0].SHA256 != main.SHA256 {
		t.Fatalf("receipt after adoption: %+v", receipt)
	}
	var doc DocumentResult
	if err := callMethod(t, router, "bundle.document", jobParams, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != protocol.AcquisitionBundleSchemaVersionV3 || strings.Contains(doc.Document, "ligature.pdf") || strings.Contains(doc.Document, system.Config.DataDir) {
		t.Fatalf("unexpected document: %s", doc.Document)
	}
	var result BundleResult
	if err := callMethod(t, router, "bundle.export_v3", params, &result); err != nil {
		t.Fatal(err)
	}
	wire, err := os.ReadFile(result.Path)
	if err != nil || string(wire) != doc.Document {
		t.Fatalf("export differs from bundle.document: %v", err)
	}
	b, err := protocol.DecodeAcquisitionBundle(wire)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Components) != 3 || len(result.Bundle.Components) != 3 || b.ProvenanceDigest != result.Bundle.ProvenanceDigest || b.ProvenanceDigest == initial.Bundle.ProvenanceDigest {
		t.Fatalf("exported manifest: %+v", b)
	}
	for i, c := range b.Components {
		if c.Role != receipt.Components[i].Role || c.SHA256 != receipt.Components[i].SHA256 || (i > 0 && c.Role != job.ComponentSupplement) {
			t.Fatalf("component %d: %+v, receipt %+v", i, c, receipt.Components[i])
		}
		got, size, err := artifact.HashFile(filepath.Join(dest, filepath.FromSlash(c.Path)))
		if err != nil || got != c.SHA256 || size != c.SizeBytes {
			t.Fatalf("%s: hash %s, size %d, error %v", c.Path, got, size, err)
		}
		t.Logf("%s %s (%d bytes)", c.Role, c.Path, size)
	}
	for _, method := range []string{"bundle.export", "bundle.export_v2"} {
		var legacy BundleResult
		if err := callMethod(t, router, method, params, &legacy); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(legacy.Path)
		if err != nil || legacy.Bundle != nil || !bytes.Equal(got, wire) {
			t.Fatalf("%s must return only the path and preserve the full manifest: %+v, %v", method, legacy, err)
		}
	}
	stored, err := system.Artifacts.ArtifactPath(b.Components[1].SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	if err := callMethod(t, router, "bundle.export_v3", params, nil); err == nil || err.Code != "precondition_failed" || strings.Contains(err.Message, system.Config.DataDir) {
		t.Fatalf("missing supplement: %v", err)
	}
	var located ArtifactLocation
	if err := callMethod(t, router, "artifacts.locate", jobParams, &located); err != nil || located.SHA256 != main.SHA256 {
		t.Fatalf("main file no longer locatable: %+v, %v", located, err)
	}
}
