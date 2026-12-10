// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent_test

import (
	"context"
	"strings"
	"testing"

	"papio/internal/acquisitionagent"
)

// This independent implementation uses only the public interface: no cloud
// client, key, HTTP, or package-internal request and response types.
type localBackend struct {
	action acquisitionagent.BackendAction
}

func (b localBackend) Decide(ctx context.Context, o acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
	if err := ctx.Err(); err != nil {
		return acquisitionagent.DecisionV2{}, err
	}
	if err := o.Validate(); err != nil {
		return acquisitionagent.DecisionV2{}, err
	}
	return acquisitionagent.DecisionV2{Action: b.action, Model: "local"}, nil
}

var _ acquisitionagent.Backend = localBackend{}

func TestInjectedLocalBackendConformance(t *testing.T) {
	o := acquisitionagent.ObservationV2{
		Revision: strings.Repeat("a", 64), DOI: "10.1234/article",
		Controls: []acquisitionagent.ControlV2{
			{ID: "download", Role: "link", Label: "PDF"},
			{ID: "org", Role: "textbox", Label: "Organisation"},
			{ID: "disabled", Role: "button", Disabled: true},
		},
		TextSources: []string{acquisitionagent.TextSourceInstitution},
	}
	for _, tt := range []struct {
		name   string
		action acquisitionagent.BackendAction
		valid  bool
	}{
		{"click", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "download"}, true},
		{"wait", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionWait}, true},
		{"blocked", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionBlocked, Blocker: "sign_in"}, true},
		{"type offered", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionType, Control: "org", TextSource: acquisitionagent.TextSourceInstitution}, true},
		{"type not offered", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionType, Control: "org", TextSource: acquisitionagent.TextSourceTitle}, false},
		{"disabled", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "disabled"}, false},
		{"invented", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "invented"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var backend acquisitionagent.Backend = localBackend{action: tt.action}
			d, err := backend.Decide(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			if err := acquisitionagent.ValidateDecisionV2(o, d); (err == nil) != tt.valid {
				t.Fatalf("validation error=%v, want valid=%v", err, tt.valid)
			}
		})
	}
}
