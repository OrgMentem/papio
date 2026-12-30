// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"slices"

	"papio/internal/protocol"
)

const (
	// maxFileRequests bounds the person-driven file requests (a picked PDF, a
	// grab's ranking or pick) that are queued or running. One more is answered
	// at once with a structured refusal.
	maxFileRequests = 32
	// maxFileRequestsRunning bounds how many of those use a file at once.
	maxFileRequestsRunning = 4

	fileRequestsBusy = "papio is busy with other files; try again"

	// The wire's caps on one pdf_grab_suggest_response.
	maxGrabDocumentIdentifiers = 8
	maxGrabSuggestionEvidence  = 16
)

// fileReply is the correlated answer that one session is owed for a request
// that works on a file. Only its frame is built when it is sent, so its seq is
// that of the send.
type fileReply struct {
	msgType   string
	jobID     string // the envelope's job, empty for a request that has none
	requestID string
	payload   any // nil while the work runs
}

// answerWhenDone runs work as a file run (see startFileRun) and leaves its
// payload for Sync to send: with this reply when the work ends inside the
// grace, else on a later poll of the same session. A frame that repeats a
// request still owed its answer starts nothing. It returns false, having done
// nothing, when the bridge is closing. The caller holds b.mu.
func (b *Bridge) answerWhenDone(ctx context.Context, sessionID string, reply *fileReply, key string, work func(context.Context) any) bool {
	if b.fileReplyOwed(sessionID, reply.msgType, reply.requestID) {
		return true
	}
	if b.agentClosed {
		return false
	}
	// A session that vanished without a goodbye never collects its answers.
	for id := range b.fileReplies {
		if !b.knownSession(id) {
			delete(b.fileReplies, id)
		}
	}
	b.fileReplies[sessionID] = append(b.fileReplies[sessionID], reply)
	wait, stopWaiting := context.WithTimeout(ctx, b.adoptionGrace)
	defer stopWaiting()
	var payload any
	b.startFileRun(wait, key,
		func(ctx context.Context) { payload = work(ctx) },
		func(context.Context) { reply.payload = payload })
	return true
}

// answerFileRequest is answerWhenDone for the person-driven requests, whose
// number nothing else bounds. busy is the answer when no more can be taken.
func (b *Bridge) answerFileRequest(ctx context.Context, sessionID string, reply *fileReply, key string, busy any, work func(context.Context) any) ([]json.RawMessage, error) {
	if b.fileReplyOwed(sessionID, reply.msgType, reply.requestID) {
		return nil, nil
	}
	if !b.agentClosed && b.fileRequests < maxFileRequests {
		b.fileRequests++
		b.answerWhenDone(ctx, sessionID, reply, key, func(ctx context.Context) any {
			defer func() {
				b.mu.Lock()
				b.fileRequests--
				b.mu.Unlock()
			}()
			select {
			case b.fileSlots <- struct{}{}:
				defer func() { <-b.fileSlots }()
			case <-ctx.Done(): // work reports the shutdown in its own words
			}
			return work(ctx)
		})
		return nil, nil
	}
	frame, err := b.frame(reply.msgType, reply.jobID, busy)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) fileReplyOwed(sessionID, msgType, requestID string) bool {
	return slices.ContainsFunc(b.fileReplies[sessionID], func(r *fileReply) bool {
		return r.msgType == msgType && r.requestID == requestID
	})
}

// drainFileReplies returns the finished answers of this session, oldest first.
// used is the size of the frames already in the response. Together they stay within one
// maximal frame, which is all TestSyncResponseFitsResultCap allows for solicited
// replies; the next poll takes the rest. The caller holds b.mu.
func (b *Bridge) drainFileReplies(sessionID string, used int) ([]json.RawMessage, error) {
	var out []json.RawMessage
	var kept []*fileReply
	full := false
	for _, reply := range b.fileReplies[sessionID] {
		if reply.payload == nil || full {
			kept = append(kept, reply)
			continue
		}
		seq := b.seq
		frame, err := b.frame(reply.msgType, reply.jobID, reply.payload)
		if err != nil {
			return nil, err
		}
		if used+len(frame) > protocol.MaxBrowserMessageBytes && used > 0 {
			b.seq = seq // not sent
			full = true
			kept = append(kept, reply)
			continue
		}
		used += len(frame)
		out = append(out, frame)
	}
	if len(kept) == 0 {
		delete(b.fileReplies, sessionID)
	} else {
		b.fileReplies[sessionID] = kept
	}
	return out, nil
}
