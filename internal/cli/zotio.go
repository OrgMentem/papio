// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"papio/internal/store"
	"papio/internal/zotio"
)

func newZotioCommand(opt *options) *cobra.Command {
	command := &cobra.Command{
		Use:   "zotio",
		Short: "Preview and apply Zotero integration through zotio",
	}
	var delivery bool
	preflight := &cobra.Command{
		Use:         "preflight",
		Short:       "Verify the configured zotio version and capabilities",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if delivery {
				var check zotio.DeliveryCheck
				if err := opt.call(cmd.Context(), "zotio.preflight_delivery_v1", struct{}{}, &check); err != nil {
					if isUnknownMethod(err) {
						return daemonUpgradeRequired("zotio preflight --delivery")
					}
					return err
				}
				return printDeliveryCheck(opt, check)
			}
			var result zotio.PreflightResult
			if err := opt.call(cmd.Context(), "zotio.preflight", struct{}{}, &result); err != nil {
				return err
			}
			return opt.printResult(result, "Zotio %s supports the required commands. Use --delivery to check the PDF route.", result.Version)
		},
	}
	preflight.Flags().BoolVar(&delivery, "delivery", false, "Show the PDF route and check the Zotero connector if required, without writing")
	plan := &cobra.Command{
		Use:   "plan <job-id> [job-id...]",
		Short: "Export ready jobs and preview exact zotio mutations",
		Args:  cobra.RangeArgs(1, 50),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result struct {
				Plans []*zotio.Plan `json:"plans"`
			}
			if err := opt.call(cmd.Context(), "zotio.plan", map[string]any{"job_ids": args}, &result); err != nil {
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			for _, prepared := range result.Plans {
				if err := writeZotioPlan(opt, prepared); err != nil {
					return err
				}
			}
			return nil
		},
	}
	var confirmation string
	apply := &cobra.Command{
		Use:   "apply <plan-id>",
		Short: "Apply one immutable zotio plan after SHA-256 confirmation",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result zotio.ApplyResult
			params := map[string]any{"plan_id": args[0], "confirmation_sha256": confirmation}
			if err := opt.call(cmd.Context(), "zotio.apply", params, &result); err != nil {
				return err
			}
			return opt.printResult(result, "Zotio %s: parent=%s attachment=%s", result.Status, result.ParentKey, result.AttachmentKey)
		},
	}
	apply.Flags().StringVar(&confirmation, "confirm-sha256", "", "Exact confirmation SHA-256 printed by `papio zotio plan`")
	_ = apply.MarkFlagRequired("confirm-sha256")

	tags := &cobra.Command{
		Use:   "tags",
		Short: "Manage the exception-tag ledger on linked Zotero items",
	}
	reconcile := &cobra.Command{
		Use:         "reconcile",
		Short:       "Converge papio:needs-action / papio:unavailable tags with current job states",
		Long:        "Run now the papio-owned tag pass that the daemon runs automatically. It writes to Zotero immediately, with no preview.",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"mcp:hidden": "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			var result zotio.TagReconcileResult
			if err := opt.call(cmd.Context(), "zotio.tags.reconcile", struct{}{}, &result); err != nil {
				return err
			}
			return opt.printResult(result, "Tags reconciled: %d checked, %d added, %d removed", result.Checked, result.Added, result.Removed)
		},
	}
	tags.AddCommand(reconcile)
	tags.AddCommand(newZotioTagsRetractionsCommand(opt))

	command.AddCommand(plan, apply, newZotioImportBackfillCommand(opt))
	command.AddCommand(preflight)
	command.AddCommand(tags)
	return command
}

func printDeliveryCheck(opt *options, check zotio.DeliveryCheck) error {
	if check.Connector == "not_required" {
		return opt.printResult(check, "Zotio %s: linked files need no desktop connector. This check does not test Web API access.", check.Version)
	}
	if err := opt.printResult(check, "Zotio %s: %s PDFs. Zotero connector: %s.", check.Version, check.AttachmentMode, check.Connector); err != nil {
		return err
	}
	switch check.Connector {
	case "ready":
		return nil
	case "stopped":
		return fmt.Errorf("open Zotero desktop and repeat the check")
	case zotio.DesktopStateConnectorOff:
		return fmt.Errorf(`in Zotero, turn on Settings > Advanced > "Allow other applications to communicate with Zotero"`)
	case zotio.DesktopStateUnresponsive:
		return fmt.Errorf("restart Zotero desktop and repeat the check")
	case "starting", zotio.DesktopStateBusy:
		return fmt.Errorf("wait for Zotero to finish starting or syncing and repeat the check")
	case "unsupported":
		return fmt.Errorf("update zotio to a version with desktop status and desktop wait")
	default:
		return fmt.Errorf("cannot verify the connector; run desktop status with the configured zotio")
	}
}

// writeZotioPlan prints one plan's confirmation line and then the mutation it
// confirms. The hash used to be printed with only the route and job, so the
// operator pasted it into `zotio apply` without seeing which item, attachment
// or collection would change. The first line keeps its old shape for anything
// that reads it; the full zotio preview stays in --json.
func writeZotioPlan(opt *options, plan *zotio.Plan) error {
	item := "create a new Zotero item"
	switch plan.Route {
	case "existing_item", "manifest_attach":
		item = "attach to existing item " + plan.ExpectedParentKey
	case "manifest_duplicate":
		item = "duplicate of existing item " + plan.ExpectedParentKey
	}
	collection := "none"
	if plan.Collection != "" {
		// A collection name arrives with the acquisition request, so it is
		// untrusted text on this human surface.
		collection = store.StripTerminalControls(plan.Collection)
		if plan.CollectionIsKey {
			collection += " (collection key)"
		}
	}
	_, err := fmt.Fprintf(opt.out, "%s  %s  %s  %s\n  item:         %s\n  attachment:   %s %s\n  collection:   %s\n  full preview: papio --json zotio plan %s\n",
		plan.ID, plan.ConfirmationSHA256, plan.Route, plan.JobID,
		item, plan.AttachmentMode, store.StripTerminalControls(plan.ArtifactPath), collection, plan.JobID)
	return err
}
