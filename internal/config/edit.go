// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
)

// RevisionAbsent is the revision of a config file that does not exist.
const RevisionAbsent = "absent"

// PatchError reports a patch the caller must correct. Its message names keys
// and never quotes a stored secret.
type PatchError struct{ Err error }

func (e *PatchError) Error() string { return e.Err.Error() }
func (e *PatchError) Unwrap() error { return e.Err }

func patchErrorf(format string, args ...any) error {
	return &PatchError{Err: fmt.Errorf(format, args...)}
}

// ErrRewriteLosesValues means the file, or the patch, sets keys to a zero
// value that a rewritten file cannot express: the encoder omits them, so the
// next load would read the default instead (a rate of 0 would become paced).
type ErrRewriteLosesValues struct{ Fields []string }

func (e *ErrRewriteLosesValues) Error() string {
	return fmt.Sprintf("a rewritten config file cannot keep the empty or zero value of %s; edit config.toml directly, then run 'papio config reload'", strings.Join(e.Fields, ", "))
}

// zeroIsDefault lists keys for which 0 already means "use the default", so a
// rewrite that drops the 0 changes nothing.
var zeroIsDefault = map[string]bool{
	"actions.stale_after_seconds": true,
	"drive.max_opens_per_hour":    true,
	"drive.job_backoff_hours":     true,
	"drive.sign_in_wait_minutes":  true,
	"drive.settle_minutes":        true,
}

// Edit is one observed revision of a config file and its decoded content.
type Edit struct {
	snapshot Snapshot
	config   Config // as written: "~/" is not expanded
}

// OpenEdit reads the config file at path once and decodes those same bytes.
// path must be explicit: a process without a config file has none to edit.
func OpenEdit(path string) (*Edit, error) {
	if path == "" {
		return nil, errors.New("this process was not started from a configuration file")
	}
	snapshot, err := ReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	if !snapshot.exists {
		cfg := Default()
		cfg.Path = path
		return &Edit{snapshot: snapshot, config: cfg}, nil
	}
	data, err := os.ReadFile(snapshot.path)
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(data) != snapshot.digest {
		return nil, ErrConfigChanged
	}
	cfg, err := decodeConfig(data, path)
	if err != nil {
		return nil, err
	}
	return &Edit{snapshot: snapshot, config: cfg}, nil
}

// Exists reports whether the file existed when it was read.
func (e *Edit) Exists() bool { return e.snapshot.exists }

// Revision identifies the exact bytes that were read.
func (e *Edit) Revision() string {
	if !e.snapshot.exists {
		return RevisionAbsent
	}
	return "sha256:" + hex.EncodeToString(e.snapshot.digest[:])
}

// Config returns the decoded configuration, as Load would return it.
func (e *Edit) Config() Config { return e.config.clone().withExpandedPaths() }

// Proposal is a validated successor of one Edit that is not yet published.
type Proposal struct {
	edit *Edit
	next Config
	data []byte
}

// Propose applies a JSON merge patch (RFC 7396) whose members are the TOML
// tables and keys, and validates the result. null resets a key to its shipped
// default, or removes a named table. Nothing is written.
func (e *Edit) Propose(patch json.RawMessage) (*Proposal, error) {
	next := e.config.clone()
	if trimmed := bytes.TrimSpace(patch); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, patchErrorf("the patch must be a JSON object")
	}
	if err := patchValue(reflect.ValueOf(&next).Elem(), reflect.ValueOf(Default()), patch, "", ""); err != nil {
		return nil, err
	}
	if _, err := next.RequireAccessMode(); err != nil {
		return nil, &PatchError{Err: err}
	}
	if err := next.validate(); err != nil {
		return nil, &PatchError{Err: err}
	}
	data, err := toml.Marshal(next)
	if err != nil {
		return nil, patchErrorf("the patched configuration cannot be written as TOML")
	}
	reread, err := decodeConfig(data, next.Path)
	if err != nil {
		return nil, patchErrorf("the patched configuration cannot be read back")
	}
	lost := slices.DeleteFunc(ChangedFields(next, reread), func(path string) bool { return zeroIsDefault[path] })
	if len(lost) > 0 {
		return nil, &ErrRewriteLosesValues{Fields: lost}
	}
	return &Proposal{edit: e, next: next, data: data}, nil
}

// Config returns the proposed configuration, as Load would return it.
func (p *Proposal) Config() Config { return p.next.clone().withExpandedPaths() }

// Changed lists the paths the patch changes.
func (p *Proposal) Changed() []string { return ChangedFields(p.edit.config, p.next) }

// Publish writes the proposal through SaveIfUnchangedWithBackup and returns
// the new revision and the backup path. On ErrPublicationUncertain the new
// content is in place and both results are valid.
func (p *Proposal) Publish() (revision, backup string, err error) {
	backup, err = SaveIfUnchangedWithBackup(p.next, p.edit.snapshot.path, p.edit.snapshot)
	if err != nil && !errors.Is(err, ErrPublicationUncertain) {
		return "", "", err
	}
	digest := sha256.Sum256(p.data)
	return "sha256:" + hex.EncodeToString(digest[:]), backup, err
}

// patchValue applies one patch member to dst. def is the shipped default at
// the same place, or the zero Value when there is none.
func patchValue(dst, def reflect.Value, raw json.RawMessage, path, pattern string) error {
	if readOnlyFields[pattern] {
		return patchErrorf("%s cannot be changed while the daemon runs; stop the daemon and edit config.toml", path)
	}
	if isJSONNull(raw) {
		if def.IsValid() {
			dst.Set(def)
		} else {
			dst.SetZero()
		}
		return nil
	}
	if secretFields[pattern] {
		return patchErrorf("%s holds a literal credential and can only be cleared here; store the credential with 'papio config credentials set'", path)
	}
	switch dst.Kind() {
	case reflect.Pointer:
		fresh := reflect.New(dst.Type().Elem())
		if !dst.IsNil() {
			fresh.Elem().Set(dst.Elem())
		}
		if err := patchValue(fresh.Elem(), reflect.Value{}, raw, path, pattern); err != nil {
			return err
		}
		dst.Set(fresh)
		return nil
	case reflect.Struct:
		return patchStruct(dst, def, raw, path, pattern)
	case reflect.Map:
		return patchMap(dst, def, raw, path, pattern)
	case reflect.Slice:
		return patchSlice(dst, raw, path, pattern)
	default:
		if err := json.Unmarshal(raw, dst.Addr().Interface()); err != nil {
			return patchErrorf("%s must be a JSON value of type %s", path, fieldType(dst.Type()))
		}
		return nil
	}
}

func patchStruct(dst, def reflect.Value, raw json.RawMessage, path, pattern string) error {
	members, err := patchMembers(raw, path)
	if err != nil {
		return err
	}
	for i := range dst.NumField() {
		name := tomlName(dst.Type().Field(i))
		member, ok := members[name]
		if name == "" || !ok {
			continue
		}
		delete(members, name)
		fieldDef := reflect.Value{}
		if def.IsValid() {
			fieldDef = def.Field(i)
		}
		if err := patchValue(dst.Field(i), fieldDef, member, joinPath(path, name), joinPath(pattern, name)); err != nil {
			return err
		}
	}
	if len(members) > 0 {
		return patchErrorf("unknown configuration key %q", joinPath(path, slices.Sorted(maps.Keys(members))[0]))
	}
	return nil
}

func patchMap(dst, def reflect.Value, raw json.RawMessage, path, pattern string) error {
	members, err := patchMembers(raw, path)
	if err != nil {
		return err
	}
	if dst.IsNil() && len(members) > 0 {
		dst.Set(reflect.MakeMap(dst.Type()))
	}
	for _, name := range slices.Sorted(maps.Keys(members)) {
		key := reflect.ValueOf(name)
		current := dst.MapIndex(key)
		entryDef := reflect.Value{}
		if def.IsValid() {
			entryDef = def.MapIndex(key)
		}
		if isJSONNull(members[name]) && !entryDef.IsValid() {
			if !current.IsValid() {
				return patchErrorf("unknown configuration key %q", joinPath(path, name))
			}
			dst.SetMapIndex(key, reflect.Value{})
			continue
		}
		entry := reflect.New(dst.Type().Elem()).Elem()
		switch {
		case current.IsValid():
			entry.Set(current)
		case entryDef.IsValid():
			entry.Set(entryDef)
		}
		if err := patchValue(entry, entryDef, members[name], joinPath(path, name), joinPath(pattern, "*")); err != nil {
			return err
		}
		dst.SetMapIndex(key, entry)
	}
	return nil
}

// patchSlice replaces a list as a whole, as RFC 7396 defines.
func patchSlice(dst reflect.Value, raw json.RawMessage, path, pattern string) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return patchErrorf("%s must be a JSON array", path)
	}
	list := reflect.MakeSlice(dst.Type(), len(items), len(items))
	for i, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		if isJSONNull(item) {
			return patchErrorf("%s must not be null", itemPath)
		}
		if err := patchValue(list.Index(i), reflect.Value{}, item, itemPath, pattern+"[]"); err != nil {
			return err
		}
	}
	dst.Set(list)
	return nil
}

func patchMembers(raw json.RawMessage, path string) (map[string]json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		if path == "" {
			return nil, patchErrorf("the patch must be a JSON object")
		}
		return nil, patchErrorf("%s must be a JSON object", path)
	}
	return members, nil
}

func isJSONNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }
