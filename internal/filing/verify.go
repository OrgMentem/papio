// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package filing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
)

// Verify checks that path is a regular file, not a symbolic link, whose bytes
// hash to sha. A missing or different file is ErrDestinationConflict. It reads
// under the same stall bound as Stage, because a filed copy may sit on a
// destination that has stopped responding.
func Verify(ctx context.Context, path, sha string) error {
	_, err := run(ctx, func(ctx context.Context, w *watch) (struct{}, error) {
		return struct{}{}, verify(ctx, w, path, sha)
	}, nil)
	return err
}

func verify(ctx context.Context, w *watch, path, sha string) error {
	beforeIO("verify_filed")
	f, err := openRegular(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrArtifact) {
		return ErrDestinationConflict
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, &contextReader{ctx: ctx, reader: f, w: w}); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		return ErrDestinationConflict
	}
	return nil
}
