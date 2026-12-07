package graph

import (
	"context"
	"strings"
	"testing"

	"github.com/aangwijaya/talent-scout-server/internal/domain"
	"github.com/aangwijaya/talent-scout-server/internal/llm"
)

// criterionAnswers are distinct applicant answers whose phrases the fake scorer
// can quote, one per rubric criterion, in rubric order.
var criterionAnswers = []string{
	"I built the frontend with Svelte and measured render time carefully.",
	"I designed the system with clear component boundaries and data flow.",
	"I tested the interactive UI for accessibility and quality every day.",
	"I explained the tradeoff to the team before changing the design.",
}

const allCriteriaScorerReply = `{"scores":[
	{"rubric_key":"frontend_depth","score":4,"rationale":"Frontend work.","evidence":[{"message_id":"m1","quote":"built the frontend with Svelte"}]},
	{"rubric_key":"system_design","score":3,"rationale":"System boundaries.","evidence":[{"message_id":"m2","quote":"designed the system with clear component boundaries"}]},
	{"rubric_key":"testing_quality","score":4,"rationale":"Testing and accessibility.","evidence":[{"message_id":"m3","quote":"tested the interactive UI for accessibility"}]},
	{"rubric_key":"communication","score":4,"rationale":"Explained the tradeoff.","evidence":[{"message_id":"m4","quote":"explained the tradeoff to the team"}]}
]}`

func coverageManager(t *testing.T, plan string, maxQuestions int) (*stubClient, *SessionManager, domain.Session) {
	t.Helper()
	st, sess := seedGraphSession(t)
	client := &stubClient{chat: func(req llm.Request) (llm.Response, error) {
		switch req.Node {
		case "planner":
			return llm.Response{Content: plan}, nil
		case "judge":
			return sufficientJudgeReply()
		case "scorer":
			return llm.Response{Content: allCriteriaScorerReply}, nil
		default:
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
	}}
	manager := scoringManager(t, st, client, maxQuestions)
	return client, manager, sess
}

// A criterion whose topic was never reached before the question limit is not
// scored from other answers: it stays needs_manual with a "not covered" reason
// and never reaches the scorer.
func TestUnaskedCriterionStaysNeedsManualWithoutScorer(t *testing.T) {
	const plan = `{"topics":[
		{"title":"Frontend","goal":"g","rubric_keys":["frontend_depth"],"seed_question":"Question one?"},
		{"title":"System design","goal":"g","rubric_keys":["system_design"],"seed_question":"Question two?"},
		{"title":"Testing and communication","goal":"g","rubric_keys":["testing_quality","communication"],"seed_question":"Question three?"}
	]}`
	client, manager, sess := coverageManager(t, plan, 2)

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)
	finishWithAnswers(t, manager, sess, criterionAnswers[:2]...)

	ended, err := manager.store.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if ended.FinishReason == nil || *ended.FinishReason != domain.FinishReasonQuestionLimit {
		t.Errorf("finish_reason = %v, want question_limit before the last topic", ended.FinishReason)
	}

	requests := scorerRequests(client)
	if len(requests) != 1 {
		t.Fatalf("scorer requests = %d, want 1", len(requests))
	}
	user := requests[0].Messages[1].Content
	for _, key := range []string{"testing_quality", "communication"} {
		if strings.Contains(user, "- "+key+":") {
			t.Errorf("scorer was asked for unasked criterion %q:\n%s", key, user)
		}
	}

	scores := scorerScores(t, manager.store, sess.ApplicationID)
	for _, key := range []string{"testing_quality", "communication"} {
		score := scores[key]
		if score.Status != domain.ScoreStatusNeedsManual || score.Score != nil {
			t.Errorf("%s = %+v, want needs_manual with no score", key, score)
		}
		if !strings.Contains(strings.ToLower(score.Rationale), "not covered in the interview") {
			t.Errorf("%s rationale = %q, want it to say the criterion was not covered in the interview", key, score.Rationale)
		}
		if score.Attempts != 1 {
			t.Errorf("%s attempts = %d, want 1 (no scorer retry)", key, score.Attempts)
		}
	}
	for _, key := range []string{"frontend_depth", "system_design"} {
		if scores[key].Status != domain.ScoreStatusValid {
			t.Errorf("%s = %+v, want valid (it was asked and answered)", key, scores[key])
		}
	}
	if completed := runCompletedPayload(t, sessionEvents(t, manager.store, sess.ID)); completed.NeedsManualCount != 2 {
		t.Errorf("needs_manual_count = %d, want 2", completed.NeedsManualCount)
	}
}

// With two questions left and two criteria not yet asked, the guard must spend
// them on topics that cover those criteria instead of following a duplicate
// topic that only re-asks an already-covered criterion.
func TestGuardSpendsRemainingQuestionsOnUnaskedCriteria(t *testing.T) {
	const plan = `{"topics":[
		{"title":"Frontend one","goal":"g","rubric_keys":["frontend_depth"],"seed_question":"Question one?"},
		{"title":"Frontend again","goal":"g","rubric_keys":["frontend_depth"],"seed_question":"Question two?"},
		{"title":"System design","goal":"g","rubric_keys":["system_design"],"seed_question":"Question three?"},
		{"title":"Testing","goal":"g","rubric_keys":["testing_quality"],"seed_question":"Question four?"},
		{"title":"Communication","goal":"g","rubric_keys":["communication"],"seed_question":"Question five?"}
	]}`
	client, manager, sess := coverageManager(t, plan, 4)

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)
	finishWithAnswers(t, manager, sess, criterionAnswers...)

	topics, err := manager.store.ListTopicsBySession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("ListTopicsBySession: %v", err)
	}
	position := make(map[string]int, len(topics))
	for _, topic := range topics {
		position[topic.ID] = topic.Position
	}
	messages, err := manager.store.ListMessagesBySession(context.Background(), sess.ID, false)
	if err != nil {
		t.Fatalf("ListMessagesBySession: %v", err)
	}
	var askedPositions []int
	for _, message := range messages {
		if message.Role == domain.MessageRoleAssistant && message.TopicID != nil {
			askedPositions = append(askedPositions, position[*message.TopicID])
		}
	}
	want := []int{1, 3, 4, 5}
	if len(askedPositions) != len(want) {
		t.Fatalf("questions asked on positions %v, want %v", askedPositions, want)
	}
	for i := range want {
		if askedPositions[i] != want[i] {
			t.Fatalf("questions asked on positions %v, want %v", askedPositions, want)
		}
	}

	scores := scorerScores(t, manager.store, sess.ApplicationID)
	for key, score := range scores {
		if score.Status != domain.ScoreStatusValid || score.Score == nil {
			t.Errorf("%s = %+v, want valid (every criterion was asked)", key, score)
		}
	}
	if completed := runCompletedPayload(t, sessionEvents(t, manager.store, sess.ID)); completed.NeedsManualCount != 0 {
		t.Errorf("needs_manual_count = %d, want 0", completed.NeedsManualCount)
	}
	for _, request := range scorerRequests(client) {
		user := request.Messages[1].Content
		for _, key := range []string{"frontend_depth", "system_design", "testing_quality", "communication"} {
			if !strings.Contains(user, "- "+key+":") {
				t.Errorf("scorer was not asked for asked criterion %q:\n%s", key, user)
			}
		}
	}
}

// The guard's unasked-criteria reservation is wired through runGuard, not only
// tested in DecideGuard. The judge deliberately asks for a follow-up here: with
// two questions left and two criteria not yet asked (system_design,
// testing_quality), a follow-up must be dropped so both remaining questions go
// to the topic that covers them. If runGuard passed UnaskedCriteria=0 the first
// answer would be followed by a follow-up on the same topic instead.
func TestGuardReservesRemainingQuestionsForUnaskedCriteriaOnFollowUp(t *testing.T) {
	const plan = `{"topics":[
		{"title":"Frontend","goal":"g","rubric_keys":["frontend_depth"],"seed_question":"Question one?"},
		{"title":"Communication","goal":"g","rubric_keys":["communication"],"seed_question":"Question two?"},
		{"title":"Coverage","goal":"g","rubric_keys":["system_design","testing_quality"],"seed_question":"Question three?"}
	]}`
	st, sess := seedGraphSession(t)
	client := &stubClient{chat: func(req llm.Request) (llm.Response, error) {
		switch req.Node {
		case "planner":
			return llm.Response{Content: plan}, nil
		case "judge":
			return llm.Response{Content: `{"verdict":"follow_up","reason":"more detail","missing":["detail"]}`}, nil
		case "scorer":
			return llm.Response{Content: allCriteriaScorerReply}, nil
		default:
			return llm.Response{Content: FakeReplies[req.Node]}, nil
		}
	}}
	manager := scoringManager(t, st, client, 4)

	if err := manager.Start(context.Background(), sess); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, manager, sess.ID)
	finishWithAnswers(t, manager, sess, criterionAnswers...)

	topics, err := manager.store.ListTopicsBySession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("ListTopicsBySession: %v", err)
	}
	position := make(map[string]int, len(topics))
	for _, topic := range topics {
		position[topic.ID] = topic.Position
	}
	messages, err := manager.store.ListMessagesBySession(context.Background(), sess.ID, false)
	if err != nil {
		t.Fatalf("ListMessagesBySession: %v", err)
	}
	var askedPositions []int
	for _, message := range messages {
		if message.Role == domain.MessageRoleAssistant && message.TopicID != nil {
			askedPositions = append(askedPositions, position[*message.TopicID])
		}
	}
	// A follow-up on the first topic would make this [1,1,...]; the guard drops
	// it so the remaining questions reach the unasked criteria's topic.
	want := []int{1, 2, 3, 3}
	if len(askedPositions) != len(want) {
		t.Fatalf("questions asked on positions %v, want %v", askedPositions, want)
	}
	for i := range want {
		if askedPositions[i] != want[i] {
			t.Fatalf("questions asked on positions %v, want %v", askedPositions, want)
		}
	}

	scores := scorerScores(t, manager.store, sess.ApplicationID)
	for key, score := range scores {
		if score.Status != domain.ScoreStatusValid || score.Score == nil {
			t.Errorf("%s = %+v, want valid (the coverage topic asked both criteria)", key, score)
		}
	}
	if completed := runCompletedPayload(t, sessionEvents(t, manager.store, sess.ID)); completed.NeedsManualCount != 0 {
		t.Errorf("needs_manual_count = %d, want 0", completed.NeedsManualCount)
	}
}
