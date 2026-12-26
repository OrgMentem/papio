// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

const (
	ezproxyURLPrefix  = "https://ezproxy.example.edu/login?url="
	ezproxyQURLPrefix = "https://ezproxy.example.edu/login?qurl="
)

// EZproxy reads what follows url= literally and decodes only qurl=.
func TestPublisherHandoffURLUsesEZproxyWithItsOwnEncodingRule(t *testing.T) {
	action := job.HumanAction{Kind: "openurl_handoff", Detail: job.PublisherFirstHandoffDetail}
	row := job.Row{Work: work.Work{DOI: "10.1002/(sici)1097-0258(1998)17:15<1661::aid-sim968>3.0.co;2-2"}}
	plain, ok := PublisherHandoffURL(action, row, config.Institution{})
	if !ok || !strings.HasPrefix(plain, "https://doi.org/10.1002/") {
		t.Fatalf("plain DOI route = %q, %v", plain, ok)
	}
	const encoded = "https%3A%2F%2Fdoi.org%2F10.1002%2F%2528sici%25291097-0258%25281998%252917%3A15%253C1661%3A%3Aaid-sim968%253E3.0.co%3B2-2"
	for _, tc := range []struct {
		name string
		inst config.Institution
		want string
	}{
		{"url= takes the link as it is", config.Institution{EZproxyPrefix: ezproxyURLPrefix}, ezproxyURLPrefix + plain},
		{"qurl= takes it encoded", config.Institution{EZproxyPrefix: ezproxyQURLPrefix}, ezproxyQURLPrefix + encoded},
		{"OpenAthens wins over EZproxy", config.Institution{OpenAthensDomain: "example.edu", EZproxyPrefix: ezproxyURLPrefix}, "https://go.openathens.net/redirector/example.edu?url=" + encoded},
		{"an invalid domain leaves EZproxy", config.Institution{OpenAthensDomain: "https://example.edu", EZproxyPrefix: ezproxyURLPrefix}, ezproxyURLPrefix + plain},
		{"authentication selector", config.Institution{EZproxyPrefix: "https://ezproxy.example.edu/login?auth=x&QURL="}, "https://ezproxy.example.edu/login?auth=x&QURL=" + encoded},
		{"an invalid prefix never reaches a URL", config.Institution{EZproxyPrefix: "https://ezproxy.example.edu/login?token=x&url="}, plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := PublisherHandoffURL(action, row, tc.inst); !ok || got != tc.want {
				t.Fatalf("route = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
	inst := config.Institution{EZproxyPrefix: ezproxyURLPrefix}
	if got, ok := PublisherHandoffURL(action, job.Row{Work: work.Work{PMID: "123"}}, inst); ok {
		t.Fatalf("a job without a DOI got %q", got)
	}
	if got, ok := PublisherHandoffURL(job.HumanAction{Detail: "https://evil.example/x"}, row, inst); ok {
		t.Fatalf("an action that is no publisher route got %q", got)
	}
}

func TestExhaustedCandidatesOffersEZproxyBeforeOpenURL(t *testing.T) {
	const doi = "10.1287/isre.2024.0857"
	for i, tc := range []struct {
		name, prefix, mode, doi, want string
	}{
		{"delegated, any DOI", ezproxyURLPrefix, "", doi, ezproxyURLPrefix + "https://doi.org/" + doi},
		{"assisted, listed prefix", ezproxyURLPrefix, config.ModeAssisted, "10.1002/example", ezproxyURLPrefix + "https://doi.org/10.1002/example"},
		{"assisted, unlisted prefix keeps the resolver", ezproxyURLPrefix, config.ModeAssisted, doi, ""},
		{"no prefix keeps the resolver", "", "", doi, ""},
		{"invalid prefix keeps the resolver", "https://ezproxy.example.edu/", "", doi, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			svc.Config.AccessMode = config.ModeDelegated
			svc.Config.Browser.Resolvers = map[string]config.Institution{
				"example": {OpenURLBase: routeMemoryOpenURL, EZproxyPrefix: tc.prefix},
			}
			row := exhaustRouteMemoryJob(t, svc, jobs, "wr_ezproxy_"+string(rune('a'+i)), "example", tc.mode, &protocol.Identifiers{DOI: tc.doi})
			assertFirstRoute(t, jobs, row.ID, false, tc.want != "")
			got, ok := ResolveHumanActionURL(handoffActionsForJob(t, jobs, row.ID)[0], *row, svc.Config.InstitutionFor)
			if !ok || tc.want != "" && got != tc.want || tc.want == "" && !strings.HasPrefix(got, routeMemoryOpenURL) {
				t.Fatalf("first offer = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

// Route memory follows the publisher-first offer, so it applies to an EZproxy
// profile as it does to an OpenAthens one.
func TestRouteMemoryAppliesToAnEZproxyProfile(t *testing.T) {
	svc, jobs := routeMemoryService(t)
	svc.Config.Browser.Resolvers["example"] = config.Institution{OpenURLBase: routeMemoryOpenURL, EZproxyPrefix: ezproxyURLPrefix}
	teachLibraryFirst(t, svc, jobs, "wr_ezproxy_teacher", "10.1016/j.teacher.2026.01")
	row := exhaustRouteMemoryJob(t, svc, jobs, "wr_ezproxy_student", "example", "", &protocol.Identifiers{DOI: "10.1016/j.student.2026.02"})
	assertFirstRoute(t, jobs, row.ID, true, false)
}
