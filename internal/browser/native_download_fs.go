// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"papio/internal/config"
)

var errNativeSource = errors.New("native download source rejected")

// errNativeStageMismatch proves staged bytes are not the admitted bytes. Any
// other verification failure is transient and proves nothing.
var errNativeStageMismatch = errors.New("native stage does not match its admission")

// syncNativeDir flushes a pinned directory's entries to stable storage. It is a
// variable only so tests can observe the publish ordering and fail the flush.
var syncNativeDir = syncNativeRootDir

const nativeBaselineLimit = 4096

// Private memory only: the persistent reservation survives losing this
// baseline, but can never reconstruct or reopen it to authorize a retry.
type nativeDownloadRoot struct {
	source                               *os.Root
	landing                              *os.Root
	sourcePath, sourceAlias, landingPath string
	sourceInfo, landingInfo              os.FileInfo
	names                                map[string]bool
	identities                           []os.FileInfo
}

func (r *nativeDownloadRoot) close() {
	if r == nil {
		return
	}
	if r.source != nil {
		_ = r.source.Close()
	}
	if r.landing != nil {
		_ = r.landing.Close()
	}
}
func nativePathKey(s string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(s)
	}
	return s
}

func snapshotNativeDownloadRoot(ctx context.Context, cfg config.Config) (_ *nativeDownloadRoot, err error) {
	landing := filepath.Clean(cfg.EffectiveAdoptionRoot())
	if !filepath.IsAbs(landing) || !config.BrowserSteerableAdoptionRoot(landing) {
		return nil, errNativeSource
	}
	source := filepath.Dir(landing)
	home, _ := os.UserHomeDir()
	if source == filepath.Dir(source) || nativePathKey(source) == nativePathKey(filepath.Clean(home)) || nativePathKey(source) == nativePathKey(filepath.Clean(cfg.DataDir)) {
		return nil, errNativeSource
	}
	resolved, err := filepath.EvalSymlinks(source) // configured root only, never browser-supplied parents
	if err != nil {
		return nil, errNativeSource
	}
	if resolved == filepath.Dir(resolved) || nativePathKey(resolved) == nativePathKey(filepath.Clean(home)) || nativePathKey(resolved) == nativePathKey(filepath.Clean(cfg.DataDir)) {
		return nil, errNativeSource
	}
	r := &nativeDownloadRoot{sourcePath: resolved, sourceAlias: source, landingPath: filepath.Join(resolved, config.AdoptionDirName), names: map[string]bool{}}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	r.source, err = os.OpenRoot(resolved)
	if err != nil {
		return nil, errNativeSource
	}
	r.sourceInfo, err = r.source.Stat(".")
	if err != nil {
		return nil, errNativeSource
	}
	landingInfo, err := r.source.Lstat(config.AdoptionDirName)
	if err != nil || !landingInfo.IsDir() || landingInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errNativeSource
	}
	r.landing, err = r.source.OpenRoot(config.AdoptionDirName)
	if err != nil {
		return nil, errNativeSource
	}
	r.landingInfo, err = r.landing.Stat(".")
	if err != nil || !os.SameFile(landingInfo, r.landingInfo) {
		return nil, errNativeSource
	}
	dir, err := r.source.Open(".")
	if err != nil {
		return nil, errNativeSource
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(nativeBaselineLimit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errNativeSource
	}
	if len(entries) > nativeBaselineLimit {
		return nil, errNativeSource
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.names[nativePathKey(e.Name())] = true
		info, eerr := r.source.Lstat(e.Name())
		if eerr != nil {
			return nil, errNativeSource
		}
		r.identities = append(r.identities, info)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return r, nil
}

func (r *nativeDownloadRoot) unchanged() bool {
	// Only configured paths are touched here; observed source parents never
	// become authority. Pinning plus identity checks reject root replacement.
	s, err := os.Stat(r.sourcePath)
	if err != nil || !os.SameFile(s, r.sourceInfo) {
		return false
	}
	l, err := r.source.Lstat(config.AdoptionDirName)
	return err == nil && l.Mode()&os.ModeSymlink == 0 && os.SameFile(l, r.landingInfo)
}

type nativeStagedFile struct {
	name, digest string
	size         int64
}

func (r *nativeDownloadRoot) stage(ctx context.Context, observed, reservation string, size, maxBytes int64) (_ nativeStagedFile, err error) {
	if !filepath.IsAbs(observed) || filepath.Clean(observed) != observed || size < 1 || size > maxBytes || !r.unchanged() {
		return nativeStagedFile{}, errNativeSource
	}
	parent := nativePathKey(filepath.Dir(observed))
	if parent != nativePathKey(r.sourcePath) && parent != nativePathKey(r.sourceAlias) {
		return nativeStagedFile{}, errNativeSource
	}
	name := filepath.Base(observed)
	if !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\:") || strings.TrimRight(name, ". ") != name || r.names[nativePathKey(name)] {
		return nativeStagedFile{}, errNativeSource
	}
	for _, suffix := range []string{".part", ".crdownload", ".download"} {
		if strings.HasSuffix(strings.ToLower(name), suffix) {
			return nativeStagedFile{}, errNativeSource
		}
	}
	if _, err := r.source.Lstat(name + ".part"); !errors.Is(err, os.ErrNotExist) {
		return nativeStagedFile{}, errNativeSource
	}
	before, err := r.source.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() != size {
		return nativeStagedFile{}, errNativeSource
	}
	for _, old := range r.identities {
		if os.SameFile(old, before) {
			return nativeStagedFile{}, errNativeSource
		}
	}
	in, err := r.source.Open(name)
	if err != nil {
		return nativeStagedFile{}, errNativeSource
	}
	defer func() { _ = in.Close() }()
	opened, err := in.Stat()
	if err != nil || !sameAdoptionFile(before, opened) || !nativeSingleLink(in, opened) {
		return nativeStagedFile{}, errNativeSource
	}
	if ctx.Err() != nil {
		return nativeStagedFile{}, ctx.Err()
	}
	stageName := nativeStagePrefix + reservation + nativeStageSuffix
	out, err := r.landing.OpenFile(stageName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nativeStagedFile{}, errNativeSource
	}
	defer func() {
		_ = out.Close()
		if err != nil {
			_ = r.landing.Remove(stageName)
		}
	}()
	h := sha256.New()
	buffer := make([]byte, 64*1024)
	var n int64
	for {
		if ctx.Err() != nil {
			return nativeStagedFile{}, ctx.Err()
		}
		read, rerr := in.Read(buffer)
		if read > 0 {
			n += int64(read)
			if n > size || n > maxBytes {
				return nativeStagedFile{}, errNativeSource
			}
			if _, werr := out.Write(buffer[:read]); werr != nil {
				return nativeStagedFile{}, errNativeSource
			}
			_, _ = h.Write(buffer[:read])
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nativeStagedFile{}, errNativeSource
		}
	}
	if err := out.Sync(); err != nil {
		return nativeStagedFile{}, errNativeSource
	}
	after, err := in.Stat()
	if err != nil || n != size || !sameAdoptionFile(before, after) || !nativeSingleLink(in, after) {
		return nativeStagedFile{}, errNativeSource
	}
	current, err := r.source.Lstat(name)
	if err != nil || !sameAdoptionFile(before, current) || !r.unchanged() {
		return nativeStagedFile{}, errNativeSource
	}
	if ctx.Err() != nil {
		return nativeStagedFile{}, ctx.Err()
	}
	if err := out.Close(); err != nil {
		return nativeStagedFile{}, errNativeSource
	}
	return nativeStagedFile{name: stageName, digest: hex.EncodeToString(h.Sum(nil)), size: n}, nil
}

func (r *nativeDownloadRoot) publish(ctx context.Context, jobID, filename string, staged nativeStagedFile) error {
	in, err := r.landing.Open(staged.name)
	if err != nil {
		return errNativeSource
	}
	defer func() { _ = in.Close() }()
	h := sha256.New()
	return r.publishFrom(ctx, jobID, filename, staged.size, io.TeeReader(in, h), func() bool {
		return hex.EncodeToString(h.Sum(nil)) == staged.digest
	})
}

// publishFrom makes the finished name visible only after the source-specific
// check succeeds. Both native staging and private browser spools use this path.
func (r *nativeDownloadRoot) publishFrom(ctx context.Context, jobID, filename string, size int64, in io.Reader, verified func() bool) error {
	if !r.unchanged() || !filepath.IsLocal(jobID) || filepath.Base(jobID) != jobID {
		return errNativeSource
	}
	if err := r.landing.Mkdir(jobID, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return errNativeSource
	}
	info, err := r.landing.Lstat(jobID)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errNativeSource
	}
	jobRoot, err := r.landing.OpenRoot(jobID)
	if err != nil {
		return errNativeSource
	}
	defer func() { _ = jobRoot.Close() }()
	pinned, err := jobRoot.Stat(".")
	if err != nil || !os.SameFile(info, pinned) {
		return errNativeSource
	}
	// The job directory's own entry in the landing directory must be durable
	// before a file inside it is: a flushed file in a lost directory is lost.
	if err := syncNativeDir(r.landing); err != nil {
		return errNativeSource
	}
	// A pinned job directory prevents an ancestor swap from redirecting
	// publication into another job. Partial copy blocks the ordinary sweep.
	part := filename + ".part"
	out, err := jobRoot.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errNativeSource
	}
	defer func() { _ = out.Close(); _ = jobRoot.Remove(part) }()
	buffer := make([]byte, 64*1024)
	var total int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, readErr := in.Read(buffer)
		if n > 0 {
			total += int64(n)
			if total > size {
				return errNativeSource
			}
			if _, err := out.Write(buffer[:n]); err != nil {
				return errNativeSource
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return errNativeSource
		}
	}
	if total != size || !verified() {
		return errNativeSource
	}
	if err := out.Sync(); err != nil {
		return errNativeSource
	}
	if err := out.Close(); err != nil {
		return errNativeSource
	}
	current, err := r.landing.Lstat(jobID)
	if err != nil || !os.SameFile(info, current) || !r.unchanged() {
		return errNativeSource
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Link is exclusive; Rename would overwrite an existing name on Unix.
	if err := jobRoot.Link(part, filename); err != nil {
		return errNativeSource
	}
	// The partial name goes before the flush, not after: scanAdoptionDir
	// treats any .part as a browser still writing and defers the whole
	// directory, so a crash that kept both names would block adoption of the
	// finished file. One flush then makes the link and the removal durable
	// together. The deferred Remove above stays for the paths that fail earlier.
	//
	// The link is a directory entry; syncing only the copy's data leaves the
	// name itself volatile. Admission and the ingest that follows this return
	// are durable records of bytes that must still be there after power loss,
	// so the entry is flushed before publication counts as done. A failure
	// here withdraws the name: nothing may rely on a link that was never made
	// durable, and a retry from the retained staging must be able to link anew.
	if err := jobRoot.Remove(part); err != nil {
		_ = jobRoot.Remove(filename)
		return errNativeSource
	}
	if err := syncNativeDir(jobRoot); err != nil {
		_ = jobRoot.Remove(filename)
		return errNativeSource
	}
	return nil
}

// openNativeRecoveryRoot pins the configured landing directory for restart
// recovery. Unlike snapshotNativeDownloadRoot it records no source baseline:
// recovery publishes only digest-verified staging and never reads the source.
func openNativeRecoveryRoot(cfg config.Config) (_ *nativeDownloadRoot, err error) {
	landing := filepath.Clean(cfg.EffectiveAdoptionRoot())
	if !filepath.IsAbs(landing) || !config.BrowserSteerableAdoptionRoot(landing) {
		return nil, errNativeSource
	}
	source := filepath.Dir(landing)
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil || resolved == filepath.Dir(resolved) {
		return nil, errNativeSource
	}
	r := &nativeDownloadRoot{sourcePath: resolved, sourceAlias: source, landingPath: filepath.Join(resolved, config.AdoptionDirName), names: map[string]bool{}}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	if r.source, err = os.OpenRoot(resolved); err != nil {
		return nil, errNativeSource
	}
	if r.sourceInfo, err = r.source.Stat("."); err != nil {
		return nil, errNativeSource
	}
	landingInfo, err := r.source.Lstat(config.AdoptionDirName)
	if err != nil || !landingInfo.IsDir() || landingInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errNativeSource
	}
	if r.landing, err = r.source.OpenRoot(config.AdoptionDirName); err != nil {
		return nil, errNativeSource
	}
	if r.landingInfo, err = r.landing.Stat("."); err != nil || !os.SameFile(landingInfo, r.landingInfo) {
		return nil, errNativeSource
	}
	return r, nil
}

// verifyStage proves a root-level staging file holds exactly the admitted
// bytes: a regular file whose size and SHA256 equal the durable admission.
func (r *nativeDownloadRoot) verifyStage(ctx context.Context, name string, size int64, digest string) error {
	info, err := r.landing.Lstat(name)
	if err != nil {
		return errNativeSource
	}
	if !info.Mode().IsRegular() || info.Size() != size || size < 1 {
		return errNativeStageMismatch
	}
	in, err := r.landing.Open(name)
	if err != nil {
		return errNativeSource
	}
	defer func() { _ = in.Close() }()
	opened, err := in.Stat()
	if err != nil || !sameAdoptionFile(info, opened) {
		return errNativeSource
	}
	h := sha256.New()
	buffer := make([]byte, 64*1024)
	var total int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, readErr := in.Read(buffer)
		total += int64(n)
		if total > size {
			return errNativeStageMismatch
		}
		_, _ = h.Write(buffer[:n])
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return errNativeSource
		}
	}
	if total != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return errNativeStageMismatch
	}
	return nil
}
