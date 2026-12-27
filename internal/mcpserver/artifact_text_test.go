// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"papio/internal/api"
	"papio/internal/artifact"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/work"
)

func TestArtifactTextResourceReadsThroughDaemonAndRechecksAccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("converter fixture uses POSIX shell")
	}
	ctx := t.Context()
	system := newResourceSystem(t)
	id, err := system.Jobs.CreateRequest(ctx, "wr_text_resource", work.Work{DOI: "10.1000/resource"}, "", "", job.Policy{AccessMode: system.Config.AccessMode, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := system.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "fixture.pdf")
	if err := os.WriteFile(file, []byte("%PDF-1.4\nfixture\n%%EOF"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, size, err := artifact.HashFile(file)
	if err != nil {
		t.Fatal(err)
	}
	path, _, err := system.Artifacts.Promote(file, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: size, Path: path, MIME: "application/pdf", PageCount: 2, IdentityResult: "pass"}); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	converter := filepath.Join(t.TempDir(), "pdftotext")
	if err := os.WriteFile(converter, []byte("#!/bin/sh\nprintf 'one\\ftwo\\f'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	system.PDFCapability = pdf.Capability{PDFToText: converter}
	c := newTestClient(t, system, toolDependencies{}, emptyFactory)
	listed, err := c.ListResourceTemplates(ctx, mcplib.ListResourceTemplatesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range listed.ResourceTemplates {
		raw, err := json.Marshal(entry.URITemplate)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) == `"papio://artifacts/{sha256}/text"` && entry.MIMEType == "application/json" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing JSON artifact text template")
	}
	req := mcplib.ReadResourceRequest{}
	req.Params.URI = "papio://artifacts/" + sha + "/text"
	res, err := c.ReadResource(ctx, req)
	if err != nil || len(res.Contents) != 1 {
		t.Fatalf("read text = %+v, err=%v", res, err)
	}
	content, ok := res.Contents[0].(mcplib.TextResourceContents)
	if !ok || content.URI != req.Params.URI || content.MIMEType != "application/json" {
		t.Fatalf("resource = %+v", res.Contents[0])
	}
	var got api.ArtifactTextResult
	if err := json.Unmarshal([]byte(content.Text), &got); err != nil || got.Text != "one\ftwo\f" || got.PagesTotal != 2 || got.FirstPage != 1 || got.LastPage != 2 || got.Chars != 8 || got.Truncated {
		t.Fatalf("text result = %s, err=%v", content.Text, err)
	}
	t.Log(content.Text)
	if _, err := system.Store.DB().ExecContext(ctx, `UPDATE jobs SET state = ? WHERE id = ?`, job.StateNeedsReview, id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadResource(ctx, req); err == nil || !strings.Contains(err.Error(), "not ready or imported") {
		t.Fatalf("resource ignored daemon refusal after revocation: %v", err)
	}
}

func TestArtifactTextResourceRejectsMalformedURIsBeforeConnecting(t *testing.T) {
	c := newTestClient(t, nil, toolDependencies{connect: func() (Connection, error) {
		t.Error("malformed URI reached a daemon connection")
		return Connection{}, os.ErrInvalid
	}}, emptyFactory)
	for _, bad := range []string{"job_1", strings.Repeat("g", 64), strings.Repeat("A", 64), strings.Repeat("a", 63), "..%2fquarantine"} {
		req := mcplib.ReadResourceRequest{}
		req.Params.URI = "papio://artifacts/" + bad + "/text"
		if _, err := c.ReadResource(t.Context(), req); err == nil {
			t.Errorf("accepted %s", req.Params.URI)
		}
	}
}
