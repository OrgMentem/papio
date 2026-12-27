// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

const spoolGUID = "f4eb28de-0c8f-44a1-bef1-e528a8f851fd"

func TestDownloadSpoolFollowsHolderAndPreservesOriginal(t *testing.T) {
	landing := filepath.Join(t.TempDir(), "papio")
	b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(c *config.Config) { c.Browser.AdoptionRoot = landing })
	id := park(t, jobs, "spooled-download", handoffWork())
	runSync(t, b, hello())
	const other = "sess-spooled-00000000000000000000000"
	spool := t.TempDir()
	if err := os.Chmod(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(spool, spoolGUID)
	writeFixturePDF(t, path)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b.HostHello(other, protocol.HostRelayedFeatures, spool, nil)
	runSyncAs(t, b, other, hello())
	if _, _, err := b.RequestDevReload(other); err == nil {
		t.Fatal("runtime reload would disable the launcher-managed extension")
	}
	if sessions, _, _ := b.Sessions(); sessions[0].ID != testSessionID || !sessions[0].Holder {
		t.Fatal("refused reload took over the regular browser")
	}
	complete := inFrame(t, protocol.MsgDownloadComplete, id, protocol.DownloadCompletePayload{
		DownloadID: 7, Filename: spoolGUID, SizeBytes: int64(len(body)),
	})
	// Neither a pending sender nor a holder without this spool may publish it.
	runSyncAs(t, b, other, complete)
	runSync(t, b, complete)
	if _, err := os.Stat(filepath.Join(landing, id, spoolGUID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spool reached the wrong session: %v", err)
	}
	if _, err := b.Sync(t.Context(), testSessionID, true, nil); err != nil {
		t.Fatal(err)
	}
	runSyncAs(t, b, other)
	runSyncAs(t, b, other, complete)
	row, err := jobs.Get(t.Context(), id)
	sum := sha256.Sum256(body)
	if err != nil || row.State != job.StateReady || row.ArtifactSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("adoption: row=%+v err=%v", row, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("browser's original changed: %v", err)
	}
}

func TestDevReloadRefusesProfileWithoutDownloadSpool(t *testing.T) {
	b, _, _, _ := newBridge(t)
	runSync(t, b, hello())
	const owner = "sess-owner-0000000000000000000000000"
	id := "work-2"
	b.HostHello(owner, protocol.HostRelayedFeatures, "", &id)
	runSyncAs(t, b, owner, hello())
	if _, _, err := b.RequestDevReload(owner); err == nil {
		t.Fatal("reload would disable the unpacked extension in the owner window")
	}
	if sessions, _, _ := b.Sessions(); len(sessions) != 2 || sessions[0].ID != testSessionID || !sessions[0].Holder {
		t.Fatal("refused reload took over the regular browser")
	}
}

func TestDownloadSpoolRejectsUnrelatedFiles(t *testing.T) {
	landing := filepath.Join(t.TempDir(), "papio")
	b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(c *config.Config) { c.Browser.AdoptionRoot = landing })
	id := park(t, jobs, "spool-refusals", handoffWork())
	spool := t.TempDir()
	if err := os.Chmod(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	d := pendingBrowserDownload{Spool: privateDownloadSpool(spool), Filename: spoolGUID, SizeBytes: 3}
	if d.Spool == nil {
		t.Fatal("private spool not recognized")
	}
	refused := func(d pendingBrowserDownload) {
		t.Helper()
		if err := b.landSpooledDownload(t.Context(), id, d); !errors.Is(err, errNativeSource) {
			t.Fatalf("accepted %+v: %v", d, err)
		}
	}
	other := filepath.Join(spool, "other.pdf")
	if err := os.WriteFile(other, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrong := d
	wrong.Filename = "other.pdf"
	refused(wrong)
	path := filepath.Join(spool, spoolGUID)
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	refused(d)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	wrong = d
	wrong.SizeBytes++
	refused(wrong)
	if err := os.Rename(spool, filepath.Join(t.TempDir(), "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("xyz"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(d)
	if _, err := os.Stat(filepath.Join(landing, id, spoolGUID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected publication: %v", err)
	}
}
