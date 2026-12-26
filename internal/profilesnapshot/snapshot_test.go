// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package profilesnapshot

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"papio/internal/artifact"
	"papio/internal/bundle"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/watch"
	"papio/internal/work"
)

const secret = "SECRET-do-not-copy"

type profile struct {
	db      *store.Store
	jobs    *job.Store
	arts    *artifact.Store
	dataDir string
	config  string
	jobID   string
	sha     string
	outDir  string
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(body), 0o600))
}

// newProfile builds a profile with one ready paper, a watch, a campaign, a
// delivery request, a cached Zotio plan, a paper awaiting review, and private
// files that must stay behind.
func newProfile(t *testing.T) *profile {
	t.Helper()
	ctx := context.Background()
	p := &profile{dataDir: storetest.DataDir(t), outDir: t.TempDir()}
	db, err := store.Open(ctx, p.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	p.db, p.jobs = db, &job.Store{S: db}
	p.arts, err = artifact.New(p.dataDir)
	must(t, err)

	p.jobID, err = p.jobs.CreateRequest(ctx, "wr_snapshot_001", work.Work{
		DOI: "10.1002/example", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	}, "", "", job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	must(t, err)
	_, err = p.jobs.InsertCandidates(ctx, p.jobID, []job.Candidate{{
		JobID: p.jobID, Source: "unpaywall", URLRedacted: "https://example.test/paper.pdf", URLKey: "k",
		LandingRedacted: "https://example.test/article", Version: "published", AccessBasis: "open_access",
		ReuseLicense: "cc-by-4.0", ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}})
	must(t, err)
	candidate, err := p.jobs.NextPendingCandidate(ctx, p.jobID)
	must(t, err)
	must(t, p.jobs.MarkCandidate(ctx, candidate.ID, "accepted"))
	quarantine, err := p.arts.QuarantineDir(p.jobID)
	must(t, err)
	body := "%PDF-1.4\nfixture\n%%EOF"
	temp := filepath.Join(quarantine, "fixture.tmp")
	write(t, temp, body)
	p.sha, _, err = artifact.HashFile(temp)
	must(t, err)
	path, _, err := p.arts.Promote(temp, p.sha)
	must(t, err)
	must(t, p.jobs.UpsertArtifact(ctx, job.Artifact{
		SHA256: p.sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, TextChars: 1200, IdentityResult: "pass", Path: path,
	}))
	for _, edge := range [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateValidating}} {
		must(t, p.jobs.Transition(ctx, p.jobID, edge[0], edge[1], nil))
	}
	must(t, p.jobs.Transition(ctx, p.jobID, job.StateValidating, job.StateReady, nil, job.WithCandidate(candidate.ID), job.WithArtifact(p.sha)))

	_, err = watch.NewStore(db).Create(ctx, watch.CreateInput{Label: "weekly", Query: "example", CadenceHours: 168, PerRunCap: 5})
	must(t, err)
	now := store.Now()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.DB().ExecContext(ctx, query, args...)
		must(t, err)
	}
	exec(`INSERT INTO delivery_requests (job_id, institution_profile, provider, request_class, work_identity, idempotency_key, state, created_at, updated_at)
		VALUES (?, 'default', 'illiad', 'digital_journal_article', 'w', 'delivery-1', 'pending', ?, ?)`, p.jobID, now, now)
	exec(`INSERT INTO exports (job_id, kind, idempotency_key, path, result_json, created_at) VALUES (?, 'zotio_plan', 'plan-1', ?, '{}', ?)`,
		p.jobID, filepath.Join(p.dataDir, "zotio", "plans", "p.json"), now)
	exec(`INSERT INTO exports (job_id, kind, idempotency_key, result_json, created_at) VALUES (?, 'zotio_apply', 'apply-1', '{"status":"ambiguous"}', ?)`, p.jobID, now)
	review := filepath.Join(p.dataDir, "quarantine", "job_review", "paper.pdf")
	write(t, review, "quarantined bytes")
	exec(`INSERT INTO human_actions (job_id, kind, status, created_at, quarantine_path, quarantine_sha256) VALUES (?, 'verify_identity', 'open', ?, ?, 'x')`, p.jobID, now, review)

	write(t, filepath.Join(p.dataDir, "campaigns", "campaign_1.json"), `{"id":"campaign_1"}`)
	write(t, filepath.Join(p.dataDir, "batches", "batch_1.json"), `{"id":"batch_1"}`)
	write(t, filepath.Join(p.dataDir, "captures", "example.test", "page.html"), "captured page")
	write(t, filepath.Join(p.dataDir, "daemon.log"), "log line")
	write(t, filepath.Join(p.dataDir, "update-cache.json"), "{}")
	write(t, filepath.Join(p.dataDir, "incident.key"), secret)
	write(t, filepath.Join(p.dataDir, "adoptions", "x.pdf"), "adopted")
	write(t, filepath.Join(p.dataDir, "artifacts", strings.Repeat("a", 64)+".pdf"), "a file no row knows")

	p.config = filepath.Join(t.TempDir(), "config.toml")
	cfg := config.Default()
	cfg.AccessMode, cfg.DataDir = config.ModeConservative, p.dataDir
	cfg.Notify.WebhookURL = "https://hooks.example.test/" + secret
	cfg.Hooks.OnReady = "notify --token " + secret
	cfg.Filing.Folder = filepath.Join(p.dataDir, "filed")
	cfg.Library.Sources = []config.LibrarySource{{Name: "refs", Kind: "file", Path: filepath.Join(p.outDir, "absent.bib"), Claim: "record_present"}}
	core := cfg.Sources[config.SourceCORE]
	core.APIKey = secret
	cfg.Sources[config.SourceCORE] = core
	alex := cfg.Sources[config.SourceOpenAlex]
	alex.CredentialRef = "keyring:" + strings.Repeat("0", 32)
	cfg.Sources[config.SourceOpenAlex] = alex
	must(t, config.Save(cfg, p.config))
	return p
}

func (p *profile) options(name string) CreateOptions {
	return CreateOptions{Store: p.db, Artifacts: p.arts, DataDir: p.dataDir, ConfigPath: p.config,
		Output: filepath.Join(p.outDir, name), PapioVersion: "test"}
}

func names(m *Manifest) string {
	var out []string
	for _, f := range m.Files {
		out = append(out, f.Path)
	}
	return strings.Join(out, "\n")
}

func readManifest(t *testing.T, path string) *Manifest {
	t.Helper()
	m, err := unpack(context.Background(), path, t.TempDir(), func(string) bool { return false })
	must(t, err)
	return m
}

func TestSnapshotUnderLoadRestoresAWorkingProfile(t *testing.T) {
	ctx := context.Background()
	p := newProfile(t)

	// Jobs and notification intents keep committing while the snapshot runs.
	stop := make(chan struct{})
	var writers sync.WaitGroup
	var writeErr error
	started := make(chan struct{})
	writers.Go(func() {
		ledger := notify.NewStoreLedger(p.db)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id, err := p.jobs.CreateRequest(ctx, fmt.Sprintf("wr_load_%04d", i), work.Work{DOI: fmt.Sprintf("10.1002/load.%d", i), Title: "Load"}, "", "",
				job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
			if err == nil {
				at := time.Now()
				_, err = ledger.Upsert(ctx, notify.Record{
					Intent: notify.Intent{EventKind: "request.outcome", Category: notify.CategoryRequestOutcome, AggregateKey: "job:" + id,
						Phase: notify.PhaseTerminal, WindowStart: at, HappenedAt: at, JobID: id, Message: "ready",
						Detail: notify.Event{Kind: "request.outcome", Count: 1, Message: "ready"}},
					FirstAt: at, LastAt: at, AvailableAt: at, Count: 1, DesktopState: "pending", WebhookState: "none",
				})
			}
			if err != nil {
				writeErr = err
				if i == 0 {
					close(started)
				}
				return
			}
			if i == 0 {
				close(started)
			}
		}
	})
	<-started
	summary, err := Create(ctx, p.options("live.papio-snapshot"))
	close(stop)
	writers.Wait()
	must(t, writeErr)
	must(t, err)
	if summary.Artifacts != 1 || summary.PendingFilesOmitted != 1 {
		t.Fatalf("summary = %+v", summary)
	}

	manifest := readManifest(t, summary.Path)
	for _, f := range manifest.Files {
		switch f.Path {
		case configName, databaseName, "data/artifacts/" + p.sha + ".pdf", "data/campaigns/campaign_1.json", "data/batches/batch_1.json":
		default:
			t.Errorf("snapshot holds %s", f.Path)
		}
	}
	raw, err := os.ReadFile(summary.Path)
	must(t, err)
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatal("snapshot holds secret material")
	}

	root := t.TempDir()
	dataDir, cfgPath := filepath.Join(root, "new", "data"), filepath.Join(root, "cfg", "config.toml")
	result, err := Restore(ctx, RestoreOptions{Snapshot: summary.Path, DataDir: dataDir, ConfigPath: cfgPath})
	must(t, err)
	if result.PendingFilesMissing != 1 || result.UnconfirmedImports != 1 || result.Artifacts != 1 {
		t.Fatalf("result = %+v", result)
	}
	if got := fmt.Sprint(result.RemovedSettings); got != "[{hooks.on_ready command} {notify.webhook secret} {sources.core secret}]" {
		t.Fatalf("removed settings = %s", got)
	}

	cfg, err := config.Load(cfgPath)
	must(t, err)
	if cfg.DataDir != dataDir || cfg.Filing.Folder != filepath.Join(dataDir, "filed") {
		t.Fatalf("paths not remapped: %q %q", cfg.DataDir, cfg.Filing.Folder)
	}
	if cfg.Sources[config.SourceOpenAlex].CredentialRef == "" {
		t.Fatal("credential reference lost")
	}
	missing := fmt.Sprint(result.MissingPaths)
	if !strings.Contains(missing, "library.sources.refs") || !strings.Contains(missing, "filing.folder") {
		t.Fatalf("missing paths = %s", missing)
	}

	db, err := store.Open(ctx, dataDir)
	must(t, err)
	defer db.Close()
	jobs := &job.Store{S: db}
	row, err := jobs.Get(ctx, p.jobID)
	must(t, err)
	if row.State != job.StateReady {
		t.Fatalf("job state = %s", row.State)
	}
	// Every job in the copy has the notification its writer committed next,
	// except at most the one the copy fell between.
	var jobCount, intentCount int
	must(t, db.DB().QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM jobs WHERE id <> ?), (SELECT COUNT(*) FROM notification_intents)`, p.jobID).Scan(&jobCount, &intentCount))
	if jobCount == 0 || jobCount-intentCount < 0 || jobCount-intentCount > 1 {
		t.Fatalf("copy is not one instant: %d jobs, %d intents", jobCount, intentCount)
	}
	watches, err := watch.NewStore(db).List(ctx)
	must(t, err)
	if len(watches) != 1 || watches[0].Label != "weekly" {
		t.Fatalf("watches = %+v", watches)
	}
	arts, err := artifact.New(dataDir)
	must(t, err)
	must(t, arts.Verify(p.sha))
	_, doc, err := (&bundle.Exporter{Jobs: jobs, Artifacts: arts, DataDir: dataDir}).Export(ctx, p.jobID, "")
	must(t, err)
	if doc.Artifact.SHA256 != p.sha {
		t.Fatalf("bundle = %+v", doc.Artifact)
	}
	var artifactPath, reviewPath, delivery string
	var plans int
	must(t, db.DB().QueryRowContext(ctx, `SELECT (SELECT path FROM artifacts WHERE sha256 = ?), (SELECT quarantine_path FROM human_actions),
		(SELECT state FROM delivery_requests), (SELECT COUNT(*) FROM exports WHERE kind = 'zotio_plan')`, p.sha).Scan(&artifactPath, &reviewPath, &delivery, &plans))
	if want, _ := arts.ArtifactPath(p.sha); artifactPath != want {
		t.Errorf("artifact path = %s, want %s", artifactPath, want)
	}
	if reviewPath != filepath.Join(dataDir, "quarantine", "job_review", "paper.pdf") || delivery != "pending" || plans != 0 {
		t.Errorf("review %s, delivery %s, plans %d", reviewPath, delivery, plans)
	}
	if got, err := os.ReadFile(filepath.Join(dataDir, "campaigns", "campaign_1.json")); err != nil || string(got) != `{"id":"campaign_1"}` {
		t.Errorf("campaign = %s, %v", got, err)
	}
}

func TestSnapshotIncludesPrivateFilesOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	p := newProfile(t)
	opts := p.options("full")
	opts.IncludeDiagnostics, opts.IncludeQuarantine, opts.IncludeCommands = true, true, true
	summary, err := Create(ctx, opts)
	must(t, err)
	got := names(readManifest(t, summary.Path))
	for _, want := range []string{"data/captures/example.test/page.html", "data/daemon.log", "data/quarantine/job_review/paper.pdf"} {
		if !strings.Contains(got, want) {
			t.Errorf("snapshot lacks %s", want)
		}
	}
	for _, never := range []string{"incident.key", "update-cache", "adoptions", strings.Repeat("a", 64)} {
		if strings.Contains(got, never) {
			t.Errorf("snapshot holds %s", never)
		}
	}
	dir := t.TempDir()
	result, err := Restore(ctx, RestoreOptions{Snapshot: summary.Path, DataDir: dir, ConfigPath: filepath.Join(t.TempDir(), "c.toml")})
	must(t, err)
	if result.PendingFilesMissing != 0 || summary.PendingFilesOmitted != 0 {
		t.Fatalf("pending files: missing %d, omitted %d", result.PendingFilesMissing, summary.PendingFilesOmitted)
	}
	cfg, err := config.Load(result.Config)
	must(t, err)
	if cfg.Hooks.OnReady == "" {
		t.Error("--include-commands dropped the hook")
	}
}

func TestSnapshotDamagedArtifact(t *testing.T) {
	ctx := context.Background()
	p := newProfile(t)
	path, err := p.arts.ArtifactPath(p.sha)
	must(t, err)
	must(t, os.Remove(path))
	opts := p.options("damaged")
	if _, err := Create(ctx, opts); !IsRefusal(err) || !strings.Contains(err.Error(), "--skip-damaged") {
		t.Fatalf("error = %v", err)
	}
	if left, _ := os.ReadDir(p.outDir); len(left) != 0 {
		t.Fatalf("a failed snapshot left %v", left)
	}
	opts.SkipDamaged = true
	summary, err := Create(ctx, opts)
	must(t, err)
	if summary.SkippedArtifacts != 1 || summary.Artifacts != 0 {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestSnapshotOutputIsNeverReplacedOrInsideTheProfile(t *testing.T) {
	p := newProfile(t)
	opts := p.options("taken")
	write(t, opts.Output, "mine")
	if _, err := Create(context.Background(), opts); !IsRefusal(err) {
		t.Fatalf("existing output: %v", err)
	}
	if got, _ := os.ReadFile(opts.Output); string(got) != "mine" {
		t.Fatalf("output replaced: %s", got)
	}
	opts.Output = filepath.Join(p.dataDir, "backup")
	if _, err := Create(context.Background(), opts); !IsRefusal(err) {
		t.Fatalf("output in data dir: %v", err)
	}
}

// rebuild copies the archive, passing each entry through edit. A nil body
// drops the entry; reseal makes the manifest agree with the edited bodies.
func rebuild(t *testing.T, from string, reseal bool, edit func(name string, body []byte) []byte, manifestEdit func(*Manifest)) string {
	t.Helper()
	in, err := os.Open(from)
	must(t, err)
	defer in.Close()
	type entry struct {
		name string
		body []byte
	}
	var entries []entry
	var manifest Manifest
	tr := tar.NewReader(in)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		must(t, err)
		body, err := io.ReadAll(tr)
		must(t, err)
		if h.Name == manifestName {
			must(t, json.Unmarshal(body, &manifest))
			continue
		}
		if body = edit(h.Name, body); body != nil {
			entries = append(entries, entry{h.Name, body})
		}
	}
	if reseal {
		manifest.Files = nil
		for _, e := range entries {
			sum := sha256.Sum256(e.body)
			manifest.Files = append(manifest.Files, File{e.name, int64(len(e.body)), hex.EncodeToString(sum[:])})
		}
	}
	if manifestEdit != nil {
		manifestEdit(&manifest)
	}
	encoded, err := json.Marshal(manifest)
	must(t, err)
	out := filepath.Join(t.TempDir(), "edited")
	f, err := os.Create(out)
	must(t, err)
	tw := tar.NewWriter(f)
	for _, e := range append([]entry{{manifestName, encoded}}, entries...) {
		must(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: int64(len(e.body)), Mode: 0o600}))
		_, err := tw.Write(e.body)
		must(t, err)
	}
	must(t, tw.Close())
	must(t, f.Close())
	return out
}

func TestRestoreRefusesBadSnapshotsBeforeTouchingTheDestination(t *testing.T) {
	ctx := context.Background()
	p := newProfile(t)
	summary, err := Create(ctx, p.options("good"))
	must(t, err)
	same := func(_ string, body []byte) []byte { return body }
	flip := func(suffix string) func(string, []byte) []byte {
		return func(name string, body []byte) []byte {
			if strings.HasSuffix(name, suffix) {
				body = bytes.Clone(body)
				body[len(body)/2] ^= 0xff
			}
			return body
		}
	}
	drop := func(suffix string) func(string, []byte) []byte {
		return func(name string, body []byte) []byte {
			if strings.HasSuffix(name, suffix) {
				return nil
			}
			return body
		}
	}
	truncated := filepath.Join(t.TempDir(), "truncated")
	raw, err := os.ReadFile(summary.Path)
	must(t, err)
	must(t, os.WriteFile(truncated, raw[:len(raw)/2], 0o600))
	garbage := filepath.Join(t.TempDir(), "garbage")
	must(t, os.WriteFile(garbage, []byte("not a snapshot"), 0o600))

	for name, tc := range map[string]struct{ path, want string }{
		"tampered pdf":      {rebuild(t, summary.Path, false, flip(".pdf"), nil), "does not match its digest"},
		"tampered database": {rebuild(t, summary.Path, false, flip("papio.db"), nil), "does not match its digest"},
		"missing entry":     {rebuild(t, summary.Path, false, drop(".pdf"), nil), "is missing"},
		"unlisted entry":    {rebuild(t, summary.Path, false, same, func(m *Manifest) { m.Files = m.Files[:len(m.Files)-1] }), "inventory does not list"},
		"missing reference": {rebuild(t, summary.Path, true, drop(".pdf"), nil), "does not hold"},
		"newer schema":      {rebuild(t, summary.Path, false, same, func(m *Manifest) { m.SchemaVersion = 9999 }), "newer than this papio supports"},
		"lying schema":      {rebuild(t, summary.Path, false, same, func(m *Manifest) { m.SchemaVersion = MinSchemaVersion - 1 }), "older than the format allows"},
		"newer format":      {rebuild(t, summary.Path, false, same, func(m *Manifest) { m.Format = "papio-profile-snapshot/2" }), "newer papio"},
		"path escape":       {rebuild(t, summary.Path, false, same, func(m *Manifest) { m.Files[0].Path = "data/captures/../../../x" }), "unexpected entry"},
		"literal secret": {rebuild(t, summary.Path, true, func(name string, body []byte) []byte {
			if name == configName {
				return []byte(strings.Replace(string(body), "webhook_url = ''", "webhook_url = 'https://hooks.example.test/x'", 1))
			}
			return body
		}, nil), "literal credential"},
		"truncated":      {truncated, "damaged"},
		"not a snapshot": {garbage, "not a papio snapshot"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			data := filepath.Join(root, "sub", "data")
			_, err := Restore(ctx, RestoreOptions{Snapshot: tc.path, DataDir: data, ConfigPath: filepath.Join(root, "config.toml")})
			if !IsRefusal(err) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if left, _ := os.ReadDir(root); len(left) != 0 {
				t.Fatalf("refused restore left %v", left)
			}
			if _, err := Verify(ctx, tc.path); err == nil {
				t.Fatal("verify accepted what restore refuses")
			}
		})
	}
}

func TestRestoreNeverReplacesAProfile(t *testing.T) {
	ctx := context.Background()
	p := newProfile(t)
	summary, err := Create(ctx, p.options("good"))
	must(t, err)
	root := t.TempDir()
	occupied := filepath.Join(root, "occupied")
	write(t, filepath.Join(occupied, "file"), "mine")
	fresh := filepath.Join(root, "config.toml")
	if _, err := Restore(ctx, RestoreOptions{Snapshot: summary.Path, DataDir: occupied, ConfigPath: fresh}); !IsRefusal(err) || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("occupied data dir: %v", err)
	}
	if _, err := Restore(ctx, RestoreOptions{Snapshot: summary.Path, DataDir: filepath.Join(root, "d"), ConfigPath: p.config}); !IsRefusal(err) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing config: %v", err)
	}
	// The config cannot be written: the data must not stay behind half-restored.
	blocked := filepath.Join(occupied, "file", "config.toml")
	if _, err := Restore(ctx, RestoreOptions{Snapshot: summary.Path, DataDir: filepath.Join(root, "d"), ConfigPath: blocked}); err == nil {
		t.Fatal("restore wrote a config below a file")
	}
	if _, err := os.Lstat(filepath.Join(root, "d")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed restore left a data directory: %v", err)
	}
}

func TestRelativeToAcceptsEitherPlatformsPaths(t *testing.T) {
	for _, tc := range []struct {
		file, dir, want string
		ok              bool
	}{
		{"/home/a/papio/quarantine/j/x.pdf", "/home/a/papio", "quarantine/j/x.pdf", true},
		{`C:\Users\a\papio\quarantine\j\x.pdf`, `C:\Users\a\papio`, "quarantine/j/x.pdf", true},
		{"/home/a/papio2/x", "/home/a/papio", "", false},
		{"/home/a/papio/../x", "/home/a/papio", "", false},
	} {
		if got, ok := relativeTo(tc.file, tc.dir); ok != tc.ok || ok && got != tc.want {
			t.Errorf("relativeTo(%q, %q) = %q, %v", tc.file, tc.dir, got, ok)
		}
	}
}

func TestSnapshotDoesNotFollowManifestDirectoryOutsideProfile(t *testing.T) {
	p := newProfile(t)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "private.json"), "private")
	dir := filepath.Join(p.dataDir, "campaigns")
	must(t, os.Rename(dir, dir+"-original"))
	if err := os.Symlink(outside, dir); err != nil {
		t.Skip(err)
	}
	if _, err := Create(context.Background(), p.options("external")); err == nil {
		t.Fatal("snapshot followed a directory outside the profile")
	}
}
