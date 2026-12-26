// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/filing"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

// exportFilesFixture runs export commands against a real store and router.
type exportFilesFixture struct {
	t      *testing.T
	system *bootstrap.System
	// report, when set, answers acquire.report.
	report *batch.Report
}

func newExportFilesFixture(t *testing.T) *exportFilesFixture {
	t.Helper()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	return &exportFilesFixture{t: t, system: system}
}

// job creates a job; a non-empty body also stores it as the ready artifact.
func (f *exportFilesFixture) job(request, doi, body, identity string) (id, sha string) {
	f.t.Helper()
	return f.jobFor(request, work.Work{Title: "Synthetic " + request, DOI: doi}, body, identity)
}

func (f *exportFilesFixture) jobFor(request string, w work.Work, body, identity string) (id, sha string) {
	f.t.Helper()
	ctx := context.Background()
	jobs := f.system.Jobs
	id, err := jobs.CreateRequest(ctx, request, w, "", "",
		job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		f.t.Fatal(err)
	}
	if body == "" {
		return id, ""
	}
	sum := sha256.Sum256([]byte(body))
	sha = hex.EncodeToString(sum[:])
	path := f.artifactPath(sha)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", Path: path, IdentityResult: identity}); err != nil {
		f.t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		f.t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		f.t.Fatal(err)
	}
	return id, sha
}

func (f *exportFilesFixture) artifactPath(sha string) string {
	f.t.Helper()
	path, err := f.system.Artifacts.ArtifactPath(sha)
	if err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *exportFilesFixture) run(args ...string) (stdout, stderr string, err error) {
	f.t.Helper()
	var out, errOut bytes.Buffer
	inner := routerCall(api.Router(f.system))
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(ctx context.Context, method string, params, result any) error {
		if method == "acquire.report" && f.report != nil {
			*result.(*batch.Report) = *f.report
			return nil
		}
		return inner(ctx, method, params, result)
	})
	root.SetArgs(append([]string{"export"}, args...))
	err = root.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

func (f *exportFilesFixture) runJSON(args ...string) exportResult {
	f.t.Helper()
	out, errOut, err := f.run(append(args, "--json")...)
	if err != nil {
		f.t.Fatalf("export %v: %v (%s)", args, err, errOut)
	}
	var result exportResult
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Files == nil {
		f.t.Fatalf("receipt = %q, %v; want a files block", out, err)
	}
	return result
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestExportWithFilesDirectoryWritesVerifiedCopiesAndRelativeLinks(t *testing.T) {
	f := newExportFilesFixture(t)
	first, sha := f.job("one", "10.5555/one", "%PDF-1.4 one", "pass")
	f.job("two", "10.5555/two", "%PDF-1.4 two", "user_confirmed")
	dir := t.TempDir()
	ris, pdfs := filepath.Join(dir, "refs.ris"), filepath.Join(dir, "my pdfs")

	result := f.runJSON("ledger", "--with-files="+pdfs, "-o", ris)
	if result.Records != 2 || result.Files.Attached != 2 || len(result.Files.Missing) != 0 || result.Files.Directory != pdfs {
		t.Fatalf("result = %+v files %+v", result, result.Files)
	}
	name := filing.Key(first, pdfs, sha) + ".pdf"
	payload := mustRead(t, ris)
	if !strings.Contains(payload, "L1  - my pdfs/"+name+"\r\n") {
		t.Fatalf("RIS = %q, want a link relative to the export file", payload)
	}
	links := regexp.MustCompile(`(?m)^L1  - (.+?)\r$`).FindAllStringSubmatch(payload, -1)
	if len(links) != 2 {
		t.Fatalf("links = %v, want one for each record", links)
	}
	for _, link := range links {
		if body := mustRead(t, filepath.Join(dir, filepath.FromSlash(link[1]))); !strings.HasPrefix(body, "%PDF-1.4 ") {
			t.Fatalf("linked file holds %q", body)
		}
	}

	// A second export reuses the same copies.
	bib := filepath.Join(dir, "refs.bib")
	if result := f.runJSON("ledger", "--with-files="+pdfs, "-o", bib); result.Files.Attached != 2 {
		t.Fatalf("rerun files = %+v", result.Files)
	}
	if entries, _ := os.ReadDir(pdfs); len(entries) != 2 {
		t.Fatalf("directory holds %d entries after a rerun, want 2", len(entries))
	}
	if payload := mustRead(t, bib); !strings.Contains(payload, "file = {:my pdfs/"+name+":application/pdf}") {
		t.Fatalf("BibTeX = %q", payload)
	}
}

func TestExportWithFilesNeverLinksUnvalidatedOrConflictingFiles(t *testing.T) {
	f := newExportFilesFixture(t)
	queued, _ := f.job("queued", "10.5555/queued", "", "")
	unsure, _ := f.job("unsure", "10.5555/unsure", "%PDF-1.4 unsure", "needs_review")
	corrupt, corruptSHA := f.job("corrupt", "10.5555/corrupt", "%PDF-1.4 corrupt", "pass")
	taken, takenSHA := f.job("taken", "10.5555/taken", "%PDF-1.4 taken", "pass")
	if err := os.WriteFile(f.artifactPath(corruptSHA), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pdfs := filepath.Join(dir, "pdfs")
	if err := os.Mkdir(pdfs, 0o700); err != nil {
		t.Fatal(err)
	}
	occupied := filepath.Join(pdfs, filing.Key(taken, pdfs, takenSHA)+".pdf")
	if err := os.WriteFile(occupied, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	ris := filepath.Join(dir, "refs.ris")
	result := f.runJSON("job", queued, unsure, corrupt, taken, "--with-files="+pdfs, "-o", ris)
	want := map[string]string{
		queued: fileNotAcquired, unsure: fileIdentityUnconfirmed,
		corrupt: fileArtifactUnavailable, taken: fileDestinationConflict,
	}
	if result.Records != 4 || result.Files.Attached != 0 || len(result.Files.Missing) != len(want) {
		t.Fatalf("files = %+v", result.Files)
	}
	for _, missing := range result.Files.Missing {
		if want[missing.JobID] != missing.Reason || missing.Key == "" {
			t.Errorf("missing = %+v, want reason %q", missing, want[missing.JobID])
		}
	}
	if payload := mustRead(t, ris); strings.Contains(payload, "L1  - ") {
		t.Fatalf("RIS = %q, want no link", payload)
	}
	if mustRead(t, occupied) != "mine" {
		t.Fatal("a conflicting file was overwritten")
	}
}

func TestExportWithFilesBareLinksTheManagedFolderCopy(t *testing.T) {
	f := newExportFilesFixture(t)
	folder := filepath.Join(t.TempDir(), "library")
	f.system.App.ManagedFilingFolder = folder
	filed, _ := f.job("filed", "10.5555/filed", "%PDF-1.4 filed", "pass")
	changed, _ := f.job("changed", "10.5555/changed", "%PDF-1.4 changed", "pass")
	unfiled, _ := f.job("unfiled", "10.5555/unfiled", "%PDF-1.4 unfiled", "pass")
	receipts := map[string]string{}
	for _, id := range []string{filed, changed} {
		receipt, err := f.system.App.RetryManagedJob(context.Background(), id, "")
		if err != nil || receipt.State != "filed" {
			t.Fatalf("filing %s = %+v, %v", id, receipt, err)
		}
		receipts[id] = receipt.ReceiptPath
	}
	if err := os.Remove(receipts[changed]); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := f.run("job", filed, changed, unfiled, "--with-files", "--format", "bibtex")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "file = {") != 1 || runtime.GOOS != "windows" && !strings.Contains(out, "file = {:"+receipts[filed]+":application/pdf}") {
		t.Fatalf("stdout = %q, want only the filed copy linked", out)
	}
	for _, want := range []string{"linked a PDF to 1 of 3", "1 " + fileNotFiled, "1 " + fileFiledCopyUnusable, "--with-files=<dir>"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr = %q, want %q", errOut, want)
		}
	}
}

func TestExportWithFilesTakesThePDFFromACollapsedDuplicate(t *testing.T) {
	f := newExportFilesFixture(t)
	failed, _ := f.job("failed", "10.5555/same", "", "")
	ready, sha := f.job("ready", "10.5555/same", "%PDF-1.4 same", "pass")
	dir := t.TempDir()
	pdfs := filepath.Join(dir, "pdfs")
	result := f.runJSON("job", failed, ready, "--with-files="+pdfs, "-o", filepath.Join(dir, "refs.ris"))
	if result.Records != 1 || result.DuplicatesCollapsed != 1 || result.Files.Attached != 1 {
		t.Fatalf("result = %+v files %+v", result, result.Files)
	}
	if mustRead(t, filepath.Join(pdfs, filing.Key(ready, pdfs, sha)+".pdf")) != "%PDF-1.4 same" {
		t.Fatal("copy does not hold the ready job's PDF")
	}
}

func TestExportWithFilesNeverBorrowsWithoutAWorkIdentifier(t *testing.T) {
	for name, pair := range map[string][2]work.Work{
		"title, first author and year": {
			{Title: "Editorial", Authors: []string{"A. Author", "B. First"}, Year: 2020},
			{Title: "Editorial", Authors: []string{"A. Author", "C. Second"}, Year: 2020},
		},
		"chapters of one volume": {
			{Title: "Chapter one", ISBN: "9783161484100"},
			{Title: "Chapter two", ISBN: "9783161484100"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newExportFilesFixture(t)
			kept, _ := f.jobFor("kept", pair[0], "", "")
			other, _ := f.jobFor("other", pair[1], "%PDF-1.4 other", "pass")
			dir := t.TempDir()
			ris := filepath.Join(dir, "refs.ris")
			result := f.runJSON("job", kept, other, "--with-files="+filepath.Join(dir, "pdfs"), "-o", ris)
			if result.Records != 1 || result.Files.Attached != 0 || len(result.Files.Missing) != 1 || result.Files.Missing[0].JobID != kept {
				t.Fatalf("result = %+v files %+v", result, result.Files)
			}
			if payload := mustRead(t, ris); strings.Contains(payload, "L1  - ") {
				t.Fatalf("RIS = %q, want no borrowed PDF", payload)
			}
		})
	}
}

func TestExportWithFilesKeepsADriveShapedDirectoryRelative(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a directory cannot be named C: on Windows")
	}
	f := newExportFilesFixture(t)
	id, sha := f.job("drive", "10.5555/drive", "%PDF-1.4 drive", "pass")
	dir := t.TempDir()
	pdfs, ris := filepath.Join(dir, "C:"), filepath.Join(dir, "refs.ris")
	f.runJSON("job", id, "--with-files="+pdfs, "-o", ris)
	want := "L1  - ./C:/" + filing.Key(id, pdfs, sha) + ".pdf\r\n"
	if payload := mustRead(t, ris); !strings.Contains(payload, want) {
		t.Fatalf("RIS = %q, want %q", payload, want)
	}
}

func TestExportBatchWithFilesReportsWorksWithoutAJob(t *testing.T) {
	f := newExportFilesFixture(t)
	id, _ := f.job("batch", "10.5555/batch", "%PDF-1.4 batch", "pass")
	f.report = &batch.Report{Works: []batch.ReportWork{
		{JobID: id, Work: protocol.WorkRequest{Title: "Held", Identifiers: &protocol.Identifiers{DOI: "10.5555/batch"}}},
		{Work: protocol.WorkRequest{Title: "Owned", Identifiers: &protocol.Identifiers{DOI: "10.5555/owned"}}},
	}}
	dir := t.TempDir()
	result := f.runJSON("batch", "batch_1", "--with-files="+filepath.Join(dir, "pdfs"), "-o", filepath.Join(dir, "refs.bib"))
	if result.Files.Attached != 1 || len(result.Files.Missing) != 1 || result.Files.Missing[0].Reason != fileNotAcquired || result.Files.Missing[0].JobID != "" {
		t.Fatalf("files = %+v", result.Files)
	}
}

func TestExportWithFilesRefusesUnusableCombinationsBeforeAnyWork(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "curated.ris")
	if err := os.WriteFile(existing, []byte("curated"), 0o600); err != nil {
		t.Fatal(err)
	}
	pdfs := filepath.Join(dir, "pdfs")
	paper := filepath.Join(dir, "paper.PDF")
	if err := os.WriteFile(paper, []byte("%PDF-1.4 paper"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"output is a PDF":           {[]string{"ledger", "--format", "ris", "-o", paper, "--force"}, "names a PDF"},
		"output is a linked PDF":    {[]string{"ledger", "--with-files", "--format", "ris", "-o", paper, "--force"}, "names a PDF"},
		"output is where copies go": {[]string{"ledger", "--with-files=" + pdfs, "--format", "ris", "-o", filepath.Join(pdfs, "copy.pdf"), "--force"}, "names a PDF"},
		"csl-json":                  {[]string{"ledger", "--with-files"}, "no attachment field"},
		"stdout":                    {[]string{"ledger", "--with-files=" + pdfs, "--format", "ris"}, "requires -o"},
		"existing output":           {[]string{"ledger", "--with-files=" + pdfs, "-o", existing}, "--force"},
		"space form":                {[]string{"job", "job-1", "--with-files", "./out", "--format", "ris"}, "--with-files=./out"},
		"space form, none":          {[]string{"ledger", "--with-files", "./out", "--format", "ris"}, "--with-files=./out"},
		"empty":                     {[]string{"ledger", "--with-files=", "--format", "ris"}, "directory is empty"},
		"unlinkable":                {[]string{"ledger", "--with-files=" + pdfs + "{", "-o", filepath.Join(dir, "new.bib")}, "unbalanced braces"},
		"other command":             {[]string{"watch", "1", "--with-files"}, "unknown flag"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _, _ any) error {
				t.Errorf("daemon method %s was called", method)
				return nil
			})
			root.SetArgs(append([]string{"export"}, tc.args...))
			if err := root.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("export %v = %v, want %q", tc.args, err, tc.want)
			}
		})
	}
	if _, err := os.Stat(pdfs); !os.IsNotExist(err) {
		t.Fatalf("directory stat = %v, want nothing created", err)
	}
	if mustRead(t, existing) != "curated" || mustRead(t, paper) != "%PDF-1.4 paper" {
		t.Fatal("an existing file was changed")
	}
}

func TestExportWithoutFilesReceiptIsUnchanged(t *testing.T) {
	f := newExportFilesFixture(t)
	f.job("plain", "10.5555/plain", "%PDF-1.4 plain", "pass")
	path := filepath.Join(t.TempDir(), "refs.ris")
	out, errOut, err := f.run("ledger", "-o", path, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, `"files"`) || errOut != "" || strings.Contains(mustRead(t, path), "L1  - ") {
		t.Fatalf("receipt %q, stderr %q; want no trace of --with-files", out, errOut)
	}
}
