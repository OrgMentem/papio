// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/cite"
	"papio/internal/filing"
	"papio/internal/ipc"
	"papio/internal/job"
)

// Why an exported record carries no PDF link.
const (
	fileNotAcquired         = "not_acquired"
	fileIdentityUnconfirmed = "identity_unconfirmed"
	fileArtifactUnavailable = "artifact_unavailable"
	fileNotFiled            = "not_filed"
	fileFiledCopyUnusable   = "filed_copy_unusable"
	fileDestinationConflict = "destination_conflict"
)

// exportFilesResult is the --with-files part of the --json receipt.
type exportFilesResult struct {
	Attached int `json:"attached"`
	// Directory is where copies were written; empty when the links point at
	// managed folder copies.
	Directory string              `json:"directory,omitempty"`
	Missing   []exportMissingFile `json:"missing"`
}

type exportMissingFile struct {
	Key    string `json:"key"`
	JobID  string `json:"job_id,omitempty"`
	Reason string `json:"reason"`
}

// notice reports the outcome on stderr, so a record that arrives without its
// PDF is never silent and stdout stays pure citation bytes.
func (r *exportFilesResult) notice(w io.Writer, records int) {
	_, _ = fmt.Fprintf(w, "linked a PDF to %d of %d record(s)\n", r.Attached, records)
	counts := map[string]int{}
	var reasons []string
	for _, missing := range r.Missing {
		if counts[missing.Reason] == 0 {
			reasons = append(reasons, missing.Reason)
		}
		counts[missing.Reason]++
	}
	slices.Sort(reasons)
	for _, reason := range reasons {
		_, _ = fmt.Fprintf(w, "without a PDF: %d %s\n", counts[reason], reason)
	}
	if counts[fileNotFiled]+counts[fileFiledCopyUnusable] > 0 {
		_, _ = fmt.Fprintln(w, "use --with-files=<dir> to write copies instead of linking managed folder files")
	}
}

// withFilesBare is what pflag passes for a bare --with-files. Help prints it, so
// it reads as text; a directory really named this is reachable as "./<…>".
const withFilesBare = "<managed folder copy>"

// withFilesFlag is --with-files[=<dir>], shared by the commands whose records
// come from jobs.
type withFilesFlag struct {
	set bool
	dir string // absolute; empty links managed folder copies
}

func (f *withFilesFlag) String() string { return f.dir }
func (f *withFilesFlag) Type() string   { return "dir" }

func (f *withFilesFlag) Set(value string) error {
	if value == withFilesBare {
		f.set, f.dir = true, ""
		return nil
	}
	// An MCP caller's {"with-files": false} arrives as this.
	if value == "false" {
		f.set, f.dir = false, ""
		return nil
	}
	if strings.TrimSpace(value) == "" {
		return errors.New("the directory is empty; drop the = to link managed folder copies")
	}
	// Shells do not expand ~ after "--with-files=".
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		value = home + value[1:]
	}
	dir, err := filepath.Abs(value)
	if err != nil {
		return err
	}
	f.set, f.dir = true, dir
	return nil
}

func (f *withFilesFlag) register(command *cobra.Command) {
	command.Flags().Var(f, "with-files", "link each record to its validated PDF (RIS L1, BibTeX file): bare, to the managed folder copy; as --with-files=<dir>, to a copy written in that directory")
	command.Flags().Lookup("with-files").NoOptDefVal = withFilesBare
	// Over MCP the linked export needs a format and an output file. --force
	// stays on the terminal, so an agent's export never replaces a file.
	if command.Annotations == nil {
		command.Annotations = map[string]string{}
	}
	command.Annotations["mcp:inherited-flags"] = "format,output,include-duplicates"
}

// args catches "--with-files ./out": pflag reads the optional value only after
// an equals sign, so the directory would otherwise be taken for an argument.
func (f *withFilesFlag) args(base cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if f.set && f.dir == "" {
			for _, arg := range args {
				if arg == "." || arg == ".." || arg == "~" || strings.ContainsAny(arg, `/\`) {
					return usagef("%q is not an id; write the directory as --with-files=%s", arg, arg)
				}
			}
		}
		return base(cmd, args)
	}
}

// preflight refuses a combination that could not produce linked records before
// the daemon is contacted or any copy is written.
func (f *withFilesFlag) preflight(format, output string, force bool) error {
	if !f.set {
		return nil
	}
	if format != "ris" && format != "bibtex" {
		return usagef("--with-files needs --format ris or bibtex (or a .ris or .bib -o file): %s has no attachment field", format)
	}
	if f.dir != "" {
		if output == "" {
			return usagef("--with-files=<dir> requires -o/--output: the links are relative to the export file")
		}
		link, err := f.link(output, "x.pdf")
		if err != nil {
			return err
		}
		if err := cite.CheckAttachmentPath(link); err != nil {
			return usagef("--with-files=%q cannot be linked: %v", f.dir, err)
		}
	}
	if output != "" && !force {
		if _, err := os.Lstat(output); err == nil {
			return fmt.Errorf("%s already exists; nothing was written. Pass --force to replace it", output)
		}
	}
	return nil
}

// link names a copy relative to the export file, so the pair can be moved
// together. A copy on another Windows volume has no relative path and is
// linked absolutely.
func (f *withFilesFlag) link(output, name string) (string, error) {
	base, err := filepath.Abs(filepath.Dir(output))
	if err != nil {
		return "", err
	}
	target := filepath.Join(f.dir, name)
	if relative, err := filepath.Rel(base, target); err == nil {
		target = relative
		// A directory named "C:" would read as a drive, and so as an
		// absolute path.
		if first, _, _ := strings.Cut(filepath.ToSlash(relative), "/"); strings.Contains(first, ":") {
			target = "." + string(filepath.Separator) + relative
		}
	}
	return filepath.ToSlash(target), nil
}

// attachExportFiles sets File on every record whose job holds a validated PDF.
// scope and jobIDs are the records before duplicates collapsed: a kept record
// takes its PDF from any job for the same work, because the first job in scope
// order may be the one that failed. Without a work identifier, only the kept
// record's own job is known to be for the same work.
func attachExportFiles(ctx context.Context, opt *options, flag *withFilesFlag, output string, records, scope []cite.Record, jobIDs []string) (*exportFilesResult, error) {
	result := &exportFilesResult{Directory: flag.dir, Missing: []exportMissingFile{}}
	collapsed := len(records) != len(scope)
	byIdentity := map[string][]string{}
	if collapsed {
		for i, record := range scope {
			identity := record.Identity()
			byIdentity[identity] = append(byIdentity[identity], jobIDs[i])
		}
	}
	for i := range records {
		candidates := []string{}
		if collapsed {
			candidates = byIdentity[records[i].Identity()]
			if !records[i].IdentifiesWork() {
				candidates = candidates[:1]
			}
		} else {
			candidates = append(candidates, jobIDs[i])
		}
		missing := exportMissingFile{Key: records[i].Key(), JobID: candidates[0], Reason: fileNotAcquired}
		for _, jobID := range candidates {
			if jobID == "" {
				continue
			}
			path, reason, err := exportFile(ctx, opt, flag, output, jobID)
			if err != nil {
				return nil, fmt.Errorf("job %q: linking its PDF: %w", jobID, err)
			}
			if path != "" {
				records[i].File = path
				break
			}
			// Prefer the reason of a job that got a PDF over one that did not.
			if missing.Reason == fileNotAcquired {
				missing.JobID, missing.Reason = jobID, reason
			}
		}
		if records[i].File == "" {
			result.Missing = append(result.Missing, missing)
			continue
		}
		result.Attached++
	}
	return result, nil
}

// exportFile resolves one job to a linkable path, or to the reason it has none.
// An error means the export itself cannot go on.
func exportFile(ctx context.Context, opt *options, flag *withFilesFlag, output, jobID string) (path, reason string, err error) {
	params := map[string]string{"job_id": jobID}
	var receipt api.Receipt
	if err := opt.call(ctx, "jobs.receipt", params, &receipt); err != nil {
		if isUnknownMethod(err) {
			return "", "", daemonUpgradeRequired("jobs.receipt")
		}
		return "", "", err
	}
	if receipt.State != job.StateReady && receipt.State != job.StateImported {
		return "", fileNotAcquired, nil
	}
	// Identity is this job's own finding; the shared artifact row is
	// last-writer-wins across jobs (ADR-0007).
	confirmed := func(sha string) bool {
		return slices.ContainsFunc(receipt.Components, func(c job.Component) bool {
			return c.Role == job.ComponentMain && c.SHA256 == sha && (c.IdentityResult == "pass" || c.IdentityResult == "user_confirmed")
		})
	}
	var artifact api.ArtifactLocation
	if err := opt.call(ctx, "artifacts.locate", params, &artifact); err != nil {
		if isUnknownMethod(err) {
			return "", "", daemonUpgradeRequired("artifacts.locate")
		}
		// The daemon answered: this job's bytes are missing or corrupt, or
		// its state just moved. The other records are unaffected. The MCP
		// server's in-process caller answers with RPCError, not RemoteError.
		var remote *ipc.RemoteError
		var local *ipc.RPCError
		if errors.As(err, &remote) || errors.As(err, &local) {
			return "", fileArtifactUnavailable, nil
		}
		return "", "", err
	}
	if !confirmed(artifact.SHA256) {
		return "", fileIdentityUnconfirmed, nil
	}
	if flag.dir == "" {
		return managedCopy(ctx, opt, jobID, artifact.SHA256)
	}
	return materializeCopy(ctx, flag, output, jobID, artifact)
}

// managedCopy finds a filed managed-folder copy that still holds the job's
// validated bytes, newest receipt first.
func managedCopy(ctx context.Context, opt *options, jobID, sha string) (path, reason string, err error) {
	var page api.ManagedFilingsPage
	if err := opt.call(ctx, "managed_filing.inspect", map[string]any{"job_id": jobID, "limit": job.ListLimitMax}, &page); err != nil {
		if isUnknownMethod(err) {
			return "", "", daemonUpgradeRequired("managed_filing.inspect")
		}
		return "", "", err
	}
	reason = fileNotFiled
	for _, filed := range page.Filings {
		if filed.State != "filed" || filed.ReceiptPath == "" || filed.ArtifactSHA256 != sha {
			continue
		}
		link := filepath.ToSlash(filed.ReceiptPath)
		if cite.CheckAttachmentPath(link) == nil {
			if err := filing.Verify(ctx, filed.ReceiptPath, sha); err == nil {
				return link, "", nil
			} else if ctx.Err() != nil {
				return "", "", err
			}
		}
		reason = fileFiledCopyUnusable
	}
	return "", reason, nil
}

// materializeCopy writes the artifact under managed filing's publish rules: a
// deterministic receipt-keyed name, hash-checked, never replacing a different
// file. A rerun reuses the copy it wrote before.
func materializeCopy(ctx context.Context, flag *withFilesFlag, output, jobID string, artifact api.ArtifactLocation) (path, reason string, err error) {
	staged, err := filing.Stage(ctx, artifact.Path, flag.dir, filing.Key(jobID, flag.dir, artifact.SHA256), artifact.SHA256)
	if err == nil {
		defer staged.Cleanup()
		err = staged.Publish(ctx)
	}
	switch {
	case errors.Is(err, filing.ErrDestinationConflict):
		return "", fileDestinationConflict, nil
	case errors.Is(err, filing.ErrArtifact):
		return "", fileArtifactUnavailable, nil
	case err != nil:
		return "", "", err
	}
	link, err := flag.link(output, filepath.Base(staged.Target))
	return link, "", err
}
