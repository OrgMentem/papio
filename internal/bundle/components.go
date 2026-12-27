// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bundle

import (
	"context"
	"errors"
	"fmt"
	"os"

	"papio/internal/artifact"
	"papio/internal/job"
	"papio/internal/protocol"
)

// ErrComponent marks an acquisition whose additional files cannot all be
// exported. The main PDF remains available through artifacts.locate.
var ErrComponent = errors.New("cannot verify all acquisition components")

// The first writer's artifacts.path may predate a data directory move. Hash
// the current store file and return exactly that path, never the stored column.
func (e *Exporter) verifiedArtifact(ctx context.Context, sha string) (*job.Artifact, error) {
	art, err := e.Jobs.GetArtifact(ctx, sha)
	if err != nil {
		return nil, err
	}
	if art == nil {
		return nil, fmt.Errorf("missing artifact %s", sha)
	}
	art.Path, err = e.Artifacts.ArtifactPath(sha)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(art.Path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("artifact %s is not a regular file", sha)
	}
	got, size, err := artifact.HashFile(art.Path)
	if err != nil {
		return nil, err
	}
	if got != sha || size != art.SizeBytes {
		return nil, fmt.Errorf("artifact %s is corrupt: content hash %s, size %d (expected %d)", sha, got, size, art.SizeBytes)
	}
	return art, nil
}

// componentFiles takes the job's inventory once, in receipt order. The
// acquisition edge supplies the role; the shared artifact supplies only file
// facts. Manual filing can give one digest more than one role.
func (e *Exporter) componentFiles(ctx context.Context, b *protocol.AcquisitionBundle, main *job.Artifact) ([]*job.Artifact, error) {
	edges, err := e.Jobs.Components(ctx, b.JobID)
	if err != nil {
		return nil, err
	}
	if len(edges) > 0 && edges[0].Role == job.ComponentMain {
		if edges[0].SHA256 != main.SHA256 {
			return nil, fmt.Errorf("%w: main artifact disagrees with job", ErrComponent)
		}
		edges = edges[1:]
	}
	if len(edges) == 0 {
		// Legacy jobs can predate the main edge. Do not change their document.
		return []*job.Artifact{main}, nil
	}
	b.SchemaVersion = protocol.AcquisitionBundleSchemaVersionV3
	b.Components = make([]protocol.BundleComponent, 1, len(edges)+1)
	b.Components[0] = component(job.ComponentMain, main)
	files := make([]*job.Artifact, 1, len(edges)+1)
	files[0] = main
	seen := map[string]*job.Artifact{main.SHA256: main}
	for _, edge := range edges {
		if edge.Role != job.ComponentSupplement && edge.Role != job.ComponentAppendix {
			return nil, fmt.Errorf("%w: unsupported role %q", ErrComponent, edge.Role)
		}
		art := seen[edge.SHA256]
		if art == nil {
			art, err = e.verifiedArtifact(ctx, edge.SHA256)
			if err != nil {
				return nil, fmt.Errorf("%w: %s %s: %w", ErrComponent, edge.Role, edge.SHA256, err)
			}
			seen[edge.SHA256] = art
			files = append(files, art)
		}
		if art.Encrypted || art.HasActiveContent || art.MIME != "application/pdf" || art.PageCount < 1 {
			return nil, fmt.Errorf("%w: %s %s is not a validated PDF", ErrComponent, edge.Role, edge.SHA256)
		}
		b.Components = append(b.Components, component(edge.Role, art))
	}
	return files, nil
}

func component(role string, art *job.Artifact) protocol.BundleComponent {
	return protocol.BundleComponent{
		Role: role, SHA256: art.SHA256, SizeBytes: art.SizeBytes, MIME: art.MIME,
		PageCount: art.PageCount, Path: "artifacts/" + art.SHA256 + ".pdf",
	}
}

// A restored database may predate the export in the destination. The old
// ordered inventory must be a subsequence of the new one, not a casualty of
// rewriting bundle.json from the older store.
func preserveComponents(previous, next *protocol.AcquisitionBundle) error {
	remaining := next.Components
	for _, old := range previous.Components {
		for len(remaining) > 0 && (remaining[0].Role != old.Role || remaining[0].SHA256 != old.SHA256) {
			remaining = remaining[1:]
		}
		if len(remaining) == 0 {
			return fmt.Errorf("%w: the existing bundle contains an additional %s PDF; export to a different directory", job.ErrConflict, old.Role)
		}
		remaining = remaining[1:]
	}
	return nil
}

func namesArtifact(b *protocol.AcquisitionBundle, sha string) bool {
	if b == nil {
		return false
	}
	if b.Artifact.SHA256 == sha {
		return true
	}
	for _, c := range b.Components {
		if c.SHA256 == sha {
			return true
		}
	}
	return false
}
