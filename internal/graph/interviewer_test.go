package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aangwijaya/talent-scout-server/internal/config"
	"github.com/aangwijaya/talent-scout-server/internal/domain"
	"github.com/aangwijaya/talent-scout-server/internal/llm"
	"github.com/aangwijaya/talent-scout-server/internal/session"
)

func TestInterviewerReplyEndsAtFirstQuestion(t *testing.T) {
	tests := []struct {
		name     string
		streamed []string
		want     string
	}{
		{
			name: "two questions keep only the first",
			streamed: []string{
				"Tell me about a feature you shipped",
				". What did you measure",
				"? And why did that matter?",
			},
			want: "Tell me about a feature you shipped. What did you measure?",
		},
		{
			name:     "single question is unchanged",
			streamed: []string{"What did you measure before and after?"},
			want:     "What did you measure before and after?",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, sess := seedGraphSession(t)
			client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
				if req.Node != "interviewer" {
					return llm.Response{Content: FakeReplies[req.Node]}, nil
				}
				for _, delta := range tc.streamed {
					if err := onDelta(delta); err != nil {
						return llm.Response{}, err
					}
				}
				return llm.Response{Content: strings.Join(tc.streamed, "")}, nil
			}}
			manager, _ := newTestManager(t, st, client)
			events, cancel := manager.bus.SubscribeSession(sess.ID)
			defer cancel()

			if err := manager.Start(context.Background(), sess); err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitIdle(t, manager, sess.ID)

			messages, _ := st.ListMessagesBySession(context.Background(), sess.ID, false)
			if len(messages) != 1 || messages[0].Content != tc.want {
				t.Fatalf("messages = %+v, want one assistant message %q", messages, tc.want)
			}
			if got := collectedInterviewerDeltas(t, events); got != tc.want {
				t.Errorf("streamed text = %q, want %q", got, tc.want)
			}

			for _, event := range sessionEvents(t, st, sess.ID) {
				if event.Type == EventNodeFailed && event.NodeID != nil && *event.NodeID == "interviewer" {
					t.Errorf("interviewer emitted node.failed: %s", event.Payload)
				}
			}
		})
	}
}

// A reply stopped by the first-question guard is a complete interviewer turn:
// the usage the client read before stopping must reach node.completed and the
// run totals instead of being recorded as zero tokens.
func TestStoppedInterviewerReplyRecordsUsage(t *testing.T) {
	st, sess := seedGraphSession(t)
	want := llm.Usage{PromptTokens: 11, CompletionTokens: 7}
	client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
		if req.Node != "interviewer" {
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
		if err := onDelta("Tell me about a project? And then what happened?"); err != nil {
			return llm.Response{Content: "Tell me about a project?", Usage: want}, err
		}
		return llm.Response{Content: "Tell me about a project? And then what happened?", Usage: want}, nil
	}}
	manager, _ := newTestManager(t, st, client)

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	var completed *NodeCompleted
	for _, event := range sessionEvents(t, st, sess.ID) {
		if event.Type != EventNodeCompleted || event.NodeID == nil || *event.NodeID != "interviewer" {
			continue
		}
		var payload NodeCompleted
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("decode node.completed: %v", err)
		}
		completed = &payload
	}
	if completed == nil {
		t.Fatal("no interviewer node.completed event")
	}
	if completed.TokensIn != want.PromptTokens || completed.TokensOut != want.CompletionTokens {
		t.Errorf("interviewer tokens = %d/%d, want %d/%d", completed.TokensIn, completed.TokensOut, want.PromptTokens, want.CompletionTokens)
	}
	if completed.CostUSD <= 0 {
		t.Errorf("interviewer cost = %v, want positive", completed.CostUSD)
	}
}

// A rejected or truncated interviewer attempt is still a paid model call. Its
// prompt and completion tokens must reach node.completed, not vanish because the
// reply was not shown.
func TestRejectedInterviewerAttemptsRecordUsage(t *testing.T) {
	tests := []struct {
		name string
		fail func(onDelta func(string) error) (llm.Response, error)
	}{
		{
			name: "truncated",
			fail: func(onDelta func(string) error) (llm.Response, error) {
				_ = onDelta("A partial question that stops?")
				return llm.Response{Content: "A partial question that stops?", Usage: llm.Usage{PromptTokens: 5, CompletionTokens: 3}}, llm.ErrTruncated
			},
		},
		{
			name: "rejected",
			fail: func(onDelta func(string) error) (llm.Response, error) {
				_ = onDelta("The judge feedback says the answer was thin?")
				return llm.Response{Content: "The judge feedback says the answer was thin?", Usage: llm.Usage{PromptTokens: 5, CompletionTokens: 3}}, nil
			},
		},
	}
	const retryUsagePrompt, retryUsageCompletion = 7, 4
	const retryQuestion = "What did you measure before and after?"

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, sess := seedGraphSession(t)
			var calls int
			client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
				if req.Node != "interviewer" {
					return llm.Response{Content: FakeReplies[req.Node]}, nil
				}
				calls++
				if calls == 1 {
					return tc.fail(onDelta)
				}
				_ = onDelta(retryQuestion)
				return llm.Response{Content: retryQuestion, Usage: llm.Usage{PromptTokens: retryUsagePrompt, CompletionTokens: retryUsageCompletion}}, nil
			}}
			manager, _ := newTestManager(t, st, client)

			if err := manager.Start(context.Background(), sess); err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitIdle(t, manager, sess.ID)

			completed := nodeCompletedPayload(t, sessionEvents(t, st, sess.ID), "interviewer")
			if completed.TokensIn != 5+retryUsagePrompt || completed.TokensOut != 3+retryUsageCompletion {
				t.Errorf("interviewer tokens = %d/%d, want %d/%d (the rejected attempt plus the retry)",
					completed.TokensIn, completed.TokensOut, 5+retryUsagePrompt, 3+retryUsageCompletion)
			}
		})
	}
}

func collectedInterviewerDeltas(t *testing.T, events <-chan domain.NodeEvent) string {
	t.Helper()
	var b strings.Builder
	for {
		select {
		case event := <-events:
			if event.Type != EventMessageDelta || event.NodeID == nil || *event.NodeID != "interviewer" {
				continue
			}
			var payload MessageDelta
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatalf("decode message.delta: %v", err)
			}
			b.WriteString(payload.Delta)
		default:
			return b.String()
		}
	}
}

// A truncated reply is never shown: its buffered deltas are dropped, the node
// retries once, and the retry's valid question is what the applicant sees.
func TestInterviewerTruncatedSendsNoDeltasThenRetryQuestion(t *testing.T) {
	st, sess := seedGraphSession(t)
	const retryQuestion = "What did you measure before and after?"
	var calls int
	client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
		if req.Node != "interviewer" {
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
		calls++
		if calls == 1 {
			_ = onDelta("The judge feedback says the answer was thin. Draft:")
			return llm.Response{Content: "The judge feedback says the answer was thin. Draft:"}, llm.ErrTruncated
		}
		if err := onDelta(retryQuestion); err != nil {
			return llm.Response{}, err
		}
		return llm.Response{Content: retryQuestion}, nil
	}}
	manager, _ := newTestManager(t, st, client)
	events, cancel := manager.bus.SubscribeSession(sess.ID)
	defer cancel()

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	if calls != 2 {
		t.Errorf("interviewer calls = %d, want 2", calls)
	}
	failures := nodeFailedPayloads(t, st, sess.ID, "interviewer")
	if len(failures) != 1 || failures[0].Error != "truncated" || !failures[0].WillRetry {
		t.Errorf("interviewer node.failed = %+v, want one truncated/will_retry=true event", failures)
	}
	if got := collectedInterviewerDeltas(t, events); got != retryQuestion {
		t.Errorf("streamed text = %q, want only the retry question %q", got, retryQuestion)
	}
	messages, _ := st.ListMessagesBySession(context.Background(), sess.ID, false)
	if len(messages) != 1 || messages[0].Content != retryQuestion {
		t.Fatalf("messages = %+v, want only the retry question", messages)
	}
	if hasSessionEnded(t, st, sess.ID) {
		t.Error("session ended after a truncated interviewer reply")
	}
}

// A reply that is still truncated on the retry falls back to the topic's
// planned question instead of showing the partial text or ending the run.
func TestInterviewerTruncatedTwiceUsesFallback(t *testing.T) {
	st, sess := seedGraphSession(t)
	const fallback = "Walk me through a frontend performance problem you solved and how you measured it?"
	client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
		if req.Node != "interviewer" {
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
		_ = onDelta("Partial internal text the applicant must never see")
		return llm.Response{Content: "Partial internal text the applicant must never see"}, llm.ErrTruncated
	}}
	manager, _ := newTestManager(t, st, client)
	events, cancel := manager.bus.SubscribeSession(sess.ID)
	defer cancel()

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	got := collectedInterviewerDeltas(t, events)
	if got != fallback {
		t.Errorf("streamed text = %q, want the planned fallback question %q", got, fallback)
	}
	if strings.Contains(got, "Partial internal text") {
		t.Error("the truncated text reached the applicant")
	}
	messages, _ := st.ListMessagesBySession(context.Background(), sess.ID, false)
	if len(messages) != 1 || messages[0].Content != fallback {
		t.Fatalf("messages = %+v, want the fallback question", messages)
	}
	if hasSessionEnded(t, st, sess.ID) {
		t.Error("session ended instead of using the fallback question")
	}
}

// Internal judge/instruction text in a reply fails the shape check: it is
// retried once, then replaced by the fallback, never shown to the applicant.
func TestInterviewerRejectsInternalText(t *testing.T) {
	st, sess := seedGraphSession(t)
	replies := []string{
		"The judge feedback says the answer was thin. Ask one follow-up about metrics?",
		"Draft: What did you measure before and after?",
	}
	var calls int
	client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
		if req.Node != "interviewer" {
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
		reply := replies[calls]
		calls++
		_ = onDelta(reply)
		return llm.Response{Content: reply}, nil
	}}
	manager, _ := newTestManager(t, st, client)
	events, cancel := manager.bus.SubscribeSession(sess.ID)
	defer cancel()

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	if calls != 2 {
		t.Errorf("interviewer calls = %d, want 2 (one retry)", calls)
	}
	failures := nodeFailedPayloads(t, st, sess.ID, "interviewer")
	if len(failures) != 1 || failures[0].Error != "reply_rejected" || !failures[0].WillRetry {
		t.Errorf("interviewer node.failed = %+v, want one reply_rejected/will_retry=true event", failures)
	}
	got := collectedInterviewerDeltas(t, events)
	for _, reply := range replies {
		if strings.Contains(got, reply) {
			t.Errorf("internal reply %q reached the applicant", reply)
		}
	}
	messages, _ := st.ListMessagesBySession(context.Background(), sess.ID, false)
	if len(messages) != 1 {
		t.Fatalf("messages = %+v, want one fallback message", messages)
	}
	for _, marker := range []string{"judge", "feedback", "draft:", "Ask "} {
		if strings.Contains(strings.ToLower(messages[0].Content), strings.ToLower(marker)) {
			t.Errorf("stored message contains internal marker %q: %q", marker, messages[0].Content)
		}
	}
}

// A cancelled parent (an external finish or shutdown) must not emit a
// will_retry=true node.failed and a new node.started for the interviewer. The
// closing node.failed is persisted through terminalContext even though the
// request context is already cancelled.
func TestCancelledInterviewerRetryPersistsTerminalFailureWithoutRetryPair(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
		cancel()
		reply := "The judge feedback says the answer was thin?"
		_ = onDelta(reply)
		return llm.Response{Content: reply}, nil
	}}
	runner, mem := newCancelAwareRunner(t, client)

	if _, err := runner.streamInterviewer(ctx, 1, []llm.Message{{Role: llm.RoleUser, Content: "ask"}}, "opening", domain.NewID(), fallbackInterviewerQuestion); err == nil {
		t.Fatal("streamInterviewer succeeded, want the cancelled call to fail")
	}

	events, err := mem.ListNodeEvents(context.Background(), runner.RunID(), 0)
	if err != nil {
		t.Fatalf("ListNodeEvents: %v", err)
	}
	if len(events) != 2 || events[0].Type != EventNodeStarted || events[1].Type != EventNodeFailed {
		t.Fatalf("events = %v, want [node.started node.failed]", eventTypes(t, mem, runner.RunID()))
	}
	var failed NodeFailed
	if err := json.Unmarshal(events[1].Payload, &failed); err != nil {
		t.Fatalf("unmarshal node.failed: %v", err)
	}
	if failed.WillRetry {
		t.Error("node.failed will_retry = true after parent context cancellation, want false")
	}
	if failed.Error != "reply_rejected" {
		t.Errorf("node.failed error = %q, want reply_rejected", failed.Error)
	}
}

// The topic's planned question is planner output derived from the untrusted CV,
// so the fallback must run it through the same reply check. An unsafe seed
// question is never sent; the fixed question is used instead.
func TestInterviewerFallbackRejectsUnsafeSeedQuestion(t *testing.T) {
	tests := []struct {
		name string
		seed string
	}{
		{name: "internal marker", seed: "What does the rubric say about this project?"},
		{name: "two questions", seed: "Why did you choose that approach? What did you measure?"},
		{name: "instruction line", seed: "Ask one follow-up about metrics?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, sess := seedGraphSession(t)
			plan := fmt.Sprintf(`{"topics":[
				{"title":"Frontend depth","goal":"Assess frontend depth.","rubric_keys":["frontend_depth"],"seed_question":%q},
				{"title":"System design","goal":"Assess system design.","rubric_keys":["system_design"],"seed_question":"How would you split a complex page into components?"},
				{"title":"Testing and communication","goal":"Assess testing.","rubric_keys":["testing_quality","communication"],"seed_question":"How do you test an interactive UI?"}
			]}`, tc.seed)
			client := &stubClient{
				stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
					if req.Node != "interviewer" {
						return llm.Response{Content: FakeReplies[req.Node]}, nil
					}
					_ = onDelta("Partial internal text the applicant must never see")
					return llm.Response{Content: "Partial internal text the applicant must never see"}, llm.ErrTruncated
				},
				chat: func(req llm.Request) (llm.Response, error) {
					if req.Node == "planner" {
						return llm.Response{Content: plan}, nil
					}
					return llm.Response{Content: FakeReplies[req.Node]}, nil
				},
			}
			manager, _ := newTestManager(t, st, client)
			events, cancel := manager.bus.SubscribeSession(sess.ID)
			defer cancel()

			if err := manager.Start(context.Background(), sess); err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitIdle(t, manager, sess.ID)

			got := collectedInterviewerDeltas(t, events)
			if got != fallbackInterviewerQuestion {
				t.Errorf("streamed text = %q, want the fixed fallback question %q", got, fallbackInterviewerQuestion)
			}
			if strings.Contains(got, tc.seed) {
				t.Errorf("unsafe seed question %q reached the applicant", tc.seed)
			}
			messages, _ := st.ListMessagesBySession(context.Background(), sess.ID, false)
			if len(messages) != 1 || messages[0].Content != fallbackInterviewerQuestion {
				t.Errorf("messages = %+v, want the fixed fallback question", messages)
			}
		})
	}
}

// The marker list lives in one place. This table names every entry explicitly
// (rather than looping over interviewerReplyMarkers), so deleting a marker from
// the list or the check shows up as a failing case instead of an empty loop.
func TestInterviewerReplyCheckRejectsInternalMarkers(t *testing.T) {
	tests := []struct {
		name  string
		reply string
	}{
		{name: "judge", reply: "Could you explain your judge process in that project?"},
		{name: "feedback", reply: "Could you explain the feedback loop in that project?"},
		{name: "draft:", reply: "Draft: could you explain the migration in that project?"},
		{name: "question mark", reply: "Keep one question mark and ask about metrics?"},
		{name: "rubric", reply: "Could you explain the rubric weighting in that project?"},
		{name: "follow-up:", reply: "Follow-up: could you explain the rollout in that project?"},
		{name: "line starting with Ask", reply: "Ask one follow-up about metrics?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkInterviewerReply(tc.reply); !errors.Is(err, errReplyShape) {
				t.Errorf("checkInterviewerReply(%q) = %v, want errReplyShape", tc.reply, err)
			}
		})
	}
}

// Pin every non-marker rule of the reply check: empty, exactly one question
// mark, and the word ceiling.
func TestInterviewerReplyCheckPinsShapeRules(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  error
	}{
		{name: "empty", reply: "   ", want: errEmptyReply},
		{name: "no question mark", reply: "Tell me about a project you shipped.", want: errReplyShape},
		{name: "two question marks", reply: "First question? And a second one?", want: errReplyShape},
		{name: "eighty words passes", reply: questionWithWords(80), want: nil},
		{name: "eighty-one words fails", reply: questionWithWords(81), want: errReplyShape},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkInterviewerReply(tc.reply)
			if tc.want == nil {
				if err != nil {
					t.Errorf("checkInterviewerReply(%d words) = %v, want nil", len(strings.Fields(tc.reply)), err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("checkInterviewerReply(%d words) = %v, want %v", len(strings.Fields(tc.reply)), err, tc.want)
			}
		})
	}
}

// questionWithWords builds a reply of exactly n words that ends in one question
// mark, so only the word count can decide the check.
func questionWithWords(n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = "word"
	}
	words[n-1] = "why?"
	return strings.Join(words, " ")
}

func wordsText(n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = "word"
	}
	return strings.Join(words, " ")
}

// The 120-word stop must still end the stream, not only trim what is stored.
func TestWordLimiterStopsTheStreamAtTheWordLimit(t *testing.T) {
	l := newWordLimiter(maxInterviewerWords)
	out, err := l.Add(wordsText(130) + " Why?")
	if !errors.Is(err, errWordLimit) {
		t.Fatalf("err = %v, want errWordLimit so the stream stops", err)
	}
	if got := len(strings.Fields(out)); got != maxInterviewerWords {
		t.Errorf("emitted words = %d, want %d", got, maxInterviewerWords)
	}
	if got := len(strings.Fields(l.Text())); got != maxInterviewerWords {
		t.Errorf("stored words = %d, want %d", got, maxInterviewerWords)
	}
}

// A question mark after the word limit, in the same delta, must not let more
// than 120 words through.
func TestWordLimiterQuestionAfterTheLimitKeepsTheLimit(t *testing.T) {
	l := newWordLimiter(maxInterviewerWords)
	_, err := l.Add(wordsText(123) + " word? word")
	if !errors.Is(err, errWordLimit) {
		t.Errorf("err = %v, want errWordLimit", err)
	}
	if got := len(strings.Fields(l.Text())); got != maxInterviewerWords {
		t.Errorf("stored words = %d, want %d", got, maxInterviewerWords)
	}
}

// The streaming interviewer uses its own node timeout, so raising only the
// interviewer's timeout_seconds is what gives a long reply more wall-clock time.
func TestStreamInterviewerUsesNodeTimeout(t *testing.T) {
	st, sess := seedGraphSession(t)
	models := testModels()
	node := models.Nodes["interviewer"]
	node.TimeoutSeconds = 77
	models.Nodes["interviewer"] = node

	var got time.Duration
	client := &stubClient{stream: func(req llm.Request, onDelta func(string) error) (llm.Response, error) {
		if req.Node == "interviewer" {
			got = req.Timeout
		}
		content := FakeReplies[req.Node]
		if onDelta != nil {
			_ = onDelta(content)
		}
		return llm.Response{Content: content}, nil
	}}
	cfg := config.Config{SessionMaxMinutes: 15, SessionMaxQuestions: 15}
	manager := NewSessionManager(cfg, st, NewBus(st), client, models, session.NewRegistry(), nil)

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)

	if got != 77*time.Second {
		t.Errorf("interviewer timeout = %s, want the node's 77s (not the shared %s)", got, models.Timeout())
	}
}
