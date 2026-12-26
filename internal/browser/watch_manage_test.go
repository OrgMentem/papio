// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"papio/internal/discovery"
	"papio/internal/protocol"
	"papio/internal/watch"
	"papio/internal/work"
	"papio/internal/zotio"
)

// watchFeed is a discovery source whose next answer a test controls. gate,
// when set, holds a run open until the test releases it or the run is
// cancelled.
type watchFeed struct {
	works   []discovery.DiscoveredWork
	err     error
	gate    chan struct{}
	entered chan struct{}
}

func (f *watchFeed) Search(ctx context.Context, _ discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	if f.entered != nil {
		close(f.entered)
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.works, f.err
}

type ownsNothing struct{}

func (ownsNothing) LookupWorks(_ context.Context, request zotio.LookupWorksRequest) (*zotio.LookupWorksResult, error) {
	result := &zotio.LookupWorksResult{}
	for range request.Works {
		result.Works = append(result.Works, zotio.WorkOwnership{Status: zotio.OwnershipNotOwned})
	}
	return result, nil
}

func watchBridge(t *testing.T, feed *watchFeed) *Bridge {
	t.Helper()
	b, _, _, data := newBridge(t)
	b.watchRunner.Discovery = feed
	b.watchRunner.Lookup = ownsNothing{}
	b.watchRunner.DataDir = data
	t.Cleanup(func() { b.CloseWatchRuns(5 * time.Second) })
	runSync(t, b, hello())
	return b
}

var watchRequestSerial int

func manageWatch(t *testing.T, b *Bridge, request protocol.WatchManageRequestPayload) *protocol.WatchManageResultPayload {
	t.Helper()
	watchRequestSerial++
	request.RequestID = fmt.Sprintf("watch-manage-%04d", watchRequestSerial)
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgWatchManageRequest, "", request))
	reply := firstOfType(msgs, protocol.MsgWatchManageResult)
	if reply == nil {
		t.Fatalf("%s produced no result: %v", request.Op, msgs)
	}
	result := reply.Payload.(*protocol.WatchManageResultPayload)
	if result.RequestID != request.RequestID {
		t.Fatalf("request id = %q, want %q", result.RequestID, request.RequestID)
	}
	return result
}

func wantOutcome(t *testing.T, result *protocol.WatchManageResultPayload, want string) {
	t.Helper()
	if result.Outcome != want {
		t.Fatalf("outcome = %q (%s), want %q", result.Outcome, result.Detail, want)
	}
}

func listWatches(t *testing.T, b *Bridge, after int64) *protocol.WatchListResponsePayload {
	t.Helper()
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgWatchListRequest, "",
		protocol.WatchListRequestPayload{RequestID: "watch-list-0001", AfterID: after}))
	reply := firstOfType(msgs, protocol.MsgWatchListResponse)
	if reply == nil {
		t.Fatalf("no watch list: %v", msgs)
	}
	return reply.Payload.(*protocol.WatchListResponsePayload)
}

func onlyWatch(t *testing.T, b *Bridge) protocol.WatchListItem {
	t.Helper()
	list := listWatches(t, b, 0)
	if len(list.Watches) != 1 {
		t.Fatalf("watches = %+v, want one", list.Watches)
	}
	return list.Watches[0]
}

// waitForWatchRun polls the list as the inbox does.
func waitForWatchRun(t *testing.T, b *Bridge) protocol.WatchListItem {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if item := onlyWatch(t, b); !item.Running {
			return item
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("watch run did not end")
	return protocol.WatchListItem{}
}

func alertWatch() protocol.WatchManageRequestPayload {
	return protocol.WatchManageRequestPayload{Op: protocol.WatchOpCreate, Create: &protocol.WatchCreateFields{
		Mode: "alert", Query: "appropriate reliance", CadenceHours: 24, PerRunCap: 5,
	}}
}

func feedPaper(doi string) discovery.DiscoveredWork {
	return discovery.DiscoveredWork{Work: work.Work{DOI: doi, Title: "Paper " + doi, Authors: []string{"A. Author"}, Year: 2026}}
}

// The whole life of a watch: create, receive a hit, edit without losing it,
// fail until disabled, recover, and delete only after confirmation.
func TestBrowserManagesAWatchThroughItsWholeLife(t *testing.T) {
	feed := &watchFeed{works: []discovery.DiscoveredWork{feedPaper("10.1000/hit")}}
	b := watchBridge(t, feed)

	if list := listWatches(t, b, 0); list.Total != 0 || len(list.Watches) != 0 || list.HasMore {
		t.Fatalf("empty list = %+v", list)
	}
	wantOutcome(t, manageWatch(t, b, alertWatch()), protocol.WatchOutcomeApplied)
	item := onlyWatch(t, b)
	if item.Mode != "alert" || !item.Enabled || item.NextRunAt == "" || item.LastRunAt != "" || item.PendingHits != 0 {
		t.Fatalf("new watch = %+v", item)
	}
	id := item.ID

	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "run", WatchID: id}), protocol.WatchOutcomeStarted)
	item = waitForWatchRun(t, b)
	if item.PendingHits != 1 || item.LastRunAt == "" || item.LastError != "" {
		t.Fatalf("after a run with one hit = %+v", item)
	}

	cadence := int64(168)
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{
		Op: "edit", WatchID: id, Edit: &protocol.WatchEditFields{CadenceHours: &cadence},
	}), protocol.WatchOutcomeApplied)
	edited := onlyWatch(t, b)
	if edited.CadenceHours != 168 || edited.PendingHits != 1 || edited.LastRunAt != item.LastRunAt || edited.Label != item.Label {
		t.Fatalf("edit lost history: before %+v, after %+v", item, edited)
	}
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "resume", WatchID: id}), protocol.WatchOutcomeNotDisabled)

	feed.err = errors.New("feed is down")
	for range watch.DisableAfterFailures {
		wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "run", WatchID: id}), protocol.WatchOutcomeStarted)
		item = waitForWatchRun(t, b)
	}
	if item.Enabled || item.Recovered || item.NextRunAt != "" || !strings.Contains(item.LastError, "feed is down") {
		t.Fatalf("failing watch = %+v, want disabled with its error", item)
	}
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "resume", WatchID: id}), protocol.WatchOutcomeRecoveryRequired)

	feed.err = nil
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "run", WatchID: id}), protocol.WatchOutcomeStarted)
	if item = waitForWatchRun(t, b); item.Enabled || !item.Recovered {
		t.Fatalf("after a successful run = %+v, want disabled but recovered", item)
	}
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "resume", WatchID: id}), protocol.WatchOutcomeApplied)
	if item = onlyWatch(t, b); !item.Enabled || item.NextRunAt == "" || item.PendingHits != 1 {
		t.Fatalf("resumed watch = %+v", item)
	}

	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "remove", WatchID: id}), protocol.WatchOutcomeDigestPending)
	if item = onlyWatch(t, b); item.PendingHits != 1 {
		t.Fatalf("refused removal changed the hits: %+v", item)
	}
	confirmed := protocol.WatchManageRequestPayload{Op: "remove", WatchID: id, DigestRevision: item.DigestRevision}
	if _, err := b.watchRunner.Store.RecordDigest(t.Context(), id, time.Now(), []watch.DigestEntry{{WorkKey: "10.1000/later", DOI: "10.1000/later", Title: "Later"}}); err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, manageWatch(t, b, confirmed), protocol.WatchOutcomeDigestPending)
	current := onlyWatch(t, b)
	if current.PendingHits != 2 || current.DigestRevision == confirmed.DigestRevision {
		t.Fatalf("stale confirmation lost a hit: %+v", current)
	}
	confirmed.DigestRevision = current.DigestRevision
	wantOutcome(t, manageWatch(t, b, confirmed), protocol.WatchOutcomeApplied)
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "remove", WatchID: id}), protocol.WatchOutcomeNotFound)
}

// Sync must keep answering while a run waits on its sources, and a second
// click must not queue a second run.
func TestBrowserWatchRunDoesNotBlockTheBridge(t *testing.T) {
	feed := &watchFeed{gate: make(chan struct{})}
	b := watchBridge(t, feed)
	wantOutcome(t, manageWatch(t, b, alertWatch()), protocol.WatchOutcomeApplied)
	id := onlyWatch(t, b).ID
	run := protocol.WatchManageRequestPayload{Op: "run", WatchID: id}
	wantOutcome(t, manageWatch(t, b, run), protocol.WatchOutcomeStarted)
	wantOutcome(t, manageWatch(t, b, run), protocol.WatchOutcomeAlreadyRunning)
	if !onlyWatch(t, b).Running {
		t.Fatal("list does not show the run in progress")
	}
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "remove", WatchID: id}), protocol.WatchOutcomeBusy)
	close(feed.gate)
	if item := waitForWatchRun(t, b); item.LastRunAt == "" {
		t.Fatalf("finished run left no record: %+v", item)
	}
}

func TestScheduledWatchRejectsOverlappingRunNow(t *testing.T) {
	feed := &watchFeed{gate: make(chan struct{}), entered: make(chan struct{})}
	b := watchBridge(t, feed)
	wantOutcome(t, manageWatch(t, b, alertWatch()), protocol.WatchOutcomeApplied)
	id := onlyWatch(t, b).ID
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- b.watchRunner.RunDue(ctx) }()
	select {
	case <-feed.entered:
	case err := <-finished:
		t.Fatalf("scheduled run never started: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("scheduled run did not reach the source")
	}
	if !onlyWatch(t, b).Running {
		t.Fatal("scheduled run missing from watch list")
	}
	wantOutcome(t, manageWatch(t, b, protocol.WatchManageRequestPayload{Op: "run", WatchID: id}), protocol.WatchOutcomeAlreadyRunning)
	close(feed.gate)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestCloseWatchRunsCancelsAndRefusesRuns(t *testing.T) {
	b := watchBridge(t, &watchFeed{gate: make(chan struct{})})
	wantOutcome(t, manageWatch(t, b, alertWatch()), protocol.WatchOutcomeApplied)
	run := protocol.WatchManageRequestPayload{Op: "run", WatchID: onlyWatch(t, b).ID}
	wantOutcome(t, manageWatch(t, b, run), protocol.WatchOutcomeStarted)
	began := time.Now()
	b.CloseWatchRuns(30 * time.Second)
	if time.Since(began) > 20*time.Second {
		t.Fatal("shutdown waited for a run that it should cancel")
	}
	wantOutcome(t, manageWatch(t, b, run), protocol.WatchOutcomeError)
}

func TestBrowserWatchRefusalsAreStructured(t *testing.T) {
	b := watchBridge(t, &watchFeed{})
	backwards := alertWatch()
	backwards.Create.YearFrom, backwards.Create.YearTo = 2026, 2020
	result := manageWatch(t, b, backwards)
	wantOutcome(t, result, protocol.WatchOutcomeInvalid)
	if strings.Contains(result.Detail, "--") {
		t.Fatalf("detail names a CLI flag: %q", result.Detail)
	}
	badSeed := alertWatch()
	badSeed.Create.Query, badSeed.Create.Cites = "", "not a doi"
	wantOutcome(t, manageWatch(t, b, badSeed), protocol.WatchOutcomeInvalid)
	cadence := int64(24)
	for _, request := range []protocol.WatchManageRequestPayload{
		{Op: "run", WatchID: 99}, {Op: "resume", WatchID: 99}, {Op: "remove", WatchID: 99},
		{Op: "edit", WatchID: 99, Edit: &protocol.WatchEditFields{CadenceHours: &cadence}},
	} {
		wantOutcome(t, manageWatch(t, b, request), protocol.WatchOutcomeNotFound)
	}
	b.watchRunner = nil
	wantOutcome(t, manageWatch(t, b, alertWatch()), protocol.WatchOutcomeError)
}

// A full page of the longest text must still fit one native message.
func TestWatchListPagesStayUnderTheFrameCap(t *testing.T) {
	b := watchBridge(t, &watchFeed{})
	ctx := context.Background()
	const total = protocol.MaxWatchListItems + 3
	tags := make([]string, protocol.MaxTags)
	for i := range tags {
		tags[i] = fmt.Sprintf("%02d", i) + strings.Repeat("<", protocol.MaxTagRunes-2)
	}
	for i := range total {
		created, err := b.watchRunner.Store.Create(ctx, watch.CreateInput{
			Mode: "alert", Query: fmt.Sprintf("%d", i) + strings.Repeat("<", 900), Label: strings.Repeat("&", 400),
			Collection: strings.Repeat(">", 400), CadenceHours: 24, PerRunCap: 1,
			Tags: tags,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.watchRunner.Store.S.DB().ExecContext(ctx, `UPDATE watches SET last_error = ? WHERE id = ?`,
			"\x1b[31m"+strings.Repeat("<", 900), created.ID); err != nil {
			t.Fatal(err)
		}
	}
	var after int64
	seen := map[int64]bool{}
	for page := 0; ; page++ {
		msgs, raw := runSync(t, b, inFrame(t, protocol.MsgWatchListRequest, "",
			protocol.WatchListRequestPayload{RequestID: "watch-pages-0001", AfterID: after}))
		var list *protocol.WatchListResponsePayload
		for i, msg := range msgs {
			if msg.Type == protocol.MsgWatchListResponse {
				list = msg.Payload.(*protocol.WatchListResponsePayload)
				if len(raw[i]) > protocol.MaxBrowserMessageBytes {
					t.Fatalf("page is %d bytes, cap %d", len(raw[i]), protocol.MaxBrowserMessageBytes)
				}
			}
		}
		if list == nil || list.Total != total || len(list.Watches) == 0 || page >= total {
			t.Fatalf("page %d = %+v", page, list)
		}
		for _, item := range list.Watches {
			if len(item.Tags) != len(tags) || !item.LabelShortened || !item.CollectionShortened {
				t.Fatalf("lost tags or shortened-field warning on watch %d", item.ID)
			}
			seen[item.ID] = true
			after = item.ID
			if strings.ContainsRune(item.LastError, '\x1b') {
				t.Fatal("terminal control reached the browser")
			}
		}
		if !list.HasMore {
			break
		}
	}
	if len(seen) != total {
		t.Fatalf("pages covered %d watches, want %d", len(seen), total)
	}
}

func TestWatchRunUnavailableRunnerListIsAnError(t *testing.T) {
	b := watchBridge(t, &watchFeed{})
	b.watchRunner = nil
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgWatchListRequest, "",
		protocol.WatchListRequestPayload{RequestID: "watch-list-0002"}))
	reply := firstOfType(msgs, protocol.MsgError)
	if reply == nil {
		t.Fatalf("list without a store = %v, want a correlated error", msgs)
	}
	if got := reply.Payload.(*protocol.ErrorPayload).Code; got != "watches_unavailable" {
		t.Fatalf("code = %q", got)
	}
}
