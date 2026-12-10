// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build !windows

package acquisitionagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// shellCommand runs script under /bin/sh with the given positional arguments.
func shellCommand(t *testing.T, timeout time.Duration, script string, args ...string) *Command {
	t.Helper()
	backend, err := NewCommand(CommandConfig{Argv: append([]string{"/bin/sh", "-c", script, "sh"}, args...), Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestCommandRequestOnStdin(t *testing.T) {
	dir := t.TempDir()
	stdin := filepath.Join(dir, "stdin.json")
	o := proseObservation()
	backend := shellCommand(t, 10*time.Second, `cat > "$1"; printf '%s\n' '{"action":"select:country:1"}'`, stdin)
	d, err := backend.Decide(context.Background(), o)
	if err != nil || !reflect.DeepEqual(d, DecisionV2{Action: BackendAction{Kind: ActionSelect, Control: "country", Option: new(1)}, Model: "command"}) {
		t.Fatalf("decision=%+v err=%v", d, err)
	}
	raw, err := os.ReadFile(stdin)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Instructions string        `json:"instructions"`
		Observation  ObservationV2 `json:"observation"`
		Actions      []string      `json:"actions"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	p := NewPrompt(o)
	if err := decoder.Decode(&request); err != nil || request.Instructions != p.InstructionsWithAnswer() ||
		!reflect.DeepEqual(request.Observation, o) || !reflect.DeepEqual(request.Actions, p.Actions) {
		t.Fatalf("stdin request: %v", err)
	}
}

func TestCommandEnvironmentHasNoPapioVariables(t *testing.T) {
	t.Setenv("PAPIO_TYPESAFE_API_KEY", "private-typesafe")
	t.Setenv("PAPIO_OPENAI_KEY", "private-openai")
	t.Setenv("papio_lowercase", "private-lowercase")
	t.Setenv("AAV2_VISIBLE", "visible")
	envFile := filepath.Join(t.TempDir(), "env")
	backend := shellCommand(t, 10*time.Second, `env > "$1"; echo '{"action":"wait"}'`, envFile)
	if _, err := backend.Decide(context.Background(), observationV2()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private-") || !strings.Contains(string(raw), "AAV2_VISIBLE=visible") {
		t.Fatalf("child environment: %s", raw)
	}
}

// processGone reports whether pid has exited within wait. A killed orphan is
// reaped by init, but a zombie awaiting that reap counts as gone.
func processGone(pid int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func readPIDs(t *testing.T, path string) []int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if raw, err := os.ReadFile(path); err == nil {
			if fields := strings.Fields(string(raw)); len(fields) == 2 {
				var pids []int
				for _, field := range fields {
					if pid, err := strconv.Atoi(field); err == nil && pid > 0 {
						pids = append(pids, pid)
					}
				}
				if len(pids) == 2 {
					return pids
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("pid file was not written")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A command that never exits, with a descendant that never exits either, is
// killed with its whole tree at the deadline and on cancellation.
func TestCommandNeverExitingIsKilled(t *testing.T) {
	const script = `sleep 1000 & echo "$$ $!" > "$1.tmp"; mv "$1.tmp" "$1"; wait`
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pids")
			timeout := 20 * time.Second
			if mode == "deadline" {
				timeout = 500 * time.Millisecond
			}
			backend := shellCommand(t, timeout, script, pidFile)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			start := time.Now()
			go func() { _, err := backend.Decide(ctx, observationV2()); result <- err }()
			pids := readPIDs(t, pidFile)
			want := context.DeadlineExceeded
			if mode == "cancel" {
				cancel()
				want = context.Canceled
			}
			select {
			case err := <-result:
				if !sameSentinel(err, want) {
					t.Fatalf("err=%v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("command was not stopped")
			}
			if elapsed := time.Since(start); elapsed > timeout+commandWaitDelay+5*time.Second {
				t.Fatalf("stopping took %s", elapsed)
			}
			for _, pid := range pids {
				if !processGone(pid, 5*time.Second) {
					t.Fatalf("process %d is still running", pid)
				}
			}
		})
	}
}

func TestCommandOutputCapAndFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		want   string
	}{
		"100 KiB output":    {`head -c 102400 /dev/zero | tr '\000' ' '`, "exceeds 64 KiB"},
		"endless output":    {`yes`, "exceeds 64 KiB"},
		"non-zero exit":     {`echo '{"action":"wait"}'; exit 3`, "command failed"},
		"unparsable":        {`echo wait`, errUnusableAnswer.Error()},
		"extra field":       {`echo '{"action":"wait","why":"x"}'`, errUnusableAnswer.Error()},
		"two answers":       {`echo '{"action":"wait"}'; echo '{"action":"back"}'`, errUnusableAnswer.Error()},
		"not offered":       {`echo '{"action":"click:off"}'`, errUnusableAnswer.Error()},
		"no output":         {`true`, errUnusableAnswer.Error()},
		"program missing":   {`exec /nonexistent/papio-agent`, "command failed"},
		"ignores stdin":     {`exec 0<&-; echo '{"action":"wait"}'`, ""},
		"answer at limit":   {`printf '{"action":"wait"}'; head -c 65519 /dev/zero | tr '\000' ' '`, ""},
		"answer past limit": {`printf '{"action":"wait"}'; head -c 65520 /dev/zero | tr '\000' ' '`, "exceeds 64 KiB"},
	} {
		t.Run(name, func(t *testing.T) {
			backend := shellCommand(t, 10*time.Second, tc.script)
			d, err := backend.Decide(context.Background(), observationV2())
			if tc.want == "" {
				if err != nil || d.Action.Kind != ActionWait {
					t.Fatalf("decision=%+v err=%v", d, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || d != (DecisionV2{}) {
				t.Fatalf("decision=%+v err=%v", d, err)
			}
		})
	}
}

// A command may answer without reading a request larger than a pipe buffer.
func TestCommandAnswersWithoutReadingLargeRequest(t *testing.T) {
	o := observationV2()
	o.Controls = nil
	for i := range MaxControlsV2 {
		o.Controls = append(o.Controls, ControlV2{ID: "b" + strconv.Itoa(i), Role: "button", Label: strings.Repeat("界", 240)})
	}
	backend := shellCommand(t, 10*time.Second, `exec 0<&-; echo '{"action":"click:b0"}'`)
	if d, err := backend.Decide(context.Background(), o); err != nil || d.Action.Control != "b0" {
		t.Fatalf("decision=%+v err=%v", d, err)
	}
}

func TestCommandConstructor(t *testing.T) {
	for name, argv := range map[string][]string{
		"empty":    nil,
		"relative": {"agent"},
		"home":     {"~/agent"},
		"NUL":      {"/bin/sh", "-c", "a\x00b"},
	} {
		if backend, err := NewCommand(CommandConfig{Argv: argv}); err == nil || backend != nil {
			t.Errorf("%s accepted", name)
		}
	}
	backend, err := NewCommand(CommandConfig{Argv: []string{"/bin/true"}})
	if err != nil || backend.timeout != DefaultRequestTimeout {
		t.Fatalf("backend=%+v err=%v", backend, err)
	}
	var zero Command
	if _, err := zero.Decide(context.Background(), observationV2()); err == nil {
		t.Fatal("unconfigured command accepted")
	}
}

// The command receives the bounded observation and only the actions of the
// controls it receives.
func TestCommandReceivesABoundedObservation(t *testing.T) {
	stdin := filepath.Join(t.TempDir(), "stdin.json")
	o := maxObservation()
	backend := shellCommand(t, 10*time.Second, `cat > "$1"; echo '{"action":"wait"}'`, stdin)
	if _, err := backend.Decide(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(stdin)
	if err != nil {
		t.Fatal(err)
	}
	var request commandRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	bounded := BoundObservation(o)
	if !reflect.DeepEqual(request.Observation, bounded) || !reflect.DeepEqual(request.Actions, NewPrompt(bounded).Actions) || encodedSize(request.Observation) > MaxObservationBytes {
		t.Fatalf("command received %d bytes of observation", encodedSize(request.Observation))
	}
}
