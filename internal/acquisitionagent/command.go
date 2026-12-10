// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"papio/internal/hook"
)

// commandWaitDelay bounds the wait on stdout after the command exits or is
// killed, when a descendant still holds the pipe.
const commandWaitDelay = 2 * time.Second

// CommandConfig configures a local decision command.
type CommandConfig struct {
	// Argv is the program and its arguments; no shell is involved, and
	// Argv[0] must be an absolute path.
	Argv []string
	// Timeout is the per-decision ceiling; zero or less uses
	// DefaultRequestTimeout.
	Timeout time.Duration
}

// Command implements Backend by running one local process per decision. It
// writes {"instructions", "observation", "actions"} to the process's stdin
// and reads one answer object from its stdout. It holds no credential.
type Command struct {
	argv    []string
	timeout time.Duration
}

var _ Backend = (*Command)(nil)

// NewCommand checks the configuration and starts nothing.
func NewCommand(cfg CommandConfig) (*Command, error) {
	if len(cfg.Argv) == 0 || !filepath.IsAbs(cfg.Argv[0]) {
		return nil, errors.New("acquisitionagent: command backend needs an absolute program path")
	}
	for _, arg := range cfg.Argv {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("acquisitionagent: command arguments must not contain NUL")
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	return &Command{argv: slices.Clone(cfg.Argv), timeout: timeout}, nil
}

type commandRequest struct {
	Instructions string        `json:"instructions"`
	Observation  ObservationV2 `json:"observation"`
	Actions      []string      `json:"actions"`
}

// Decide runs the command once. A deadline or cancellation kills the
// command's whole process tree; so does output past 64 KiB. A non-zero exit
// or output that is not exactly one answer object is an unusable answer.
// Errors never quote the command's output.
func (c *Command) Decide(ctx context.Context, o ObservationV2) (DecisionV2, error) {
	if err := o.Validate(); err != nil {
		return DecisionV2{}, err
	}
	if c == nil || len(c.argv) == 0 {
		return DecisionV2{}, errors.New("acquisitionagent: command backend is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return DecisionV2{}, err
	}
	o = BoundObservation(o)
	p := NewPrompt(o)
	input, err := json.Marshal(commandRequest{Instructions: p.InstructionsWithAnswer(), Observation: o, Actions: p.Actions})
	if err != nil {
		return DecisionV2{}, errors.New("acquisitionagent: cannot encode command request")
	}
	// #nosec G204 -- argv is the operator's own [agent] command, validated
	// at config load (no shell, absolute program path).
	cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...)
	cmd.Env = childEnvironment(os.Environ())
	cmd.Stdin = bytes.NewReader(input)
	stdout := &cappedOutput{limit: maxResponseBytes, overflow: cancel}
	cmd.Stdout = stdout
	cmd.WaitDelay = commandWaitDelay
	runErr := hook.RunConfinedAndReap(cmd)
	// The run has returned, so the goroutine that wrote stdout is done.
	switch {
	case stdout.exceeded:
		return DecisionV2{}, errors.New("acquisitionagent: command output exceeds 64 KiB")
	case ctx.Err() != nil:
		return DecisionV2{}, ctx.Err()
	case runErr != nil:
		return DecisionV2{}, errors.New("acquisitionagent: command failed")
	}
	action, err := p.ParseAnswer(stdout.data)
	if err != nil {
		return DecisionV2{}, err
	}
	d := DecisionV2{Action: action, Model: "command"}
	if ValidateDecisionV2(o, d) != nil {
		return DecisionV2{}, errUnusableAnswer
	}
	return d, nil
}

// childEnvironment drops every PAPIO_ variable, which includes the legacy
// credential override; the daemon already removed every credential variable
// a reference binds before any backend exists.
func childEnvironment(environ []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		return strings.HasPrefix(strings.ToUpper(entry), "PAPIO_")
	})
}

var errOutputCap = errors.New("acquisitionagent: command output cap")

// cappedOutput collects stdout up to limit bytes. Passing the limit marks the
// output refused and cancels the run, which kills the process tree. os/exec
// writes to it from one goroutine and Wait returns only after that ends.
type cappedOutput struct {
	data     []byte
	limit    int
	exceeded bool
	overflow context.CancelFunc
}

func (c *cappedOutput) Write(p []byte) (int, error) {
	if c.exceeded {
		return 0, errOutputCap
	}
	if len(c.data)+len(p) > c.limit {
		c.exceeded = true
		c.overflow()
		return 0, errOutputCap
	}
	c.data = append(c.data, p...)
	return len(p), nil
}
