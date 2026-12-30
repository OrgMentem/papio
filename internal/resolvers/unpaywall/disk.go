// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package unpaywall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

// Fixed slots bound the cache across sources and daemon launches without a
// shared index or a directory scan. A collision costs a miss, never a hit:
// the checksum covers the full source identity, DOI and stored bytes.
const (
	diskDir      = "unpaywall-v1"
	diskSlots    = 2048
	maxDiskBytes = 128 << 10
)

type diskCache struct {
	parent string
	scope  string
}

func newDiskCache(parent, endpoint, email string, limit int64) diskCache {
	if parent == "" || !publicURL(endpoint) {
		return diskCache{}
	}
	// The contact is a request parameter, not public metadata. Never put
	// it, the request URL or the raw DOI in a path.
	scope := sha256.Sum256([]byte(fmt.Sprintf("%q:%q:%d", endpoint, email, limit)))
	return diskCache{parent: parent, scope: string(scope[:])}
}

// Only the flight owner touches disk. No cache I/O holds the lookup lock,
// and a cache failure never substitutes stale data for a provider response.
func (r *Resolver) cachedFetch(ctx context.Context, doi string, prior *entry) (*entry, error) {
	if !prior.reusable() {
		prior = nil
	}
	dir := r.disk.open()
	if dir == nil {
		return r.fetch(ctx, doi, prior)
	}
	defer func() { _ = dir.Close() }()
	key := r.disk.scope + doi
	sum := sha256.Sum256([]byte(key))
	name := fmt.Sprintf("%04x", (int(sum[0])<<8|int(sum[1]))%diskSlots)
	info, _ := dir.Lstat(name)
	stored := loadEntry(dir, name, key, doi, info)
	if stored != nil && stored.fresh() {
		return stored, nil
	}
	e, err := r.fetch(ctx, doi, stored)
	if ctx.Err() == nil && (stored != nil || e.reusable()) {
		replacement := saveEntry(dir, name, key, info, e)
		if replacement != nil && stored != nil && e != nil && e.Record == stored.Record {
			// The conditional request described an older representation.
			if latest := loadEntry(dir, name, key, doi, replacement); latest != nil && latest.fresh() {
				return latest, nil
			}
		}
	}
	return e, err
}

func private(info os.FileInfo) bool {
	// Windows inherits the profile directory's ACL rather than Unix modes.
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0
}

func (d diskCache) open() *os.Root {
	if d.parent == "" {
		return nil
	}
	parent, err := os.OpenRoot(d.parent)
	if err != nil {
		return nil
	}
	defer func() { _ = parent.Close() }()
	if err := parent.Mkdir(diskDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil
	}
	info, err := parent.Lstat(diskDir)
	if err != nil || !info.IsDir() || !private(info) {
		return nil
	}
	dir, err := parent.OpenRoot(diskDir)
	if err != nil {
		return nil
	}
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(info, opened) {
		_ = dir.Close()
		return nil
	}
	return dir
}

func checksum(key string, body []byte) []byte {
	h := sha256.New()
	_, _ = io.WriteString(h, key)
	_, _ = h.Write(body)
	return h.Sum(nil)
}

func loadEntry(dir *os.Root, name, key, doi string, info os.FileInfo) *entry {
	if info == nil || !info.Mode().IsRegular() || !private(info) || info.Size() <= sha256.Size || info.Size() > maxDiskBytes {
		return nil
	}
	file, err := dir.Open(name)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		return nil
	}
	var e entry
	body := data[sha256.Size:]
	if !bytes.Equal(data[:sha256.Size], checksum(key, body)) || json.Unmarshal(body, &e) != nil {
		return nil
	}
	if e.Record != nil && !matchesDOI(*e.Record, doi) {
		return nil
	}
	if e.ETag != "" && (e.Record == nil || !validTag(e.ETag)) {
		return nil
	}
	ttl, ok := recordTTL(e.Record)
	if !ok || e.TTL < 0 || e.TTL > ttl {
		return nil
	}
	e.shareable = true
	if !e.reusable() {
		return nil
	}
	return &e
}

func saveEntry(dir *os.Root, name, key string, prior os.FileInfo, e *entry) os.FileInfo {
	// Reserve only this slot, only for publication. A late 304 must not
	// overwrite a replacement or resurrect a tag another resolver dropped.
	tmp := ".tmp-" + name
	file, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil
	}
	current, err := dir.Lstat(name)
	unchanged := (prior == nil && errors.Is(err, os.ErrNotExist)) ||
		(prior != nil && err == nil && os.SameFile(prior, current))
	written := unchanged && e.reusable() && writeEntry(file, key, e)
	if err := file.Close(); err == nil && written && dir.Rename(tmp, name) == nil {
		return nil
	}
	// A refusal, private response or oversized replacement invalidates
	// the old validator even when we cannot store the new record.
	if unchanged && prior != nil && prior.Mode().IsRegular() {
		_ = dir.Remove(name)
	}
	_ = dir.Remove(tmp)
	if !unchanged {
		return current
	}
	return nil
}

func writeEntry(file *os.File, key string, e *entry) bool {
	body, err := json.Marshal(e)
	if err != nil || len(body)+sha256.Size > maxDiskBytes {
		return false
	}
	if _, err := file.Write(checksum(key, body)); err != nil {
		return false
	}
	_, err = file.Write(body)
	return err == nil
}
