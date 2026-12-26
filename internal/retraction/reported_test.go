// Copyright 2026 OrgMentem. Licensed under MIT.

package retraction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/triage"
)

func reportedNatures(t *testing.T, s *Sentinel) []string {
	t.Helper()
	items, err := s.SnapshotItems(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, item := range items {
		if item.Kind != triage.KindRetraction {
			t.Fatalf("item kind = %s", item.Kind)
		}
		out = append(out, item.Retraction.DOI+" "+item.Retraction.Nature)
	}
	return out
}

func TestReportedNoticeReachesTheInboxAndDismissesOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	notifier := &recordingNotifier{}
	s := New(Options{Store: testStore(t), DataDir: t.TempDir(), Notifier: notifier, Now: func() time.Time { return now }})
	if err := s.RecordReportedNotices(ctx, "10.1234/Reported", "A synthetic article", []string{"retraction"}); err != nil {
		t.Fatal(err)
	}
	if got := reportedNatures(t, s); len(got) != 1 || got[0] != "10.1234/reported retraction" {
		t.Fatalf("inbox = %v, want the notice without any dataset sweep", got)
	}
	info, err := os.Stat(s.reportedPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("notice file = %v, %v; want 0600", info, err)
	}
	// A repeat report keeps the first-seen time and rewrites nothing.
	before, _ := os.ReadFile(s.reportedPath())
	now = now.Add(time.Hour)
	if err := s.RecordReportedNotices(ctx, "10.1234/reported", "Other", []string{"retraction"}); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(s.reportedPath()); string(after) != string(before) {
		t.Fatal("a repeated report rewrote the notice")
	}
	id := triage.RetractionIDPrefix + "10.1234/reported"
	if applied, err := s.AcknowledgeRetraction(ctx, id); err != nil || !applied {
		t.Fatalf("dismiss = %v, %v", applied, err)
	}
	if got := reportedNatures(t, s); len(got) != 0 {
		t.Fatalf("inbox after dismissal = %v", got)
	}
	if applied, err := s.AcknowledgeRetraction(ctx, id); err != nil || applied {
		t.Fatalf("repeat dismiss = %v, %v; want false without an error", applied, err)
	}
	if err := s.pruneAcks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := reportedNatures(t, s); len(got) != 0 {
		t.Fatalf("a dataset sweep revived a dismissed report: %v", got)
	}
	// Withdrawal.
	if err := s.RecordReportedNotices(ctx, "10.1234/reported", "", nil); err != nil {
		t.Fatal(err)
	}
	if notices, err := s.readReported(); err != nil || len(notices) != 0 {
		t.Fatalf("withdrawn notices = %v, %v", notices, err)
	}
	if err := s.RecordReportedNotices(ctx, "10.1234/reported", "", []string{"gossip"}); err == nil {
		t.Fatal("an unknown nature was accepted")
	}
	if len(notifier.events) != 0 {
		t.Fatal("a reported notice sent a notification; it belongs in the inbox only")
	}
}

func TestJournalAndArticleConcernsSurviveRestartIndependently(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	open := func() *Sentinel {
		db, err := store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		return NewReportedOnly(db, dir)
	}
	s := open()
	// A stale, broken dataset must not prevent reading or acknowledging
	// reports when Retraction Watch is disabled.
	if err := os.WriteFile(s.cachePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	const doi = "10.1234/paper"
	const id = triage.RetractionIDPrefix + doi
	natures := []string{"problematic_journal", "concern", "problematic_journal"}
	for _, want := range []string{"concern", "Problematic journal", ""} {
		if err := s.RecordReportedNotices(ctx, doi, "Article", natures); err != nil {
			t.Fatal(err)
		}
		if err := s.store.Close(); err != nil {
			t.Fatal(err)
		}
		s = open()
		items, err := s.SnapshotItems(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if len(items) != 0 {
				t.Fatalf("dismissal lost across restart: %+v", items)
			}
			break
		}
		if len(items) != 1 || items[0].Facts[0].Text != want || items[0].Retraction.Nature != "concern" {
			t.Fatalf("want %s, got %+v", want, items)
		}
		if want == "Problematic journal" && !strings.Contains(items[0].Title, "journal") {
			t.Fatalf("warning looks article-specific: %s", items[0].Title)
		}
		if applied, err := s.AcknowledgeRetraction(ctx, id); err != nil || !applied {
			t.Fatalf("dismiss %s: %v, %v", want, applied, err)
		}
	}
	defer s.store.Close()
	if err := s.RecordReportedNotices(ctx, doi, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReportedNotices(ctx, doi, "", []string{"problematic_journal"}); err != nil {
		t.Fatal(err)
	}
	if got := reportedNatures(t, s); len(got) != 1 {
		t.Fatalf("reissued notice missing: %v", got)
	}
}

func TestDismissedReportMatchesLaterDatasetButNotNewNoticeDOI(t *testing.T) {
	ctx := context.Background()
	db := testStore(t)
	const doi = "10.1234/original"
	addReadyDOI(t, db, doi, 1)
	dir := t.TempDir()
	s := NewReportedOnly(db, dir)
	if err := s.RecordReportedNotices(ctx, doi, "", []string{"retraction"}); err != nil {
		t.Fatal(err)
	}
	if applied, err := s.AcknowledgeRetraction(ctx, triage.RetractionIDPrefix+doi); err != nil || !applied {
		t.Fatalf("dismiss report: %v, %v", applied, err)
	}
	notice := "10.2000/first"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{title: "T", noticeDOI: notice, workDOI: doi, nature: "retraction"})
	}))
	defer server.Close()
	now := time.Now()
	notifier := &recordingNotifier{}
	s = New(Options{Store: db, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: dir, Notifier: notifier, Now: func() time.Time { return now }})
	if err := s.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := reportedNatures(t, s); len(got) != 0 || len(notifier.events) != 0 {
		t.Fatalf("duplicate reached inbox or notification: %v, %v", got, notifier.events)
	}
	now = now.Add(25 * time.Hour)
	notice = "10.2000/second"
	if err := s.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := s.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Retraction.NoticeDOI != notice {
		t.Fatalf("new notice missing: %+v, %v", items, err)
	}
}

func TestReportArrivesWhileAcknowledgedDatasetIsDisabled(t *testing.T) {
	ctx := context.Background()
	db := testStore(t)
	dir := t.TempDir()
	const doi = "10.1234/work"
	s := New(Options{Store: db, DataDir: dir})
	f := Finding{DOI: doi, Nature: NatureConcern, NoticeDOI: "10.2000/notice", NoticedAt: time.Now()}
	if err := s.writeCache(cache{Version: cacheVersion, CheckedAt: time.Now(), Notices: map[string]Finding{findingKey(f): f}}); err != nil {
		t.Fatal(err)
	}
	if applied, err := s.AcknowledgeRetraction(ctx, triage.RetractionIDPrefix+doi); err != nil || !applied {
		t.Fatalf("dismiss: %v, %v", applied, err)
	}
	if err := NewReportedOnly(db, dir).RecordReportedNotices(ctx, doi, "", []string{"concern", "problematic_journal"}); err != nil {
		t.Fatal(err)
	}
	items, err := s.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Facts[0].Text != "Problematic journal" {
		t.Fatalf("want independent journal warning, got %+v, %v", items, err)
	}
}

func TestReportedNoticeDoesNotDuplicateTheDataset(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/original", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{title: "T", noticeDOI: "10.2000/notice", workDOI: "10.1234/original", nature: "expression-of-concern"})
	}))
	defer server.Close()
	s := New(Options{Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true}, Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir()})
	if err := s.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReportedNotices(ctx, "10.1234/original", "", []string{"concern"}); err != nil {
		t.Fatal(err)
	}
	items, err := s.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Retraction.NoticeDOI != "10.2000/notice" {
		t.Fatalf("items = %+v, %v; want the dataset's own notice once", items, err)
	}
	// A more severe report replaces it in the inbox, and dismissing that shows
	// the dataset's notice again rather than hiding it.
	if err := s.RecordReportedNotices(ctx, "10.1234/original", "", []string{"retraction", "concern"}); err != nil {
		t.Fatal(err)
	}
	if got := reportedNatures(t, s); len(got) != 1 || got[0] != "10.1234/original retraction" {
		t.Fatalf("inbox = %v", got)
	}
	id := triage.RetractionIDPrefix + "10.1234/original"
	for _, want := range []int{1, 0} {
		if applied, err := s.AcknowledgeRetraction(ctx, id); err != nil || !applied {
			t.Fatalf("dismiss = %v, %v", applied, err)
		}
		if got := reportedNatures(t, s); len(got) != want {
			t.Fatalf("inbox = %v, want %d item(s)", got, want)
		}
	}
}
