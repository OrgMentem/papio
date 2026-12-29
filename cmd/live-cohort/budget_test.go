// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"papio/internal/api"
)

type budgetStatus api.DaemonStatusResult

func (s budgetStatus) Call(_ context.Context, method string, _, out any) error {
	if method != "daemon.status_v1" {
		return errors.New("unexpected request")
	}
	*out.(*api.DaemonStatusResult) = api.DaemonStatusResult(s)
	return nil
}

func TestCohortBudgetBinding(t *testing.T) {
	ctx := context.Background()
	if err := checkProviderBudget(ctx, nil, ""); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "provider-budget.db")
	ok := budgetStatus{ProviderBudgetShared: true, ProviderBudgetDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(path)))}
	if err := checkProviderBudget(ctx, ok, dir); err == nil {
		t.Fatal("accepted missing database")
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkProviderBudget(ctx, ok, dir); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []budgetStatus{{}, {ProviderBudgetDigest: ok.ProviderBudgetDigest}, {ProviderBudgetShared: true, ProviderBudgetDigest: "other"}} {
		if err := checkProviderBudget(ctx, wrong, dir); err == nil {
			t.Fatal("accepted a daemon without the requested shared budget")
		}
	}
	if err := checkProviderBudget(ctx, probeCaller{err: errors.New("old daemon")}, dir); err == nil {
		t.Fatal("accepted a daemon that cannot confirm its budget")
	}
}
