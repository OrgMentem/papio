// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/campaign"
	"papio/internal/cite"
	"papio/internal/discovery"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/watch"
	"papio/internal/work"
)

// exportResult is the --json operation result: with the global JSON flag the
// citation bytes go to the file named by -o, and stdout carries this receipt
// instead of mixing papio JSON with CSL-JSON.
type exportResult struct {
	Format              string `json:"format"`
	Records             int    `json:"records"`
	DuplicatesCollapsed int    `json:"duplicates_collapsed"`
	SHA256              string `json:"sha256"`
	Output              string `json:"output,omitempty"`
	// Replaced is true when --force replaced a file that already existed at
	// Output; without --force an existing file is refused, never replaced.
	Replaced bool `json:"replaced"`
	// SkippedSources counts campaign source records that failed to parse and
	// so have no work to export; omitted for every other export command.
	SkippedSources int `json:"skipped_source_records,omitempty"`
	// Files reports the linked PDFs; omitted without --with-files.
	Files *exportFilesResult `json:"files,omitempty"`
}

// newExportCommand exports normalized citation records — never a raw
// round-trip (dev/scratch/oracle/papio-integrations-r2.md §4A): only known
// values are projected, author names stay literal, and no field is guessed.
func newExportCommand(opt *options) *cobra.Command {
	var format, output string
	var includeDuplicates, force bool
	// skippedSources counts campaign source records that never became a
	// work; only `export campaign` sets it, and the --json receipt reports it.
	var skippedSources int
	var withFiles withFilesFlag
	command := &cobra.Command{
		Use:   "export",
		Short: "Export normalized citation records (CSL-JSON, RIS, BibTeX)",
		// Flag errors are refused before any subcommand contacts the daemon.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			resolved, err := resolveExportFormat(format, output)
			if cmd.Name() == "gaps" && strings.EqualFold(strings.TrimSpace(format), "csv") {
				resolved, err = "csv", nil
			}
			if err != nil {
				return err
			}
			if opt.jsonOutput && output == "" {
				return usagef("--json requires -o/--output: stdout carries the operation result, not citation bytes")
			}
			// A PDF is a paper, never a citation file. --force would replace it
			// with text, and every PDF that --with-files links or writes is
			// named *.pdf, under any spelling of its directory.
			if strings.EqualFold(filepath.Ext(output), ".pdf") {
				return usagef("-o %q names a PDF and an export writes citation text; choose another name, such as a .ris or .bib file", output)
			}
			return withFiles.preflight(resolved, output, force)
		},
	}
	command.PersistentFlags().StringVar(&format, "format", "", "citation format: csl-json, ris, or bibtex (default csl-json, inferred from -o's extension); gaps also takes csv, its default")
	command.PersistentFlags().StringVarP(&output, "output", "o", "", "write citations to this file instead of stdout (required with --json)")
	command.PersistentFlags().BoolVar(&includeDuplicates, "include-duplicates", false, "keep records whose canonical identity repeats instead of collapsing them")
	command.PersistentFlags().BoolVar(&force, "force", false, "replace the -o file when it already exists (without it, an existing file is refused)")

	write := func(resolved string, payload []byte, records, collapsed int, files *exportFilesResult) error {
		if output == "" {
			_, err := opt.out.Write(payload)
			return err
		}
		replaced, err := writeExportFile(output, payload, force)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(payload)
		result := exportResult{
			Format:              resolved,
			Records:             records,
			DuplicatesCollapsed: collapsed,
			SHA256:              hex.EncodeToString(sum[:]),
			Output:              output,
			Replaced:            replaced,
			SkippedSources:      skippedSources,
			Files:               files,
		}
		if replaced {
			return opt.printResult(result, "Exported %d record(s) to %s, replacing the existing file", records, output)
		}
		return opt.printResult(result, "Exported %d record(s) to %s", records, output)
	}
	// jobIDs, when given, names the job behind each record ("" for none);
	// only the commands that offer --with-files pass it.
	emit := func(cmd *cobra.Command, records []cite.Record, jobIDs ...string) error {
		collapsed := 0
		scope := records
		if !includeDuplicates {
			records, collapsed = cite.Dedupe(records)
		}
		var files *exportFilesResult
		if withFiles.set {
			var err error
			if files, err = attachExportFiles(cmd.Context(), opt, &withFiles, output, records, scope, jobIDs); err != nil {
				return err
			}
			// The --json receipt carries the same facts, and over MCP stderr
			// would corrupt it.
			if !opt.jsonOutput {
				files.notice(cmd.ErrOrStderr(), len(records))
			}
		}
		resolved, err := resolveExportFormat(format, output)
		if err != nil {
			return err
		}
		payload, err := cite.Render(resolved, records)
		if err != nil {
			return err
		}
		return write(resolved, payload, len(records), collapsed, files)
	}

	jobCommand := &cobra.Command{
		Use:   "job <job-id>...",
		Short: "Export the named jobs in argument order (any state: citation metadata stays useful when retrieval failed)",
		Args:  withFiles.args(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			records := make([]cite.Record, 0, len(args))
			for _, id := range args {
				detail, err := jobDetail(cmd.Context(), opt, id)
				if err != nil {
					// With several ids, the operator must be able to tell which one
					// failed; a daemon that already names the id says so itself.
					if strings.Contains(err.Error(), id) {
						return err
					}
					return fmt.Errorf("job %q: %w", id, err)
				}
				if detail.Job == nil {
					return fmt.Errorf("job %q: daemon returned no job row", id)
				}
				records = append(records, cite.FromWork(detail.Job.Work))
			}
			return emit(cmd, records, args...)
		},
	}

	batchCommand := &cobra.Command{
		Use:   "batch <batch-id>",
		Short: "Export every work in the batch manifest in manifest order, including skipped and unavailable works",
		Args:  withFiles.args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			var report batch.Report
			if err := opt.call(cmd.Context(), "acquire.report", api.AcquireReportParams{BatchID: args[0]}, &report); err != nil {
				return err
			}
			records := make([]cite.Record, 0, len(report.Works))
			jobIDs := make([]string, 0, len(report.Works))
			for _, reportWork := range report.Works {
				records = append(records, recordFromWorkRequest(reportWork.Work))
				jobIDs = append(jobIDs, reportWork.JobID)
			}
			return emit(cmd, records, jobIDs...)
		},
	}

	watchCommand := &cobra.Command{
		Use:   "watch <watch-id>",
		Short: "Export a watch's pending digest entries",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return usagef("invalid watch id %q", args[0])
			}
			var digest api.WatchDigestResult
			if err := opt.call(cmd.Context(), "watch.digest", map[string]any{"id": id, "limit": watch.DigestLimitMax}, &digest); err != nil {
				return err
			}
			// watch.digest has no cursor and no total, so a full page is
			// indistinguishable from a digest with more pending works behind
			// it. Refuse rather than write a file that looks complete.
			if len(digest.Entries) >= watch.DigestLimitMax {
				return fmt.Errorf("watch %d has %d or more pending digest works, the most one export can read; nothing was written. Acquire or clear some with `papio inbox decide` and export again", id, watch.DigestLimitMax)
			}
			records := make([]cite.Record, 0, len(digest.Entries))
			for _, entry := range digest.Entries {
				records = append(records, recordFromDigestEntry(entry))
			}
			return emit(cmd, records)
		},
	}

	var state, since, consumer string
	ledgerCommand := &cobra.Command{
		Use:   "ledger",
		Short: "Export one record per canonical work (validated acquisitions by default)",
		Args:  withFiles.args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cutoff, err := parseSinceInstant(since)
			if err != nil {
				return err
			}
			var states []string
			switch state {
			case "acquired":
				// zotio auto-import moves a delivered job from ready to
				// imported, so a validated acquisition is in either state.
				states = []string{job.StateReady, job.StateImported}
			case "ready":
				states = []string{job.StateReady}
			case "any":
				states = []string{""}
			default:
				return usagef("--state must be \"acquired\", \"ready\" or \"any\", got %q", state)
			}
			var rows []api.JobRow
			seen := map[string]bool{}
			for _, want := range states {
				params := map[string]any{"limit": job.ListLimitMax}
				if want != "" {
					params["state"] = want
				}
				if consumer != "" {
					params["consumer"] = consumer
				}
				page, truncated, err := listAttributedJobsPage(cmd.Context(), opt, params, consumer, job.ListLimitMax)
				if err != nil {
					return err
				}
				if truncated && ledgerPageMissesCutoff(page, cutoff) {
					return fmt.Errorf("the ledger has more than %d matching jobs, the most one export can read; nothing was written. Narrow it with --since or --consumer", job.ListLimitMax)
				}
				for _, row := range page {
					if !seen[row.ID] {
						seen[row.ID] = true
						rows = append(rows, row)
					}
				}
			}
			if len(states) > 1 {
				sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt > rows[j].CreatedAt })
			}
			records := make([]cite.Record, 0, len(rows))
			jobIDs := make([]string, 0, len(rows))
			for _, row := range rows {
				if !cutoff.IsZero() {
					created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
					if err != nil || created.Before(cutoff) {
						continue
					}
				}
				records = append(records, cite.FromWork(row.Work))
				jobIDs = append(jobIDs, row.ID)
			}
			return emit(cmd, records, jobIDs...)
		},
	}
	ledgerCommand.Flags().StringVar(&state, "state", "acquired", "which works to export: acquired (ready or imported; validated acquisitions), ready (not yet imported) or any (every job)")
	ledgerCommand.Flags().StringVar(&since, "since", "", "only works submitted after this instant (RFC3339) or within this duration (e.g. 24h, 7d)")
	ledgerCommand.Flags().StringVar(&consumer, "consumer", "", "only works submitted by this consumer")

	var keys []string
	searchCommand := &cobra.Command{
		Use:         "search <snapshot-file> [--keys k1,k2]",
		Short:       "Export the rows of a saved search snapshot (read-only: no daemon call)",
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			snapshot, err := readSearchSnapshot(args[0])
			if err != nil {
				return err
			}
			rows := snapshot.Rows
			if len(keys) > 0 {
				known := make(map[string]bool, len(rows))
				for _, row := range rows {
					known[row.Key] = true
				}
				wanted := make(map[string]bool, len(keys))
				for _, key := range keys {
					if !known[key] {
						return fmt.Errorf("snapshot key %q is not in %s", key, args[0])
					}
					wanted[key] = true
				}
				selected := make([]searchSnapshotRow, 0, len(wanted))
				for _, row := range rows {
					if wanted[row.Key] {
						selected = append(selected, row)
					}
				}
				rows = selected
			}
			records := make([]cite.Record, 0, len(rows))
			for _, row := range rows {
				records = append(records, recordFromSearchHit(row.Hit))
			}
			return emit(cmd, records)
		},
	}
	searchCommand.Flags().StringSliceVar(&keys, "keys", nil, "export only these snapshot row keys (comma-separated; an unknown key is an error)")

	campaignCommand := &cobra.Command{
		Use:         "campaign <campaign-id>",
		Short:       "Export every distinct work staged in a campaign (read-only: no daemon call); unparseable source records are skipped and counted",
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			path, err := campaignPath(cfg.DataDir, args[0])
			if err != nil {
				return err
			}
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("campaign %q not found in %s; ids look like campaign_… (run `papio campaign list` to see them)", args[0], filepath.Dir(path))
			}
			manifest, err := campaign.Load(path, args[0])
			if err != nil {
				return err
			}
			skippedSources = 0
			for _, record := range manifest.Records {
				if record.WorkIndex < 0 || record.Error != "" {
					skippedSources++
				}
			}
			if skippedSources > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "skipped %d source record(s) that failed to parse\n", skippedSources)
			}
			records := make([]cite.Record, 0, len(manifest.Works))
			for _, request := range manifest.Works {
				records = append(records, recordFromWorkRequest(request))
			}
			return emit(cmd, records)
		},
	}

	for _, linked := range []*cobra.Command{jobCommand, batchCommand, ledgerCommand} {
		withFiles.register(linked)
	}
	command.AddCommand(jobCommand, batchCommand, watchCommand, ledgerCommand, searchCommand, campaignCommand,
		newExportGapsCommand(opt, &format, &output, emit, write))
	return command
}

// resolveExportFormat applies the precedence: an explicit --format wins, the
// -o extension infers one, csl-json is the default.
func resolveExportFormat(format, output string) (string, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	if format != "" {
		if !slices.Contains(cite.Formats(), format) {
			return "", usagef("unsupported export format %q (supported: %s)", format, strings.Join(cite.Formats(), ", "))
		}
		return format, nil
	}
	switch strings.ToLower(filepath.Ext(output)) {
	case ".json":
		return "csl-json", nil
	case ".ris":
		return "ris", nil
	case ".bib", ".bibtex":
		return "bibtex", nil
	case "":
		return "csl-json", nil
	default:
		return "csl-json", nil
	}
}

// writeExportFile writes the citation payload to path through a temporary
// sibling, so a failed write never leaves a partial file behind. An existing
// file is replaced only with --force: an export target is often a curated
// citation file, and a silent overwrite destroys it. Without --force the
// finished temp file is hard-linked into place, which fails rather than
// clobbers when path already exists. replaced reports whether --force
// replaced an existing file.
func writeExportFile(path string, payload []byte, force bool) (replaced bool, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return false, fmt.Errorf("writing export: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("writing export: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("writing export: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("writing export: %w", err)
	}
	if !force {
		if err := os.Link(name, path); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return false, fmt.Errorf("%s already exists; nothing was written. Pass --force to replace it", path)
			}
			return false, fmt.Errorf("writing export: %w", err)
		}
		return false, nil
	}
	if _, err := os.Lstat(path); err == nil {
		replaced = true
	}
	if err := os.Rename(name, path); err != nil {
		return false, fmt.Errorf("writing export: %w", err)
	}
	return replaced, nil
}

// ledgerPageMissesCutoff reports whether a truncated jobs page can still be
// missing works the export asked for. The page is newest-first, so once it
// holds a job created before the --since cutoff every job after the cutoff
// is already on it; without a cutoff, a truncated page is always incomplete.
func ledgerPageMissesCutoff(rows []api.JobRow, cutoff time.Time) bool {
	if cutoff.IsZero() {
		return true
	}
	for _, row := range rows {
		created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
		if err == nil && created.Before(cutoff) {
			return false
		}
	}
	return true
}

// parseSinceInstant resolves a --since value through api.ParseSince, the one
// grammar the daemon's jobs.failures/jobs.incidents also use: a Go duration, a
// whole number of days ("7d"), or an RFC3339 instant.
func parseSinceInstant(since string) (time.Time, error) {
	at, err := api.ParseSince(since, time.Now())
	if err != nil {
		return time.Time{}, usagef("--since must be an RFC3339 instant or a non-negative duration such as 24h or 7d, got %q", strings.TrimSpace(since))
	}
	return at, nil
}

func recordFromWorkRequest(request protocol.WorkRequest) cite.Record {
	w := work.Work{
		Title:   request.Title,
		Authors: request.Authors,
		Year:    request.Year,
	}
	if request.Identifiers != nil {
		w.DOI = request.Identifiers.DOI
		w.PMID = request.Identifiers.PMID
		w.PMCID = request.Identifiers.PMCID
		w.ArXiv = request.Identifiers.ArXiv
		w.ISBN = request.Identifiers.ISBN
		w.OpenAlex = request.Identifiers.OpenAlex
	}
	return cite.FromWork(w)
}

// recordFromSearchHit carries the hit's OpenAlex ID, which discovery reports
// beside the work rather than in it, so hits it names as different works are
// not collapsed as duplicates.
func recordFromSearchHit(hit discovery.DiscoveredWork) cite.Record {
	record := cite.FromWork(hit.Work)
	if record.OpenAlex == "" {
		if id, err := work.NormalizeOpenAlex(hit.OpenAlexID); err == nil {
			record.OpenAlex = id
		}
	}
	return record
}

func recordFromDigestEntry(entry watch.DigestEntry) cite.Record {
	record := cite.Record{
		Title:    strings.TrimSpace(entry.Title),
		Year:     entry.Year,
		DOI:      strings.TrimSpace(entry.DOI),
		Abstract: strings.TrimSpace(entry.Abstract),
	}
	// The digest stores authors joined with ", " from the discovery names,
	// so splitting on that separator reconstructs the stored list.
	for _, author := range strings.Split(entry.Authors, ", ") {
		if name := strings.TrimSpace(author); name != "" {
			record.Authors = append(record.Authors, name)
		}
	}
	if entry.Identifiers != nil {
		if record.DOI == "" {
			record.DOI = strings.TrimSpace(entry.Identifiers.DOI)
		}
		record.PMID = strings.TrimSpace(entry.Identifiers.PMID)
		record.PMCID = strings.TrimSpace(entry.Identifiers.PMCID)
		record.ArXiv = strings.TrimSpace(entry.Identifiers.ArXiv)
		record.ISBN = strings.TrimSpace(entry.Identifiers.ISBN)
		record.OpenAlex = strings.TrimSpace(entry.Identifiers.OpenAlex)
	}
	return record
}
