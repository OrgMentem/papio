// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package filing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyAcceptsOnlyTheExactRegularFile(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := Verify(ctx, f.source, f.sha); err != nil {
		t.Fatalf("Verify = %v", err)
	}
	link := filepath.Join(filepath.Dir(f.source), "link.pdf")
	if err := os.Symlink(f.source, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	other := filepath.Join(filepath.Dir(f.source), "other.pdf")
	if err := os.WriteFile(other, []byte("different"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, other, filepath.Join(filepath.Dir(f.source), "absent.pdf")} {
		if err := Verify(ctx, path, f.sha); !errors.Is(err, ErrDestinationConflict) {
			t.Errorf("Verify(%s) = %v, want ErrDestinationConflict", filepath.Base(path), err)
		}
	}
}
