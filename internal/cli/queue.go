// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"papio/internal/api"
	"papio/internal/job"
)

// printJobQueue adds the job's place in the queue to a text diagnosis.
func printJobQueue(opt *options, queue *job.QueueStatus) error {
	if queue == nil {
		return nil
	}
	line := string(queue.Class) + ", " + queue.Phase
	switch queue.Phase {
	case job.QueuePhaseWaiting:
		line += " " + formatQueueWait(queue.AgeSeconds)
	case job.QueuePhaseScheduled:
		line += " for " + queue.EnqueuedAt
	}
	_, err := fmt.Fprintf(opt.out, "queue\t%s\n", line)
	return err
}

func formatQueueWait(seconds int64) string {
	return (time.Duration(seconds) * time.Second).String()
}

// loadQueueSummary best-effort reads the queue counts for the status board. A
// daemon that predates jobs.queue_v1 leaves them out.
func loadQueueSummary(ctx context.Context, opt *options) []job.QueueClassSummary {
	var result api.QueueSummaryResult
	if err := opt.call(ctx, "jobs.queue_v1", map[string]string{}, &result); err != nil {
		return nil
	}
	return result.Classes
}

// renderQueueSummary prints one line when work waits for a worker, and nothing
// otherwise.
func renderQueueSummary(out io.Writer, classes []job.QueueClassSummary) error {
	var parts []string
	for _, class := range classes {
		if class.Waiting > 0 {
			parts = append(parts, fmt.Sprintf("%d %s (oldest %s)", class.Waiting, class.Class, formatQueueWait(class.OldestWaitSeconds)))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(out, "Queue: waiting for a worker — %s\n", strings.Join(parts, ", "))
	return err
}
