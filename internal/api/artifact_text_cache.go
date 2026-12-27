// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/pdf"
)

// ValidArtifactSHA256 accepts only the canonical digest used in artifact URIs
// and filenames. Never use a job identifier or an arbitrary URI as a path.
func ValidArtifactSHA256(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for _, r := range sha {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Like bundle.Locate, always use the file the current store verifies. The
// artifacts.path column may still name a previous data directory. A cache hit
// is never evidence that the validated bytes are still available.
func verifiedTextPath(system *bootstrap.System, sha string) (string, bool) {
	if !ValidArtifactSHA256(sha) || system.Artifacts == nil {
		return "", false
	}
	path, err := system.Artifacts.ArtifactPath(sha)
	if err != nil {
		return "", false
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() {
		return "", false
	}
	info, err := os.Lstat(path)
	return path, err == nil && info.Mode().IsRegular() && system.Artifacts.Verify(sha) == nil
}

// Bump the directory version when extraction semantics or the file format
// change. Cache only the bounded response, never the converter's raw output.
const textCacheDir = "artifact-text-v1"

func cachedPageText(ctx context.Context, system *bootstrap.System, sha, path string, req pdf.PageTextRequest) (pdf.PageText, error) {
	cap := system.PDFCapability
	if !cap.Semantic() {
		return pdf.PageText{}, pdf.ErrToolUnavailable
	}
	req.FirstPage = max(1, req.FirstPage)
	if req.PagesTotal > 0 && (req.LastPage == 0 || req.LastPage > req.PagesTotal) {
		req.LastPage = req.PagesTotal
	}
	cache := openTextCache(system.Config.DataDir)
	if cache == nil {
		return pdf.ExtractPageText(ctx, path, cap, pdf.DefaultSemanticOptions(), req)
	}
	defer func() { _ = cache.Close() }()

	// Profiles can share a data directory. Reserve one slot for the whole
	// document and eight for ranges, so different page and byte requests
	// cannot multiply storage without bound. The checksum binds each result
	// to the complete key, not just the slot. Installing OCR invalidates a
	// native-only entry. A smaller response budget only clips the result.
	base := fmt.Sprintf("%x-%s", sha256.Sum256([]byte(system.Config.Path)), sha)
	key := fmt.Sprintf("%s:%d:%d:%d:%t", base, req.FirstPage, req.LastPage, req.PagesTotal, cap.OCR())
	slot := 0
	if req.FirstPage > 1 || req.LastPage != req.PagesTotal {
		slot = 1 + req.FirstPage%8
	}
	name := fmt.Sprintf("%s-%d", base, slot)
	if result, ok := loadTextCache(cache, name, key); ok {
		return result.LimitedTo(req.MaxBytes), nil
	}
	limit := req.MaxBytes
	req.MaxBytes = pdf.MaxTextBytes
	result, err := pdf.ExtractPageText(ctx, path, cap, pdf.DefaultSemanticOptions(), req)
	if err != nil {
		return pdf.PageText{}, err
	}
	if err := ctx.Err(); err != nil {
		return pdf.PageText{}, err
	}
	saveTextCache(cache, name, key, result)
	if limit > 0 && limit < len(result.Text) {
		result = result.LimitedTo(limit)
	}
	return result, nil
}

// A missing, unsafe or unwritable cache never prevents extraction. An os.Root
// keeps opens and atomic publication inside the private directory even if a
// link replaces a name between operations.
func openTextCache(dataDir string) *os.Root {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil
	}
	defer func() { _ = data.Close() }()
	if err := data.Mkdir(textCacheDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil
	}
	info, err := data.Lstat(textCacheDir)
	if err != nil || !info.IsDir() || !privateTextCacheMode(info) {
		return nil
	}
	dir, err := data.OpenRoot(textCacheDir)
	if err != nil {
		return nil
	}
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(info, opened) {
		_ = dir.Close()
		return nil
	}
	return dir
}

func privateTextCacheMode(info os.FileInfo) bool {
	// Windows uses the profile directory's inherited ACL, not Unix modes.
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0
}

func textCacheDigest(key string, body []byte) []byte {
	h := sha256.New()
	_, _ = io.WriteString(h, key)
	_, _ = h.Write(body)
	return h.Sum(nil)
}

func loadTextCache(dir *os.Root, name, key string) (pdf.PageText, bool) {
	var result pdf.PageText
	info, err := dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || !privateTextCacheMode(info) || info.Size() <= sha256.Size || info.Size() > ipc.MaxResultBytes {
		return result, false
	}
	file, err := dir.Open(name)
	if err != nil {
		return result, false
	}
	defer func() { _ = file.Close() }()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return result, false
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		return result, false
	}
	body := data[sha256.Size:]
	if !bytes.Equal(data[:sha256.Size], textCacheDigest(key, body)) || json.Unmarshal(body, &result) != nil || len(result.Text) > pdf.MaxTextBytes {
		return pdf.PageText{}, false
	}
	return result, true
}

func saveTextCache(dir *os.Root, name, key string, result pdf.PageText) {
	body, err := json.Marshal(result)
	if err != nil {
		return
	}
	tmp := ".tmp-" + rand.Text()
	file, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	if _, err = file.Write(textCacheDigest(key, body)); err == nil {
		_, err = file.Write(body)
	}
	if closeErr := file.Close(); err == nil && closeErr == nil && dir.Rename(tmp, name) == nil {
		return
	}
	_ = dir.Remove(tmp)
}
