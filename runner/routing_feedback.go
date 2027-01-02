package runner

// The runner records provider/work-type observations over HTTP rather than
// writing a posterior store directly. Recording is best-effort: failures never
// affect the session's terminal status.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	routingFeedbackTimeout = 10 * time.Second
	// maxExpectedCostUsd mirrors MAX_EXPECTED_COST in
	// donmai-libraries/packages/core/src/routing/reward.ts.
	maxExpectedCostUsd = 5.0
)

// routingFeedbackBody is the routing observation sent to the feedback handler.
type routingFeedbackBody struct {
	Provider        string  `json:"provider"`
	WorkType        string  `json:"workType"`
	Reward          float64 `json:"reward"`
	IssueIdentifier string  `json:"issueIdentifier,omitempty"`
	TaskCompleted   bool    `json:"taskCompleted"`
	PRCreated       bool    `json:"prCreated"`
	QAResult        string  `json:"qaResult"`
	TotalCostUsd    float64 `json:"totalCostUsd"`
	WallClockMs     int64   `json:"wallClockMs"`
}

type routingRewardWeights struct {
	completed float64
	pr        float64
	qa        float64
}

// routingRewardRoleRepresentative maps a work-type role to the built-in
// name whose weights row scores an organisation-defined name carrying
// that role: inflight work earns the development row, review work the qa
// row, intake work the research row. Terminal work and an absent or
// unrecognised role fall through to the empty string, which has no row,
// so the caller applies the historical 0.5 / 0.2 / 0.3 default. The
// literals are the contract — they must match the WorkTypeRole constants
// above.
func routingRewardRoleRepresentative(role string) string {
	switch WorkTypeRole(role) {
	case WorkTypeRoleInflight:
		return WorkTypeDevelopmentStr
	case WorkTypeRoleReview:
		return WorkTypeQAStr
	case WorkTypeRoleIntake:
		return WorkTypeResearch
	default:
		return ""
	}
}

var routingRewardByWorkType = map[string]routingRewardWeights{
	WorkTypeDevelopmentStr:           {0.5, 0.2, 0.3},
	WorkTypeInflight:                 {0.5, 0.2, 0.3},
	WorkTypeMerge:                    {0.5, 0.2, 0.3},
	WorkTypeQAStr:                    {0.7, 0, 0.3},
	WorkTypeAcceptance:               {0.7, 0, 0.3},
	WorkTypeResearch:                 {1, 0, 0},
	WorkTypeBacklogCreation:          {1, 0, 0},
	WorkTypeBacklogGroomer:           {1, 0, 0},
	WorkTypeRefinement:               {1, 0, 0},
	WorkTypeRefinementCoordination:   {1, 0, 0},
	WorkTypeSecurity:                 {1, 0, 0},
	WorkTypeImprovementLoop:          {1, 0, 0},
	WorkTypeOutcomeAuditor:           {1, 0, 0},
	WorkTypeGAReadiness:              {1, 0, 0},
	WorkTypeDocumentationSteward:     {1, 0, 0},
	WorkTypeOperationalScannerVercel: {1, 0, 0},
	WorkTypeOperationalScannerAudit:  {1, 0, 0},
	WorkTypeOperationalScannerCI:     {1, 0, 0},
	WorkTypeCoordination:             {1, 0, 0},
	WorkTypeInflightCoordination:     {1, 0, 0},
}

// computeRoutingReward scores a session using completion / PR / QA-pass weights:
//   - development, inflight, merge: 0.5 / 0.2 / 0.3 (PR-producing work).
//   - qa, acceptance: 0.7 / 0 / 0.3 (verdict work, no PR required).
//   - research, backlog-creation, backlog-groomer, refinement,
//     refinement-coordination, security, improvement-loop, outcome-auditor,
//     ga-readiness, documentation-steward, operational-scanner-vercel,
//     operational-scanner-audit, operational-scanner-ci, coordination,
//     inflight-coordination: 1 / 0 / 0 (completion is the deliverable).
//   - unknown types: the weights row of the role's representative built-in
//     (inflight -> development, review -> qa, intake -> research,
//     terminal or absent role -> the 0.5 / 0.2 / 0.3 default) for backwards
//     compatibility.
//
// Non-PR work moves PR credit to completion; work without a QA verdict also
// moves QA credit to completion. Subtract 0.1 * min(cost / $5, 1), then clamp
// to [0,1], regardless of work type.
func computeRoutingReward(workType, workTypeRole string, taskCompleted, prCreated bool, qaResult string, totalCostUsd float64) float64 {
	weights, ok := routingRewardByWorkType[workType]
	if !ok {
		weights, ok = routingRewardByWorkType[routingRewardRoleRepresentative(workTypeRole)]
		if !ok {
			weights = routingRewardWeights{0.5, 0.2, 0.3}
		}
	}
	reward := 0.0
	if taskCompleted {
		reward += weights.completed
	}
	if prCreated {
		reward += weights.pr
	}
	if qaResult == "passed" {
		reward += weights.qa
	}
	reward -= 0.1 * math.Min(totalCostUsd/maxExpectedCostUsd, 1)
	return math.Max(0, math.Min(1, reward))
}

// recordRoutingFeedback POSTs a routing observation for a finished session so
// the platform updates the donmai provider×workType posterior store. Best-effort
// and non-blocking by contract — it must never fail the terminal flow.
func (r *Runner) recordRoutingFeedback(parentCtx context.Context, qw QueuedWork, res *Result) {
	if os.Getenv("ROUTING_RECORDER_ENABLED") == "false" {
		return
	}
	// Attribution follows the once-admitted runtime selection carried on the
	// result. Re-reading legacy profile fallbacks here could disagree with a
	// posterior-selected provider or a canonical explicit harness.
	provider := string(res.ProviderName)
	workType := qw.WorkType
	// The arm key is (provider, workType); skip when either is missing, or when
	// we lack the platform coordinates to post.
	if provider == "" || workType == "" || qw.SessionID == "" || qw.PlatformURL == "" || qw.AuthToken == "" {
		return
	}

	qaResult := cmp.Or(res.WorkResult, "unknown")
	if qw.answerOnly {
		qaResult = cmp.Or(qw.answerVerdict(res), "unknown")
	} else if res.Status == "failed" && qw.followUpRejects(res) {
		qaResult = "failed"
	}
	var totalCost float64
	if res.Cost != nil {
		totalCost = res.Cost.TotalCostUsd
	}
	var wallClockMs int64
	if res.FinishedAt > 0 && res.StartedAt > 0 && res.FinishedAt >= res.StartedAt {
		wallClockMs = res.FinishedAt - res.StartedAt
	}
	taskCompleted := res.Status == "completed"
	prCreated := res.PullRequestURL != ""

	body := routingFeedbackBody{
		Provider:        provider,
		WorkType:        workType,
		Reward:          computeRoutingReward(workType, qw.WorkTypeRole, taskCompleted, prCreated, qaResult, totalCost),
		IssueIdentifier: res.IssueIdentifier,
		TaskCompleted:   taskCompleted,
		PRCreated:       prCreated,
		QAResult:        qaResult,
		TotalCostUsd:    totalCost,
		WallClockMs:     wallClockMs,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		r.logger.Warn("routing-feedback: marshal failed (non-fatal)", "err", err)
		return
	}

	// Detached timeout that still honours a hard parent cancel.
	ctx, cancel := context.WithTimeout(context.Background(), routingFeedbackTimeout)
	defer cancel()
	go func() {
		select {
		case <-parentCtx.Done():
			cancel()
		case <-ctx.Done():
		}
	}()

	url := strings.TrimRight(qw.PlatformURL, "/") + "/api/sessions/" + qw.SessionID + "/routing-feedback"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		r.logger.Warn("routing-feedback: build request failed (non-fatal)", "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+qw.AuthToken)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		r.logger.Warn("routing-feedback: POST failed (non-fatal)", "sessionId", qw.SessionID, "err", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		r.logger.Warn("routing-feedback: non-2xx (non-fatal)",
			"sessionId", qw.SessionID, "status", resp.StatusCode)
		return
	}
	r.logger.Debug("routing-feedback: recorded",
		"sessionId", qw.SessionID, "provider", provider, "workType", workType, "reward", body.Reward)
}
