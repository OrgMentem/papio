// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package nativehost

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"papio/internal/protocol"
)

func TestPeerSkewRelayFaults(t *testing.T) {
	load := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "valid", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	hello := rawMsg(t, protocol.MsgHello, "hello_skew_01", "", 0, map[string]any{
		"extension_version": "0.16.0", "features": []string{"effect_permit_v1", "adapter_download_receipt_v1", "handoff_permission_yield_v1"},
	})
	yield := load("browser-job-accept-permission-yield.json")
	receipt := load("browser-download-complete-adapter-receipt.json")
	for _, transport := range []bool{false, true} {
		name := "old daemon rejects yield"
		if transport {
			name = "disconnect during receipt"
		}
		t.Run(name, func(t *testing.T) {
			var stdout bytes.Buffer
			frames := [][]byte{hello, yield, receipt}
			calls := 0
			syncer := &fakeSyncer{onSync: func(batch []json.RawMessage) ([]json.RawMessage, error) {
				if calls >= len(frames) || len(batch) != 1 || !bytes.Equal(batch[0], frames[calls]) {
					t.Fatalf("unexpected relay at %d: %s", calls, batch)
				}
				calls++
				if !transport && calls == 2 {
					return nil, applicationSyncFailure(errors.New("unknown field yield_offer_id"))
				}
				if transport && calls == 3 {
					return nil, transportSyncFailure(io.ErrUnexpectedEOF)
				}
				return nil, nil
			}}
			b := newBridge(syncer, nil, &stdout, io.Discard)
			for i, frame := range frames {
				err := b.handleInbound(t.Context(), frame)
				if (err != nil) != (transport && i == 2) {
					t.Fatalf("frame %d: %v", i, err)
				}
			}
			want := "daemon_unavailable"
			if !transport {
				want = "application_error"
				// The rejected operation still consumed its sequence number.
				if err := b.handleInbound(t.Context(), yield); err == nil {
					t.Fatal("accepted a stale retry after forwarding the receipt")
				}
			}
			if got := errorCode(t, readTestFrame(t, &stdout)); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			if !transport && errorCode(t, readTestFrame(t, &stdout)) != "seq_regression" {
				t.Fatal("missing stale retry error")
			}
			if calls != len(frames) || stdout.Len() != 0 {
				t.Fatalf("%d relay calls, %d unexpected output bytes", calls, stdout.Len())
			}
		})
	}
}
