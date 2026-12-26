// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/mcpserver"
)

// followScript answers events.after_v1 from an in-memory log, failing the
// calls listed in fail, and ends the follower once the log is drained after
// the last scripted failure.
type followScript struct {
	t       *testing.T
	events  []api.EventRow
	starts  int
	fail    map[int]error
	calls   int
	cursors []int64
	params  api.EventsAfterParams
	stop    context.CancelFunc
}

func (s *followScript) call(_ context.Context, method string, params, result any) error {
	switch method {
	case "events.cursor_v1":
		s.starts++
		cursor := api.EventCursor{Seq: 2}
		if params.(map[string]bool)["latest"] {
			cursor.BatchID = "batch-original"
			if s.starts > 1 {
				cursor.BatchID = "batch-new"
			}
		}
		*result.(*api.EventCursor) = cursor
		return nil
	case "events.after_v1":
	default:
		s.t.Errorf("method = %q", method)
		return errors.New("unexpected method")
	}
	s.params = params.(api.EventsAfterParams)
	s.calls++
	s.cursors = append(s.cursors, s.params.AfterSeq)
	if err := s.fail[s.calls]; err != nil {
		return err
	}
	var page api.EventsAfterPage
	for _, event := range s.events {
		if event.Seq <= s.params.AfterSeq {
			continue
		}
		if len(page.Events) == 2 {
			page.Truncated = true
			break
		}
		page.Events = append(page.Events, event)
	}
	if len(page.Events) == 0 {
		s.stop()
	}
	*result.(*api.EventsAfterPage) = page
	return nil
}

func runFollow(t *testing.T, script *followScript, args ...string) (string, string, error) {
	t.Helper()
	previous := activityFollowInterval
	activityFollowInterval = time.Millisecond
	t.Cleanup(func() { activityFollowInterval = previous })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	script.t, script.stop = t, cancel
	if script.events == nil {
		for seq := int64(1); seq <= 7; seq++ {
			script.events = append(script.events, api.EventRow{Seq: seq, JobID: "job_1", At: "2026-01-01T00:00:00.000000000Z", Kind: "job.transition", DetailJSON: `{"from":"resolving","to":"ready"}`})
		}
	}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, script.call)
	root.SetArgs(append([]string{"activity", "--follow"}, args...))
	err := root.ExecuteContext(ctx)
	return out.String(), errOut.String(), err
}

func followedSeqs(t *testing.T, out string) []int64 {
	t.Helper()
	var seqs []int64
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var event mcpserver.Change
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("line %q is not one JSON event: %v", line, err)
		}
		seqs = append(seqs, event.Seq)
	}
	return seqs
}

// Each event is printed once although the daemon goes away twice between
// pages, in every way a stopping daemon can leave a call.
func TestActivityFollowPrintsEachEventOnceAcrossRestarts(t *testing.T) {
	script := &followScript{fail: map[int]error{
		2: ipc.Unreachable(errors.New("dial ipc daemon: refused")),
		3: ipc.ErrEmptyMessage,
		4: &ipc.RemoteError{Code: "internal", Message: "operation failed"},
		6: io.ErrUnexpectedEOF,
	}}
	out, errOut, err := runFollow(t, script, "--json", "--after-seq", "0")
	if err != nil {
		t.Fatal(err)
	}
	seqs := followedSeqs(t, out)
	if len(seqs) != 7 {
		t.Fatalf("seqs = %v, want 1..7 once each", seqs)
	}
	for i, seq := range seqs {
		if seq != int64(i+1) {
			t.Fatalf("seqs = %v, want 1..7 once each", seqs)
		}
	}
	if got := strings.Count(errOut, "waiting for it after event"); got != 2 {
		t.Fatalf("waiting notices = %d, want one per outage: %q", got, errOut)
	}
}

func TestActivityFollowStartsAtTheNewestEventByDefault(t *testing.T) {
	script := &followScript{}
	out, _, err := runFollow(t, script, "--job", "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if script.cursors[0] != 2 || script.params.JobID != "job_1" {
		t.Fatalf("first cursor = %d for job %q, want 2 for job_1", script.cursors[0], script.params.JobID)
	}
	if strings.Count(out, "\n") != 5 || !strings.Contains(out, "job_1  Moved to ready") {
		t.Fatalf("output = %q", out)
	}
}

func TestActivityFollowPinsLatestEvenWhenResuming(t *testing.T) {
	script := &followScript{}
	out, _, err := runFollow(t, script, "--batch", "latest", "--after-seq", "1", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if seqs := followedSeqs(t, out); len(seqs) != 6 || seqs[0] != 2 || script.starts != 1 || script.params.BatchID != "batch-original" {
		t.Fatalf("events %v after %d starts, final batch %q", seqs, script.starts, script.params.BatchID)
	}
}

func TestActivityFollowReportsErrorsItCannotOutwait(t *testing.T) {
	refused := &ipc.RemoteError{Code: "not_found", Message: "job \"x\" not found"}
	if _, _, err := runFollow(t, &followScript{fail: map[int]error{1: refused}}, "--job", "x"); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the daemon's refusal", err)
	}
	old := &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
	if _, _, err := runFollow(t, &followScript{fail: map[int]error{1: old}}); err == nil || !strings.Contains(err.Error(), "predates it") {
		t.Fatalf("err = %v, want the upgrade hint", err)
	}
	broken := map[int]error{}
	for i := 1; i <= activityFollowInternalRetries+1; i++ {
		broken[i] = &ipc.RemoteError{Code: "internal", Message: "operation failed"}
	}
	if _, _, err := runFollow(t, &followScript{fail: broken}); err == nil {
		t.Fatal("a daemon that keeps failing was followed forever")
	}
}

func TestActivityFollowFlagCombinations(t *testing.T) {
	for _, args := range [][]string{
		{"--after-seq", "3"},
		{"--batch", "latest"},
		{"--follow", "--after-seq", "-1"},
		{"--follow", "--limit", "5"},
		{"--follow", "--before-seq", "5"},
		{"--follow", "--batch", "latest", "--job", "job_1"},
		{"--follow", "--batch", ""},
	} {
		root := NewInProcessRoot(&bytes.Buffer{}, &bytes.Buffer{}, config.Config{}, func(context.Context, string, any, any) error {
			t.Errorf("%v reached the daemon", args)
			return errors.New("unexpected call")
		})
		root.SetArgs(append([]string{"activity"}, args...))
		var usage *usageError
		if err := root.ExecuteContext(context.Background()); !errors.As(err, &usage) {
			t.Errorf("%v: err = %v, want a usage error", args, err)
		}
	}
}
