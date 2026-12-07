package graph

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aangwijaya/talent-scout-server/internal/config"
	"github.com/aangwijaya/talent-scout-server/internal/domain"
	"github.com/aangwijaya/talent-scout-server/internal/llm"
)

// A judge that is truncated twice must not end the interview: the runner retries
// truncation once, then the gate continues with its default verdict.
func TestJudgeTruncatedTwiceContinuesWithDefaultVerdict(t *testing.T) {
	st, sess := seedGraphSession(t)
	var judgeCalls int
	client := &stubClient{chat: func(req llm.Request) (llm.Response, error) {
		if req.Node == "judge" {
			judgeCalls++
			return llm.Response{}, llm.ErrTruncated
		}
		return llm.Response{Content: FakeReplies[req.Node]}, nil
	}}
	manager, _ := newTestManager(t, st, client)
	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)
	if _, err := manager.SubmitAnswer(context.Background(), sess, "A thin answer."); err != nil {
		t.Fatalf("SubmitAnswer: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	if judgeCalls != 2 {
		t.Errorf("judge calls = %d, want 2 (one truncation retry)", judgeCalls)
	}
	fresh, _ := st.GetSession(context.Background(), sess.ID)
	if fresh.Status == domain.SessionStatusCompleted {
		t.Errorf("session status = %q, want the interview to continue", fresh.Status)
	}
	if hasSessionEnded(t, st, sess.ID) {
		t.Error("session ended after a truncated judge; it should continue with the default verdict")
	}
	for _, event := range sessionEvents(t, st, sess.ID) {
		if event.Type == EventRunFailed {
			t.Error("run.failed emitted after a truncated judge")
		}
	}
	if got := nodeCompletedPayload(t, sessionEvents(t, st, sess.ID), "guard").OutputSummary; got == "" {
		t.Error("guard did not run after the default judge verdict")
	}
}

// Every non-streaming node the issue names must retry a truncated reply once,
// then succeed on the second attempt without failing the run.
func TestRunnerRetriesTruncatedNodeOnce(t *testing.T) {
	for _, nodeID := range []string{"planner", "scorer", "authenticity", "fluency"} {
		t.Run(nodeID, func(t *testing.T) {
			runner, st, ctx := newRunner(t)
			var calls int
			runner.llm = &stubClient{chat: func(req llm.Request) (llm.Response, error) {
				calls++
				if calls == 1 {
					return llm.Response{}, llm.ErrTruncated
				}
				return llm.Response{Content: `{"ok":true}`}, nil
			}}

			resp, err := runner.RunLLMNode(ctx, nodeID, 1, llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "go"}},
			}, "", nil)
			if err != nil {
				t.Fatalf("RunLLMNode(%s): %v", nodeID, err)
			}
			if calls != 2 {
				t.Errorf("%s calls = %d, want 2", nodeID, calls)
			}
			if resp.Content != `{"ok":true}` {
				t.Errorf("%s content = %q, want the retry's reply", nodeID, resp.Content)
			}

			events, err := st.ListNodeEvents(ctx, runner.RunID(), 0)
			if err != nil {
				t.Fatalf("ListNodeEvents: %v", err)
			}
			wantTypes := []string{EventNodeStarted, EventNodeFailed, EventNodeStarted, EventNodeCompleted}
			if len(events) != len(wantTypes) {
				t.Fatalf("%s event types = %v, want %v", nodeID, eventTypes(t, st, runner.RunID()), wantTypes)
			}
			for i, want := range wantTypes {
				if events[i].Type != want {
					t.Errorf("%s event[%d] = %q, want %q", nodeID, i, events[i].Type, want)
				}
			}
			var failed NodeFailed
			if err := json.Unmarshal(events[1].Payload, &failed); err != nil {
				t.Fatalf("unmarshal node.failed: %v", err)
			}
			if !failed.WillRetry {
				t.Errorf("%s node.failed will_retry = false, want true for the truncation retry", nodeID)
			}
			if failed.Error != "truncated" {
				t.Errorf("%s node.failed error = %q, want truncated", nodeID, failed.Error)
			}
		})
	}
}

// The runner applies a node's optional timeout_seconds and falls back to the
// shared default when the node does not set one.
func TestRunnerAppliesPerNodeTimeout(t *testing.T) {
	runner, _, ctx := newRunner(t)
	models := testModels()
	models.Nodes["judge"] = config.Node{
		Model:          "deepseek/deepseek-v4.1-flash",
		MaxTokens:      200,
		TimeoutSeconds: 90,
	}
	runner.models = models

	var got time.Duration
	runner.llm = &stubClient{chat: func(req llm.Request) (llm.Response, error) {
		got = req.Timeout
		return llm.Response{Content: `{"verdict":"sufficient","reason":"ok","missing":[]}`}, nil
	}}

	if _, err := runner.RunLLMNode(ctx, "judge", 1, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "verdict"}},
	}, "", nil); err != nil {
		t.Fatalf("RunLLMNode(judge): %v", err)
	}
	if got != 90*time.Second {
		t.Errorf("judge timeout = %s, want 90s", got)
	}

	if _, err := runner.RunLLMNode(ctx, "planner", 1, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "plan"}},
	}, "", nil); err != nil {
		t.Fatalf("RunLLMNode(planner): %v", err)
	}
	if got != 30*time.Second {
		t.Errorf("planner timeout = %s, want the shared default 30s", got)
	}
}
