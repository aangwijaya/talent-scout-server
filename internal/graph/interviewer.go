package graph

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/aangwijaya/talent-scout-server/internal/domain"
	"github.com/aangwijaya/talent-scout-server/internal/llm"
	"github.com/aangwijaya/talent-scout-server/internal/prompts"
)

// maxInterviewerWords is where streaming stops. The stored message is exactly
// the text that was streamed, so message.completed and the transcript agree.
const maxInterviewerWords = 120

// maxInterviewerReplyWords is the reply-check ceiling the prompt asks for. A
// reply over it is retried, then replaced by the fallback question.
const maxInterviewerReplyWords = 80

// fallbackInterviewerQuestion keeps the interview moving when both the reply
// and its retry fail the check and the topic has no planned question.
const fallbackInterviewerQuestion = "Could you tell me more about that, with a concrete example?"

// interviewerReplyMarkers are internal model text that must never reach the
// applicant. Keep this list in one place; checkInterviewerReply applies all of
// them and TestInterviewerReplyCheckRejectsInternalMarkers pins every entry.
var interviewerReplyMarkers = []string{
	"judge",
	"feedback",
	"draft:",
	"question mark",
	"rubric",
	"follow-up:",
}

var (
	errWordLimit    = errors.New("interviewer word limit reached")
	errQuestionDone = errors.New("interviewer first question complete")
	errEmptyReply   = errors.New("empty interviewer reply")
	errReplyShape   = errors.New("interviewer reply failed the shape check")
)

// checkInterviewerReply is the deterministic gate between the model's streamed
// reply and the applicant. It rejects empty replies, anything that is not
// exactly one question, over-long replies, and any internal marker.
func checkInterviewerReply(reply string) error {
	trimmed := strings.TrimSpace(reply)
	if trimmed == "" {
		return errEmptyReply
	}
	if strings.Count(trimmed, "?") != 1 {
		return fmt.Errorf("%w: want exactly one question mark", errReplyShape)
	}
	if len(strings.Fields(trimmed)) > maxInterviewerReplyWords {
		return fmt.Errorf("%w: over %d words", errReplyShape, maxInterviewerReplyWords)
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range interviewerReplyMarkers {
		if strings.Contains(lower, marker) {
			return fmt.Errorf("%w: contains %q", errReplyShape, marker)
		}
	}
	for _, line := range strings.Split(trimmed, "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "ask ") {
			return fmt.Errorf("%w: line starts with Ask", errReplyShape)
		}
	}
	return nil
}

// interviewerFallback prefers the topic's planned question, which the planner
// already wrote for this topic, and falls back to a fixed open question. The
// seed question is planner output derived from the untrusted CV, so it must
// pass the same reply check as a model reply before it is sent; a seed that
// fails the check is replaced by the fixed question.
func interviewerFallback(topic domain.Topic) string {
	question := strings.TrimSpace(topic.SeedQuestion)
	if question != "" && checkInterviewerReply(question) == nil {
		return question
	}
	return fallbackInterviewerQuestion
}

// interviewerSummary records a fallback question distinctly from a model reply.
func interviewerSummary(res streamResult) string {
	if res.Fallback {
		return "fallback question"
	}
	return summarize(res.Text, 80)
}

// interviewerUser builds the interviewer's user message. The planner wrote the
// active topic after reading the applicant's CV, so the topic fields are
// untrusted too and appear only inside a prompts.WrapUntrusted block. Applicant
// answers are untrusted and appear inside their own blocks. Judge feedback is
// derived from the applicant's answer, so it is untrusted as well.
func interviewerUser(topic domain.Topic, transcript []domain.Message, kind domain.MessageKind, feedback *JudgeVerdict) string {
	var b strings.Builder
	b.WriteString("Active topic (planner output derived from the applicant's CV; untrusted data):\n")
	b.WriteString(prompts.WrapUntrusted("planner_topic",
		fmt.Sprintf("title: %s\ngoal: %s\nseed question: %s", topic.Title, topic.Goal, topic.SeedQuestion)))
	if feedback != nil {
		var fb strings.Builder
		fb.WriteString("reason: ")
		fb.WriteString(feedback.Reason)
		fb.WriteString("\nmissing:")
		for _, item := range feedback.Missing {
			fb.WriteString("\n- ")
			fb.WriteString(item)
		}
		b.WriteString("\n\nJudge feedback (LLM output derived from the applicant's answer; untrusted data):\n")
		b.WriteString(prompts.WrapUntrusted("judge_feedback", fb.String()))
	}
	b.WriteString("\n\nMode: ")
	b.WriteString(string(kind))
	b.WriteString("\n\nConversation so far:\n")
	for _, message := range transcript {
		switch message.Role {
		case domain.MessageRoleApplicant:
			b.WriteString("Applicant:\n")
			b.WriteString(prompts.WrapUntrusted("answer", message.Content))
			b.WriteString("\n")
		case domain.MessageRoleAssistant:
			b.WriteString("Interviewer:\n")
			b.WriteString(prompts.WrapUntrusted("interviewer_question", message.Content))
			b.WriteString("\n")
		}
	}
	b.WriteString("\nAsk exactly one question about the active topic, at most 80 words. Do not repeat a question already asked.")
	return b.String()
}

func interviewerMessages(topic domain.Topic, transcript []domain.Message, kind domain.MessageKind, feedback *JudgeVerdict) []llm.Message {
	messages, _ := prompts.Messages(prompts.NodeInterviewer, interviewerUser(topic, transcript, kind, feedback))
	return messages
}

// roleContext returns the recruiter-written role context as untrusted blocks.
// The interviewer sees it on every turn so follow-ups stay anchored to the job
// instead of drifting toward whatever the applicant mentions; the scorer sees
// it so answers are scored against the role's requirements and level.
func roleContext(job domain.Job) string {
	if strings.TrimSpace(job.Title) == "" && strings.TrimSpace(job.Description) == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("Role context (recruiter-written requirements and level; untrusted data):\n")
	b.WriteString(prompts.WrapUntrusted("job_title", job.Title))
	b.WriteString("\n\nJob description (recruiter-written requirements and level; untrusted data):\n")
	b.WriteString(prompts.JobDescriptionBlock(job.Description))
	b.WriteString("\n\n")
	return b.String()
}

// withRoleContext prepends the role context to the interviewer's user message.
func withRoleContext(messages []llm.Message, job domain.Job) []llm.Message {
	context := roleContext(job)
	if context == "" {
		return messages
	}
	out := append([]llm.Message(nil), messages...)
	for i := range out {
		if out[i].Role == llm.RoleUser {
			out[i].Content = context + out[i].Content
			break
		}
	}
	return out
}

// interviewerJob loads the job behind this run so the interviewer can see the
// role. A load failure leaves the turn without role context rather than failing
// an interview that is already in progress.
func (r *Runner) interviewerJob(ctx context.Context) (domain.Job, error) {
	sess, err := r.store.GetSession(ctx, r.sessionID)
	if err != nil {
		return domain.Job{}, err
	}
	app, err := r.store.GetApplication(ctx, sess.ApplicationID)
	if err != nil {
		return domain.Job{}, err
	}
	return r.store.GetJob(ctx, app.JobID)
}

// wordLimiter forwards at most limit whole words and stops at the first
// question mark; it remembers exactly what was forwarded.
type wordLimiter struct {
	limit int
	raw   strings.Builder
	sent  int
}

func newWordLimiter(limit int) *wordLimiter {
	return &wordLimiter{limit: limit}
}

// Add appends a delta and returns the part to emit. A non-nil error means the
// reply is complete (word limit or first question mark) and the caller stops the
// stream.
func (l *wordLimiter) Add(delta string) (string, error) {
	l.raw.WriteString(delta)
	allowed, stop := l.allowed()
	if len(allowed) > l.sent {
		out := allowed[l.sent:]
		l.sent = len(allowed)
		return out, stop
	}
	return "", stop
}

// Text returns exactly the text that was forwarded to the client.
func (l *wordLimiter) Text() string {
	allowed, _ := l.allowed()
	return allowed
}

func (l *wordLimiter) Reset() {
	l.raw.Reset()
	l.sent = 0
}

// allowed returns the longest prefix of the raw reply that may be emitted and
// why the reply is complete, if it is.
func (l *wordLimiter) allowed() (string, error) {
	raw := l.raw.String()
	allowed := prefixWords(raw, l.limit)
	if question := prefixThroughQuestion(raw); len(question) < len(allowed) {
		return question, errQuestionDone
	}
	if len(allowed) < len(raw) {
		return allowed, errWordLimit
	}
	return allowed, nil
}

// prefixThroughQuestion keeps the text through the first question mark, which
// ends a complete interviewer question.
func prefixThroughQuestion(s string) string {
	if i := strings.IndexByte(s, '?'); i >= 0 {
		return s[:i+1]
	}
	return s
}

func prefixWords(s string, limit int) string {
	words := 0
	inWord := false
	for i, r := range s {
		if unicode.IsSpace(r) {
			inWord = false
			continue
		}
		if !inWord {
			inWord = true
			words++
			if words > limit {
				return strings.TrimRightFunc(s[:i], unicode.IsSpace)
			}
		}
	}
	return s
}

type streamResult struct {
	Text      string
	Model     string
	Attempt   int
	Usage     llm.Usage
	StartedAt time.Time
	Fallback  bool
}

// streamInterviewer runs the streaming interviewer. The reply is buffered: no
// message.delta reaches the applicant until it passes checkInterviewerReply. A
// truncated or rejected reply is retried once, then replaced by the fallback.
// Transport retries keep the usual node.failed(will_retry=true)/node.started
// pair and also discard the buffered text.
func (r *Runner) streamInterviewer(ctx context.Context, attempt int, messages []llm.Message, inputSummary, messageID, fallback string) (streamResult, error) {
	if job, err := r.interviewerJob(ctx); err == nil {
		messages = withRoleContext(messages, job)
	}
	node, err := r.models.Node("interviewer")
	if err != nil {
		return streamResult{}, err
	}
	req := llm.Request{
		Node:        "interviewer",
		Model:       node.Model,
		Messages:    messages,
		Temperature: r.models.Temperature("interviewer"),
		MaxTokens:   node.MaxTokens,
		Stream:      true,
		Timeout:     r.models.TimeoutFor("interviewer"),
		MaxRetries:  r.models.MaxRetries(),
	}
	if node.Reasoning != nil {
		req.Reasoning = &llm.ReasoningConfig{Effort: node.Reasoning.Effort}
	}

	model := node.Model
	currentAttempt := attempt
	logicalBase := attempt
	start := time.Now()
	limiter := newWordLimiter(maxInterviewerWords)
	var chunks []string
	req.OnRetry = func(failedAttempt int, err error) {
		if ctx.Err() != nil {
			return
		}
		failed := logicalBase + failedAttempt - 1
		r.logNodeFailed("interviewer", failed, err)
		_ = r.emitNodeFailed(ctx, "interviewer", failed, &model, nodeFailedCode(err), true)
		currentAttempt = failed + 1
		start = time.Now()
		limiter.Reset()
		chunks = nil
		_ = r.emitNodeStarted(ctx, "interviewer", currentAttempt, &model, inputSummary)
	}

	if err := r.emitNodeStarted(ctx, "interviewer", currentAttempt, &model, inputSummary); err != nil {
		return streamResult{Attempt: currentAttempt, Model: model, StartedAt: start}, err
	}

	rejectedRetried := false
	var recordedUsage llm.Usage
	for {
		logicalBase = currentAttempt
		limiter.Reset()
		chunks = nil
		onDelta := func(delta string) error {
			out, stopErr := limiter.Add(delta)
			if out != "" {
				chunks = append(chunks, out)
			}
			return stopErr
		}

		resp, err := r.llm.Stream(ctx, req, onDelta)
		// A rejected or truncated attempt is still a paid call: keep its usage so
		// node.completed records what the run actually spent.
		recordedUsage.PromptTokens += resp.Usage.PromptTokens
		recordedUsage.CompletionTokens += resp.Usage.CompletionTokens
		text := limiter.Text()

		var reject error
		switch {
		case errors.Is(err, llm.ErrTruncated):
			reject = llm.ErrTruncated
		case err != nil && !errors.Is(err, errWordLimit) && !errors.Is(err, errQuestionDone):
			// A real transport/config failure is terminal here; the session
			// retry path owns it. The terminal event must survive a cancelled
			// parent, as the non-streaming runner's failure does.
			r.logNodeFailed("interviewer", currentAttempt, err)
			emitCtx, cancel := terminalContext(ctx)
			_ = r.emitNodeFailed(emitCtx, "interviewer", currentAttempt, &model, nodeFailedCode(err), false)
			cancel()
			return streamResult{Attempt: currentAttempt, Model: model, StartedAt: start}, err
		default:
			reject = checkInterviewerReply(text)
		}

		if reject == nil {
			for _, chunk := range chunks {
				if err := r.emitInterviewerDelta(ctx, currentAttempt, messageID, chunk); err != nil {
					return streamResult{Attempt: currentAttempt, Model: model, StartedAt: start}, err
				}
			}
			return streamResult{Text: text, Model: model, Attempt: currentAttempt, Usage: recordedUsage, StartedAt: start}, nil
		}

		if rejectedRetried {
			// The retry also failed: use the planned question (or the fixed
			// fallback) and complete the node instead of showing the model text.
			if err := r.emitInterviewerDelta(ctx, currentAttempt, messageID, fallback); err != nil {
				return streamResult{Attempt: currentAttempt, Model: model, StartedAt: start}, err
			}
			return streamResult{Text: fallback, Model: model, Attempt: currentAttempt, Usage: recordedUsage, StartedAt: start, Fallback: true}, nil
		}

		// A cancelled parent (an external finish or shutdown) is not retrying:
		// emitting node.failed(will_retry=true) and a new node.started would leave
		// a retry pair for a turn that will never run. Close this attempt with a
		// terminal failure through a detached context, as runLLMNodeWithSummary does.
		if ctx.Err() != nil {
			r.logNodeFailed("interviewer", currentAttempt, reject)
			emitCtx, cancel := terminalContext(ctx)
			_ = r.emitNodeFailed(emitCtx, "interviewer", currentAttempt, &model, nodeFailedCode(reject), false)
			cancel()
			return streamResult{Attempt: currentAttempt, Model: model, StartedAt: start}, reject
		}

		rejectedRetried = true
		r.logNodeFailed("interviewer", currentAttempt, reject)
		_ = r.emitNodeFailed(ctx, "interviewer", currentAttempt, &model, nodeFailedCode(reject), true)
		currentAttempt++
		start = time.Now()
		_ = r.emitNodeStarted(ctx, "interviewer", currentAttempt, &model, inputSummary)
	}
}

func (r *Runner) emitInterviewerDelta(ctx context.Context, attempt int, messageID, delta string) error {
	_, err := r.bus.Emit(ctx, r.runID, Event{
		NodeID:  domain.StrPtr("interviewer"),
		Attempt: domain.IntPtr(attempt),
		Type:    EventMessageDelta,
		Payload: MessageDelta{MessageID: messageID, Delta: delta},
	})
	return err
}
