// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

type modelUsage struct {
	Requests  int `json:"model_requests"`
	Decisions int `json:"model_decisions"`
}

func (m *modelUsage) observe(event map[string]any) {
	switch event["kind"] {
	case "browser.agent_decision_requested":
		m.Requests++
	case "browser.agent_decision_completed":
		detail, _ := event["detail"].(map[string]any)
		if detail["outcome"] == "decision" {
			m.Decisions++
		}
	}
}

type modelSummary struct {
	modelUsage
	DecisionWorks int `json:"works_with_model_decision"`
}

func (s *modelSummary) add(r *Result) {
	requests, decisions := r.BrowserQueue.ModelRequests, r.BrowserQueue.ModelDecisions
	for _, prior := range []*modelUsage{r.EarlierUsage, r.PredecessorUsage} {
		if prior != nil {
			requests += prior.Requests
			decisions += prior.Decisions
		}
	}
	s.Requests += requests
	s.Decisions += decisions
	if decisions > 0 {
		s.DecisionWorks++
	}
}

type queueProgress struct {
	Offers              int  `json:"offers"`
	Reoffers            int  `json:"reoffers"`
	QueuedAccepts       int  `json:"queued_accepts"`
	DrivingAccepts      int  `json:"driving_accepts"`
	QueuedOnly          bool `json:"queued_only"`
	Promoted            bool `json:"promoted"`
	AuthPending         int  `json:"auth_pending"`
	PermissionErrors    int  `json:"permission_errors"`
	PermissionYields    int  `json:"permission_yields"`
	PageCaptures        int  `json:"page_captures"`
	DownloadStarts      int  `json:"download_starts"`
	DownloadCompletions int  `json:"download_completions"`
	ModelRequests       int  `json:"model_requests"`
	ModelDecisions      int  `json:"model_decisions"`

	// A hold is what the browser reported at one moment. The latest one can
	// precede a drive, so it does not say why the work stopped.
	QueueHolds       int    `json:"queue_holds"`
	LatestHoldReason string `json:"latest_hold_reason,omitempty"`
}

type queueSummary struct {
	Offers           int `json:"offers"`
	Reoffers         int `json:"reoffers"`
	QueuedAccepts    int `json:"queued_accepts"`
	DrivingAccepts   int `json:"driving_accepts"`
	PermissionYields int `json:"permission_yields"`
	QueueHolds       int `json:"queue_holds"`
	AuthPending      int `json:"auth_pending"`
	AuthReturns      int `json:"auth_returns"`
	ModelRequests    int `json:"model_requests"`
	ModelDecisions   int `json:"model_decisions"`

	// Count works separately so one busy job cannot mask a stalled queue.
	WithQueuedAccept    int `json:"with_queued_accept"`
	WithDrivingAccept   int `json:"with_driving_accept"`
	WithQueueHold       int `json:"with_queue_hold"`
	QueuedOnly          int `json:"queued_only"`
	QueuedOnlyReoffered int `json:"queued_only_reoffered"`
	Promoted            int `json:"promoted"`
	Reoffered           int `json:"reoffered"`
	RepeatedReturns     int `json:"repeated_returns"`
	PermissionStops     int `json:"permission_stops"`
	WithPageCapture     int `json:"with_page_capture"`
	WithDownload        int `json:"with_download"`
	WithModelDecision   int `json:"with_model_decision"`
}

func (s *queueSummary) add(r *Result) {
	q := r.BrowserQueue
	s.Offers += q.Offers
	s.Reoffers += q.Reoffers
	s.QueuedAccepts += q.QueuedAccepts
	s.DrivingAccepts += q.DrivingAccepts
	s.PermissionYields += q.PermissionYields
	s.QueueHolds += q.QueueHolds
	if q.QueueHolds > 0 {
		s.WithQueueHold++
	}
	if q.DrivingAccepts > 0 {
		s.WithDrivingAccept++
	}
	s.AuthPending += q.AuthPending
	s.AuthReturns += r.AuthReturns
	s.ModelRequests += q.ModelRequests
	s.ModelDecisions += q.ModelDecisions
	if q.ModelDecisions > 0 {
		s.WithModelDecision++
	}
	if q.QueuedAccepts > 0 {
		s.WithQueuedAccept++
	}
	if q.QueuedOnly {
		s.QueuedOnly++
		if q.Reoffers > 0 {
			s.QueuedOnlyReoffered++
		}
	}
	if q.Promoted {
		s.Promoted++
	}
	if q.Reoffers > 0 {
		s.Reoffered++
	}
	if r.AuthReturns > 1 {
		s.RepeatedReturns++
	}
	if r.PermissionError != "" {
		s.PermissionStops++
	}
	if q.PageCaptures > 0 {
		s.WithPageCapture++
	}
	if q.DownloadCompletions > 0 {
		s.WithDownload++
	}
}
