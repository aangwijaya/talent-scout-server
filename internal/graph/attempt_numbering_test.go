package graph

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/aangwijaya/talent-scout-server/internal/domain"
	"github.com/aangwijaya/talent-scout-server/internal/llm"
)

// eventAttempts returns the attempt numbers of every node.started for nodeID,
// in event order.
func eventAttempts(t *testing.T, events []domain.NodeEvent, nodeID string) []int {
	t.Helper()
	var out []int
	for _, event := range events {
		if event.Type != EventNodeStarted || event.NodeID == nil || *event.NodeID != nodeID || event.Attempt == nil {
			continue
		}
		out = append(out, *event.Attempt)
	}
	return out
}

// A scorer that is truncated once, then fails evidence_check once, must continue
// from the attempt number the runner actually emitted. The truncation retry is
// attempt 2; the evidence retry must be attempt 3, never a second attempt 2.
func TestScorerEvidenceRetryContinuesAttemptNumbers(t *testing.T) {
	st, sess := seedGraphSession(t)
	answers := []string{
		"I moved the state into a separate store so each page stayed small and easy to test.",
		"Props were crossing four layers, and I explained the tradeoff to the team before we changed it.",
		"I moved the state into a separate store so each page stayed small and easy to test.",
	}
	const invalidScores = `{"scores":[
		{"rubric_key":"frontend_depth","score":4,"rationale":"x","evidence":[{"message_id":"m1","quote":"this quote is not in any answer"}]},
		{"rubric_key":"system_design","score":3,"rationale":"x","evidence":[{"message_id":"m2","quote":"this quote is not in any answer"}]},
		{"rubric_key":"testing_quality","score":4,"rationale":"x","evidence":[{"message_id":"m1","quote":"this quote is not in any answer"}]},
		{"rubric_key":"communication","score":4,"rationale":"x","evidence":[{"message_id":"m2","quote":"this quote is not in any answer"}]}
	]}`
	var scorerCalls int
	client := &stubClient{
		stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
			content := FakeReplies[req.Node]
			if onDelta != nil {
				_ = onDelta(content)
			}
			return llm.Response{Content: content}, nil
		},
		chat: func(req llm.Request) (llm.Response, error) {
			switch req.Node {
			case "judge":
				return sufficientJudgeReply()
			case "scorer":
				scorerCalls++
				switch scorerCalls {
				case 1:
					return llm.Response{}, llm.ErrTruncated
				case 2:
					return llm.Response{Content: invalidScores}, nil
				default:
					return llm.Response{Content: FakeReplies["scorer"]}, nil
				}
			default:
				return llm.Response{Content: FakeReplies[req.Node]}, nil
			}
		},
	}
	manager := scoringManager(t, st, client, 15)
	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)
	finishWithAnswers(t, manager, sess, answers...)

	if scorerCalls != 3 {
		t.Fatalf("scorer calls = %d, want 3 (truncated, rejected, valid)", scorerCalls)
	}

	events := sessionEvents(t, st, sess.ID)
	if got, want := eventAttempts(t, events, "scorer"), []int{1, 2, 3}; !slices.Equal(got, want) {
		t.Errorf("scorer node.started attempts = %v, want %v (no attempt may repeat)", got, want)
	}

	var retries []LoopRetry
	for _, event := range events {
		if event.Type != EventLoopRetry || event.NodeID == nil || *event.NodeID != "scorer" {
			continue
		}
		var payload LoopRetry
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("unmarshal loop.retry: %v", err)
		}
		retries = append(retries, payload)
	}
	if len(retries) != 1 {
		t.Fatalf("scorer loop.retry events = %d, want 1", len(retries))
	}
	// The truncation retry pushed the attempt number to 2, so the two remaining
	// evidence rounds end at attempt 4 even though this round succeeds at 3.
	if retries[0].Attempt != 3 || retries[0].MaxAttempts != 4 {
		t.Errorf("scorer loop.retry = attempt %d / max %d, want 3 / 4", retries[0].Attempt, retries[0].MaxAttempts)
	}
}

// The evidence-check budget counts evidence rounds, not attempt numbers: a
// truncation retry spends an attempt number but not an evidence round. After a
// truncated attempt 1, round 1 is attempt 2; the remaining two rounds are
// attempts 3 and 4, and the last loop.retry advertises attempt 4 as the end of
// the budget. After round 3 fails there is no further retry and the criterion is
// needs_manual. Every attempt number stays unique.
func TestScorerEvidenceBudgetCountsRoundsNotTruncationRetries(t *testing.T) {
	st, sess := seedGraphSession(t)
	answers := []string{
		"I moved the state into a separate store so each page stayed small and easy to test.",
		"Props were crossing four layers, and I explained the tradeoff to the team before we changed it.",
		"I moved the state into a separate store so each page stayed small and easy to test.",
	}
	const invalidScores = `{"scores":[
		{"rubric_key":"frontend_depth","score":4,"rationale":"x","evidence":[{"message_id":"m1","quote":"this quote is not in any answer"}]},
		{"rubric_key":"system_design","score":3,"rationale":"x","evidence":[{"message_id":"m2","quote":"this quote is not in any answer"}]},
		{"rubric_key":"testing_quality","score":4,"rationale":"x","evidence":[{"message_id":"m1","quote":"this quote is not in any answer"}]},
		{"rubric_key":"communication","score":4,"rationale":"x","evidence":[{"message_id":"m2","quote":"this quote is not in any answer"}]}
	]}`
	var scorerCalls int
	client := &stubClient{
		stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
			content := FakeReplies[req.Node]
			if onDelta != nil {
				_ = onDelta(content)
			}
			return llm.Response{Content: content}, nil
		},
		chat: func(req llm.Request) (llm.Response, error) {
			switch req.Node {
			case "judge":
				return sufficientJudgeReply()
			case "scorer":
				scorerCalls++
				if scorerCalls == 1 {
					return llm.Response{}, llm.ErrTruncated
				}
				return llm.Response{Content: invalidScores}, nil
			default:
				return llm.Response{Content: FakeReplies[req.Node]}, nil
			}
		},
	}
	manager := scoringManager(t, st, client, 15)
	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)
	finishWithAnswers(t, manager, sess, answers...)

	if scorerCalls != 4 {
		t.Fatalf("scorer calls = %d, want 4 (truncated attempt + three evidence rounds)", scorerCalls)
	}

	events := sessionEvents(t, st, sess.ID)
	if got, want := eventAttempts(t, events, "scorer"), []int{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Errorf("scorer node.started attempts = %v, want %v (every attempt number unique)", got, want)
	}

	var retries []LoopRetry
	for _, event := range events {
		if event.Type != EventLoopRetry || event.NodeID == nil || *event.NodeID != "scorer" {
			continue
		}
		var payload LoopRetry
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("unmarshal loop.retry: %v", err)
		}
		retries = append(retries, payload)
	}
	if len(retries) != 2 {
		t.Fatalf("scorer loop.retry events = %d, want 2 (none after the final round)", len(retries))
	}
	for i, want := range []LoopRetry{
		{Attempt: 3, MaxAttempts: 4, Reason: "quote_not_found"},
		{Attempt: 4, MaxAttempts: 4, Reason: "quote_not_found"},
	} {
		if retries[i].Attempt != want.Attempt || retries[i].MaxAttempts != want.MaxAttempts || retries[i].Reason != want.Reason {
			t.Errorf("loop.retry[%d] = attempt %d / max %d / %s, want attempt %d / max %d / %s",
				i, retries[i].Attempt, retries[i].MaxAttempts, retries[i].Reason, want.Attempt, want.MaxAttempts, want.Reason)
		}
	}

	system := scorerScores(t, st, sess.ApplicationID)["system_design"]
	if system.Status != domain.ScoreStatusNeedsManual {
		t.Errorf("system_design status = %q, want needs_manual after the final round", system.Status)
	}
}

// A planner that is truncated once, then rejected by plan_check once, must
// continue its plan_check attempts from the number the runner emitted: planner
// starts 1, 2, 3 and plan_check starts 2, 3, never a repeated attempt.
func TestPlannerPlanCheckRetryContinuesAttemptNumbers(t *testing.T) {
	st, sess := seedGraphSession(t)
	var plannerCalls int
	client := &stubClient{chat: func(req llm.Request) (llm.Response, error) {
		if req.Node != "planner" {
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
		plannerCalls++
		switch plannerCalls {
		case 1:
			return llm.Response{}, llm.ErrTruncated
		case 2:
			return llm.Response{Content: `{"topics":[]}`}, nil
		default:
			return llm.Response{Content: FakeReplies["planner"]}, nil
		}
	}}
	manager, _ := newTestManager(t, st, client)
	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	if plannerCalls != 3 {
		t.Fatalf("planner calls = %d, want 3 (truncated, rejected, valid)", plannerCalls)
	}

	events := sessionEvents(t, st, sess.ID)
	if got, want := eventAttempts(t, events, "planner"), []int{1, 2, 3}; !slices.Equal(got, want) {
		t.Errorf("planner node.started attempts = %v, want %v", got, want)
	}
	if got, want := eventAttempts(t, events, "plan_check"), []int{2, 3}; !slices.Equal(got, want) {
		t.Errorf("plan_check node.started attempts = %v, want %v (continue from the emitted planner attempt)", got, want)
	}

	var retries []LoopRetry
	for _, event := range events {
		if event.Type != EventLoopRetry || event.NodeID == nil || *event.NodeID != "planner" {
			continue
		}
		var payload LoopRetry
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("unmarshal loop.retry: %v", err)
		}
		retries = append(retries, payload)
	}
	if len(retries) != 1 {
		t.Fatalf("planner loop.retry events = %d, want 1", len(retries))
	}
	if retries[0].Attempt != 3 || retries[0].MaxAttempts != 3 || retries[0].Reason != "invalid_plan" {
		t.Errorf("planner loop.retry = %+v, want invalid_plan attempt 3 / max 3", retries[0])
	}
}

// A planner that is still truncated after its one retry must offer the
// applicant's manual retry instead of ending the run: a retryable session error
// with code llm_unavailable, and the session stays active.
func TestPlannerTruncatedTwiceOffersApplicantRetry(t *testing.T) {
	st, sess := seedGraphSession(t)
	client := &stubClient{chat: func(req llm.Request) (llm.Response, error) {
		if req.Node == "planner" {
			return llm.Response{}, llm.ErrTruncated
		}
		return llm.Response{Content: FakeReplies[req.Node]}, nil
	}}
	manager, _ := newTestManager(t, st, client)
	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	var sawRetryable bool
	for _, event := range sessionEvents(t, st, sess.ID) {
		var payload ErrorEvent
		switch event.Type {
		case EventError:
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatalf("unmarshal error event: %v", err)
			}
			sawRetryable = payload.Retryable && payload.Code == "llm_unavailable"
		case EventRunFailed:
			t.Errorf("run.failed emitted after a truncated planner that should offer a manual retry: %s", event.Payload)
		}
	}
	if !sawRetryable {
		t.Error("no retryable llm_unavailable error for the truncated planner")
	}
	if hasSessionEnded(t, st, sess.ID) {
		t.Error("session ended instead of waiting for POST /retry")
	}
	fresh, _ := st.GetSession(context.Background(), sess.ID)
	if fresh.Status != domain.SessionStatusActive {
		t.Errorf("session status = %q, want active", fresh.Status)
	}
}
