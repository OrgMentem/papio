// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/job"
)

func TestReceiptCountsSupplementsOnlyWhenThereAreSome(t *testing.T) {
	main := job.Component{Role: job.ComponentMain, SHA256: "aaa"}
	for _, tc := range []struct {
		components []job.Component
		want       string
	}{
		{[]job.Component{main}, ""},
		{[]job.Component{main, {Role: job.ComponentSupplement, SHA256: "bbb"}, {Role: job.ComponentSupplement, SHA256: "ccc"}}, "supplements\t2\n"},
	} {
		var out bytes.Buffer
		root := NewInProcessRoot(&out, &out, supplyPDFConfig(t, 1<<20), func(_ context.Context, _ string, _, result any) error {
			*result.(*api.Receipt) = api.Receipt{JobID: "job_01", State: job.StateReady, Components: tc.components}
			return nil
		})
		root.SetArgs([]string{"jobs", "receipt", "job_01"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); !strings.Contains(got, "main\taaa\n") || !strings.Contains(got, tc.want) || (tc.want == "") == strings.Contains(got, "supplements") {
			t.Fatalf("output = %q, want %q", got, tc.want)
		}
	}
}
