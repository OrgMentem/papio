// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package campaign owns staged bibliographies: their durable manifest, the
// bounded chunk submission shared by the CLI and the daemon, and the
// daemon-owned service that advances an approved campaign.
package campaign

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"papio/internal/batch"
	"papio/internal/bibparse"
	"papio/internal/protocol"
)

// Ceiling is the most source records one campaign holds. The load on the daemon
// is bounded by Window, not by this number.
const Ceiling = 5000

// manifestByteLimit holds a full import. A manifest stores each citation twice,
// indented, so it is larger than the 8 MiB input it came from.
const manifestByteLimit = 64 << 20

var errManifestTooLarge = fmt.Errorf("campaign manifest exceeds %d MiB", manifestByteLimit>>20)

// Window is the most unfinished works one campaign may have.
const Window = 50

// Chunk states. An inflight chunk may hold jobs whose receipts are not yet
// complete, so it is always finished before a pending one starts.
const (
	ChunkPending      = "pending"
	ChunkInflight     = "inflight"
	ChunkAcknowledged = "acknowledged"
)

var idPattern = regexp.MustCompile(`^campaign_[a-zA-Z0-9_-]{1,80}$`)

// ErrInvalidID marks an id that cannot name a campaign.
var ErrInvalidID = errors.New("invalid campaign id")

// ValidID reports whether id can name a campaign.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Path returns the manifest path of campaign id under dataDir.
func Path(dataDir, id string) (string, error) {
	if !ValidID(id) {
		return "", ErrInvalidID
	}
	return filepath.Join(dataDir, "campaigns", id+".json"), nil
}

// Record is one source record of the imported bibliography.
type Record struct {
	Ordinal   int             `json:"ordinal"`
	SourceKey string          `json:"source_key,omitempty"`
	Citation  bibparse.Record `json:"citation"`
	WorkIndex int             `json:"work_index"`
	Error     string          `json:"error,omitempty"`
}

// legacyCitation is the citation shape stored by manifests written
// before ISBN left bibparse.Record. The ISBN key is tolerated and dropped.
type legacyCitation struct {
	SourceKey string
	DOI       string
	PMID      string
	PMCID     string
	ArXiv     string
	Title     string
	Authors   []string
	Year      int
	ISBN      *string
}

// UnmarshalJSON decodes strictly, tolerating only the legacy citation ISBN key.
func (r *Record) UnmarshalJSON(data []byte) error {
	var raw struct {
		Ordinal   int            `json:"ordinal"`
		SourceKey string         `json:"source_key,omitempty"`
		Citation  legacyCitation `json:"citation"`
		WorkIndex int            `json:"work_index"`
		Error     string         `json:"error,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	c := raw.Citation
	*r = Record{
		Ordinal: raw.Ordinal, SourceKey: raw.SourceKey, WorkIndex: raw.WorkIndex, Error: raw.Error,
		Citation: bibparse.Record{SourceKey: c.SourceKey, DOI: c.DOI, PMID: c.PMID, PMCID: c.PMCID, ArXiv: c.ArXiv, Title: c.Title, Authors: c.Authors, Year: c.Year},
	}
	return nil
}

// Chunk is one consecutive slice of at most 50 works submitted as one batch.
type Chunk struct {
	Start       int    `json:"start"`
	End         int    `json:"end"`
	BatchID     string `json:"batch_id"`
	State       string `json:"state"`
	SubmittedBy string `json:"submitted_by,omitempty"`
}

// Manifest is the durable state of one campaign.
type Manifest struct {
	Version            int             `json:"version"`
	ID                 string          `json:"id"`
	CreatedAt          string          `json:"created_at"`
	SourceDigest       string          `json:"source_digest"`
	Format             bibparse.Format `json:"format"`
	Collection         string          `json:"collection,omitempty"`
	Tags               []string        `json:"tags,omitempty"`
	Resolver           string          `json:"resolver,omitempty"`
	LibraryFingerprint string          `json:"library_fingerprint"`
	ZotioExecutable    string          `json:"zotio_executable"`
	Paused             bool            `json:"paused"`
	// AutoAdvance is the recorded approval for the daemon to submit the
	// remaining chunks. It is absent unless the user started the campaign, so
	// a manifest without it keeps the shape earlier versions read.
	AutoAdvance *AutoAdvance           `json:"auto_advance,omitempty"`
	Records     []Record               `json:"records"`
	Works       []protocol.WorkRequest `json:"works"`
	Chunks      []Chunk                `json:"chunks"`
}

// AutoAdvance is the user's approval for unattended submission, plus the
// daemon's durable retry state for the chunk it could not finish.
type AutoAdvance struct {
	StartedAt     string `json:"started_at"`
	Failures      int    `json:"failures,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	NextAttemptAt string `json:"next_attempt_at,omitempty"`
}

// ClearFailure forgets the retry state, so the next pass may submit at once.
func (a *AutoAdvance) ClearFailure() {
	if a != nil {
		a.Failures, a.LastError, a.NextAttemptAt = 0, "", ""
	}
}

func (a *AutoAdvance) validate() error {
	if a == nil {
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, a.StartedAt); err != nil || a.Failures < 0 {
		return errors.New("invalid campaign auto-advance state")
	}
	if a.NextAttemptAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, a.NextAttemptAt); err != nil {
			return errors.New("invalid campaign auto-advance state")
		}
	}
	return nil
}

// Write replaces the stored manifest atomically. Hold the campaign lock.
func Write(dataDir string, manifest *Manifest) error {
	path, err := Path(dataDir, manifest.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	// Load applies the same limit, so a written manifest can always be read.
	if len(data) > manifestByteLimit {
		return errManifestTooLarge
	}
	file, err := os.CreateTemp(filepath.Dir(path), "campaign-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return batch.ReplaceFile(name, path)
}

// Load reads and strictly validates the manifest of campaign id at path.
func Load(path, id string) (*Manifest, error) {
	file, err := batch.OpenReplaced(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, manifestByteLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > manifestByteLimit {
		return nil, errManifestTooLarge
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("campaign has trailing data")
	}
	if manifest.Version != 1 || manifest.ID != id || len(manifest.Records) < 1 || len(manifest.Records) > Ceiling || len(manifest.Works) > Ceiling {
		return nil, errors.New("invalid campaign manifest")
	}
	if err := manifest.AutoAdvance.validate(); err != nil {
		return nil, err
	}
	created, err := time.Parse(time.RFC3339Nano, manifest.CreatedAt)
	if err != nil {
		return nil, err
	}
	if len(manifest.Chunks) != (len(manifest.Works)+49)/50 {
		return nil, errors.New("invalid campaign chunks")
	}
	for i, chunk := range manifest.Chunks {
		if chunk.Start != i*50 || chunk.End != min((i+1)*50, len(manifest.Works)) || chunk.BatchID != batch.ScopedID(manifest.Works[chunk.Start:chunk.End], created, manifest.ID) {
			return nil, errors.New("campaign chunk identity changed")
		}
		if chunk.State != "pending" && chunk.State != "inflight" && chunk.State != "acknowledged" {
			return nil, errors.New("invalid campaign chunk state")
		}
		if chunk.SubmittedBy != "" && (chunk.State != ChunkAcknowledged || (chunk.SubmittedBy != "manual" && chunk.SubmittedBy != "scheduler")) {
			return nil, errors.New("invalid campaign chunk submitter")
		}
	}
	for i, row := range manifest.Records {
		if row.Ordinal != i+1 || row.WorkIndex < -1 || row.WorkIndex >= len(manifest.Works) || (row.WorkIndex == -1 && row.Error == "") {
			return nil, errors.New("invalid campaign source mapping")
		}
	}
	for _, request := range manifest.Works {
		if err := request.Validate(); err != nil {
			return nil, err
		}
	}
	return &manifest, nil
}
