// Copyright 2026 OrgMentem. Licensed under MIT.

package retraction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"papio/internal/config"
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
