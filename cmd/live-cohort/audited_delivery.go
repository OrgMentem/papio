// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"context"
	"errors"
	"flag"
	"path/filepath"
	"strings"
	"time"

	"papio/internal/livecohort"
)

func registerImportFlags(fs *flag.FlagSet, opts *livecohort.Options) {
	addKey := func(keys *map[string]bool) func(string) error {
		return func(key string) error {
			if key == "" || (*keys)[key] {
				return errors.New("specify each nonempty work key once")
			}
			if *keys == nil {
				*keys = make(map[string]bool)
			}
			(*keys)[key] = true
			return nil
		}
	}
	fs.Func("auto-import-key", "request a REAL Zotero import for this exact cohort work key only (repeat for each wanted paper; default none)", addKey(&opts.AutoImportKeys))
	fs.Func("audited-import-key", "request a REAL Zotero import for this exact cohort work `KEY` only after a fresh independent match (repeat for each wanted paper; default none)", addKey(&opts.AuditedImportKeys))
	fs.Func("delivery-executable", "require this exact `ABSOLUTE` zotio path for -audited-import-key", func(path string) error {
		if opts.DeliveryExecutable != "" || !filepath.IsAbs(path) {
			return errors.New("specify one absolute path to zotio")
		}
		opts.DeliveryExecutable = path
		return nil
	})
}

func checkRunFlags(opts *livecohort.Options, rpcTimeout time.Duration, authenticated, noStore bool) error {
	if rpcTimeout <= 0 || (authenticated && (opts.Resolver == "" || opts.Force || len(opts.AutoImportKeys) > 0)) {
		return errors.New("require a positive RPC timeout; -authenticated requires -resolver and excludes -force and -auto-import-key")
	}
	if len(opts.AuditedImportKeys) == 0 {
		if opts.DeliveryExecutable != "" {
			return errors.New("-delivery-executable requires -audited-import-key")
		}
		return nil
	}
	if opts.DeliveryExecutable == "" {
		return errors.New("-audited-import-key requires -delivery-executable")
	}
	if opts.Force || noStore || len(opts.AutoImportKeys) > 0 {
		return errors.New("-audited-import-key excludes -force, -no-store and -auto-import-key")
	}
	for key := range opts.AuditedImportKeys {
		if strings.TrimSpace(key) == "" {
			return errors.New("-audited-import-key requires a nonblank work key")
		}
	}
	return nil
}

func preflightAuditedDelivery(ctx context.Context, opts *livecohort.Options) error {
	if len(opts.AuditedImportKeys) == 0 {
		return nil
	}
	// Validate the exact keys and expectations before contacting the connector.
	if err := opts.Validate(); err != nil {
		return err
	}
	return livecohort.CheckAuditedDelivery(ctx, opts.Caller, opts.DeliveryExecutable)
}
