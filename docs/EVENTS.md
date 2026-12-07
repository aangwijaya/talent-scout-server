# Talent Scout — SSE Event Contract (v1)

> **This is a contract.** Identical in both repos. Event names & shapes must not change without updating this file in both repos.

## 1. Stream

| Stream | Endpoint | For | Contents |
|---|---|---|---|
| Session stream | `GET /api/v1/sessions/{token}/events` | Applicant (chat) | `session.*`, `message.*`, `error` |
| Run stream | `GET /api/v1/graph-runs/{runId}/events?sse_token=&since_seq=` | Recruiter (live graph) | `run.*`, `node.*`, `check.*`, `loop.retry`, `edge.traversed`, `topic.changed`, `message.completed` |

## 2. Wire Format

```
id: 42
event: node.completed
data: {"run_id":"7c9e6679-…","seq":42,"ts":"2026-11-04T06:30:01Z","node_id":"judge","attempt":1,"data":{...}}

```

- `id` = `seq` (monotonically increasing integer per run; the session stream uses the same run seq). The client sends `Last-Event-ID` on reconnect → the server replays events with `seq > Last-Event-ID` from `node_events`, then continues live. The `since_seq` query = manual alternative.
- **Session replay filter.** Replaying `GET /sessions/{token}/events` returns only `session.*`, `message.completed`, and `error`. `message.delta` is never persisted and never replayed; after a reconnect the client rebuilds the transcript from `GET /api/v1/sessions/{token}/messages`. The run stream replays all run events.
- **Final text.** `message.completed` is authoritative: the client always renders `message.content`, replacing any accumulated `message.delta` chunks. The interviewer buffers its reply and emits `message.delta` only after the reply passes the server's shape check, and stops at the 120-word limit, so the streamed text and the stored text are identical.
- Heartbeat: a `: ping` comment line every 15 seconds (not an event).
- The `data` envelope is always: `run_id`, `seq`, `ts`, `node_id` (nullable), `attempt` (nullable, 1-based), `data` (event-specific payload).
- Response headers: `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `X-Accel-Buffering: no`.
- The server closes the stream after `session.ended` (session stream) or `run.completed`/`run.failed` (run stream).

## 3. Session Stream Events (applicant)

The stream can be opened for a session in `invited` status. The client opens it **before** calling `POST /sessions/{token}/start`; the opening-message events arrive on the already-open stream.

| Event | Payload `data` | When |
|---|---|---|
| `session.updated` | `{ "status": "active", "deadline_at": "...", "question_count": 3, "max_questions": 15, "current_topic": { "position": 2, "title": "...", "total": 4 } }` | After start, on topic change, after each answer |
| `message.delta` | `{ "message_id": "7c9e6679-…", "delta": "text chunk" }` | Streaming tokens of the Interviewer reply; the server buffers the reply, sends deltas only after it passes the shape check, and stops at the 120-word limit. A reply that stays empty, truncated or rejected after its retry is never streamed: the fallback question is sent instead |
| `message.completed` | `{ "message": Message }` (shape from API.md) | AI reply finished → applicant input may be enabled again; `message.content` is the final text and is always rendered |
| `session.ended` | `{ "finish_reason": "completed" \| "time_limit" \| "question_limit" \| "abandoned" \| "failed" }` | Session finished; show the thank-you screen (or the failure screen for `failed`). `failed` = permanent graph failure: the application becomes `failed` and the recruiter can issue a new invite |
| `error` | `{ "code": "llm_unavailable", "message": "...", "retryable": true }` | Temporary failure; when `retryable` is `true` the UI shows "try again" and calls `POST /sessions/{token}/retry`. If the retry budget is exhausted, the server ends the session with `finish_reason: "failed"` |

The session stream does **not** send node/score events (applicants never see the assessment).

## 4. Run Stream Events (recruiter)

**Auth & reconnect.** The browser connects directly to the API with a short-lived `sse_token` (60 s, `aud=sse`, bound to `run_id`; minted via `POST /auth/sse-token` by the SvelteKit server, see API.md). The token is checked only at connect time. Because a reconnect with the old URL fails once the token has expired (401 ends the `EventSource`), the client handles reconnects itself: on `error` → close the `EventSource` → fetch a fresh `sse_token` from its own SvelteKit endpoint → reopen with `since_seq=<last seq received>`. CORS: `GET` only, origins from `FRONTEND_ORIGIN`, no credentials.

**Graph shape.** `run.started.edges` lists every transition the runner can traverse. It includes the two applicant-retry self-loops `planner → planner` and `interviewer → interviewer`; those fire only on a manual retry (`POST /sessions/{token}/retry`, §6.4). Automatic retries are not self-loops: `plan_check → planner` (`invalid`) and `evidence_check → scorer` (`retry`). The scoring path ends `evidence_check → authenticity → fluency → recruiter_gate` (`scored`): the advisory authenticity and fluency nodes run after evidence checking and before `run.completed`. The fluency node only runs in a voice session; in a text session it is skipped with reason `text_session`.

| Event | `node_id` | Payload `data` |
|---|---|---|
| `run.started` | null | `{ "session_id": "7c9e6679-…", "nodes": [ {id,type} ], "edges": [ {from,to} ] }` |
| `node.started` | node | `{ "model": "z-ai/glm-5.3-flash" \| null, "input_summary": "topic 2: State management" }` |
| `node.completed` | node | `{ "output_summary": "verdict=follow_up", "tokens_in": 820, "tokens_out": 64, "duration_ms": 1430, "cost_usd": 0.00006 }` |
| `node.failed` | node | `{ "error": "timeout", "will_retry": true }`. For LLM nodes (`planner`, `interviewer`, `judge`, `scorer`, `authenticity`, `fluency`) `error` is one of `timeout` (`context.DeadlineExceeded` on a single attempt; once the transport retries are exhausted the final failure is `llm_unavailable`), `llm_unavailable` (a retryable transport failure or `llm.ErrUnavailable`), `truncated` (the model stopped at its token limit, `finish_reason: "length"`), `empty_reply` (the interviewer streamed no text), `reply_rejected` (the interviewer's reply failed the reply check: not exactly one question, over ~80 words, or containing internal text), or `llm_error` (any other LLM failure, e.g. a non-retryable upstream status, a decode error, or empty choices); the raw transport/provider detail is never sent, it stays in the server log. Code nodes keep their own validation text. On any node type, `error: "server_restart"` with `will_retry: false` means a server restart interrupted that attempt and boot reconciliation closed it (see *Boot reconciliation* below). (`will_retry` is `true` for the 1× HTTP retry on the same model and for the one retry after `truncated` or `reply_rejected`; no model fallback in the MVP) |
| `node.skipped` | node | `{ "reason": "run_failed" \| "text_session" }` (the node was not executed because the run ended first, or because `fluency` does not apply to a text session) |
| `check.passed` | code node (`plan_check`/`guard`/`evidence_check`) or the checked node | `{ "check": "evidence_quotes", "details": {} }` |
| `check.failed` | code node | `{ "check": "evidence_quotes", "errors": [ { "rubric_key": "frontend_depth", "reason": "quote_not_found", "quote": "..." } ] }` |
| `loop.retry` | the retried node (`planner` / `interviewer` for an applicant manual retry; `planner` for an automatic plan_check retry; `scorer` for an automatic evidence-check retry) | `{ "attempt": 2, "max_attempts": 3, "reason": "quote_not_found", "feedback": "..." }`. `feedback` is the rejection or check feedback for `invalid_plan` and `quote_not_found`, and `""` for `llm_unavailable`. Reasons: `invalid_plan` (automatic planner retry after `plan_check` rejects the plan; `max_attempts` is the last planner attempt the 2 plan_check rounds allow, so 2 when no transport retry came before it and higher after one); `quote_not_found` (automatic scorer retry after `evidence_check` rejects evidence; `max_attempts` is the last scorer attempt the 3 evidence rounds allow, so 3 when no transport or truncation retry came before it and higher after one); `llm_unavailable` (applicant manual retry of `planner` or `interviewer`, `max_attempts` = `attempt` + the HTTP retry count, i.e. 4 with the 1× retry) |
| `edge.traversed` | null | `{ "from": "guard", "to": "interviewer", "label": "follow_up" }` |
| `topic.changed` | `plan_check` (first topic) / `guard` (next topic) | `{ "topic_id": "7c9e6679-…", "position": 3, "title": "...", "status": "active" }` |
| `message.completed` | `interviewer` | `{ "message": Message }` (also for applicant answers, `role=applicant`) |
| `run.completed` | null | `{ "status": "succeeded", "finish_reason": "completed", "total_tokens_in": 52000, "total_tokens_out": 7400, "cost_usd": 0.0047, "needs_manual_count": 0 }` |
| `run.failed` | null | `{ "error": "planner_invalid_after_retries" }`. `error: "server_restart"` means boot reconciliation closed a run left `running` by a previous process (see *Boot reconciliation* below). |

Every attempt of a node emits `node.started` and then exactly one terminal event: `node.completed` or `node.failed`; a node that is not executed emits `node.skipped` instead. Every graph transition emits `edge.traversed`. `check.passed`/`check.failed` may follow a code node's `node.completed`. `recruiter_gate` is a human gate outside the runner and does not emit node events.

**Boot reconciliation.** There is no automatic resume of a run. On start, the server closes a run left `running` by a previous process. For every attempt that has a `node.started` and no terminal event it emits one `node.failed` with `error: "server_restart"` and `will_retry: false` (in the order the attempts started), then `node.skipped` (`reason: "run_failed"`) for every downstream machine node that was never executed, as in §6.3, then `run.failed` with `error: "server_restart"`, then finishes the session so `session.ended` carries `finish_reason: "failed"`. The session ends `failed`, the application becomes `failed`, and the recruiter can recover the applicant with `resend-invite`; no new event names or payload fields are involved.

`label` on `edge.traversed` ∈ `planned|invalid|valid|question|answer|verdict|follow_up|next_topic|finish|retry|scored`.

## 5. Event Name List (source of truth for TS types)

```
session.updated  message.delta  message.completed  session.ended  error
run.started  run.completed  run.failed
node.started  node.completed  node.failed  node.skipped
check.passed  check.failed  loop.retry
edge.traversed  topic.changed
```

## 6. Normative Event Sequence

This section is the source of truth for the client fixtures. `node.started`/`node.completed`/`node.failed`/`node.skipped` and `edge.traversed` are mandatory for every machine node and transition; `seq` increases across all events. `attempt` is 1-based.

### 6.1 Successful run (1 topic with 1 follow-up, then scoring with 1 retry)
```
run.started
node.started(planner, attempt=1) → node.completed(planner, attempt=1)
edge.traversed(planner→plan_check, planned)
node.started(plan_check, attempt=1) → node.completed(plan_check, attempt=1, valid)
check.passed(plan_check)
topic.changed(plan_check, topic 1, active)
edge.traversed(plan_check→interviewer, valid)
node.started(interviewer, attempt=1) → message.completed(assistant, opening) → node.completed(interviewer, attempt=1)
message.completed(applicant, answer 1)
edge.traversed(interviewer→judge, answer)
node.started(judge, attempt=1) → node.completed(judge, attempt=1, follow_up)
edge.traversed(judge→guard, verdict)
node.started(guard, attempt=1) → node.completed(guard, attempt=1, follow_up)
edge.traversed(guard→interviewer, follow_up)
node.started(interviewer, attempt=1) → message.completed(assistant, follow_up) → node.completed(interviewer, attempt=1)
message.completed(applicant, answer 2)
edge.traversed(interviewer→judge, answer)
node.started(judge, attempt=1) → node.completed(judge, attempt=1, sufficient)
edge.traversed(judge→guard, verdict)
node.started(guard, attempt=1) → node.completed(guard, attempt=1, finish)
edge.traversed(guard→scorer, finish)
node.started(scorer, attempt=1) → node.completed(scorer, attempt=1)
edge.traversed(scorer→evidence_check, scored)
node.started(evidence_check, attempt=1) → node.completed(evidence_check, attempt=1, invalid)
check.failed(evidence_check)
loop.retry(scorer, attempt=2, max_attempts=3)
edge.traversed(evidence_check→scorer, retry)
node.started(scorer, attempt=2) → node.completed(scorer, attempt=2)
edge.traversed(scorer→evidence_check, scored)
node.started(evidence_check, attempt=2) → node.completed(evidence_check, attempt=2, valid)
check.passed(evidence_check)
edge.traversed(evidence_check→authenticity, scored)
node.started(authenticity, attempt=1) → node.completed(authenticity, attempt=1, level=possible)
edge.traversed(authenticity→fluency, scored)
node.started(fluency, attempt=1) → node.completed(fluency, attempt=1)
edge.traversed(fluency→recruiter_gate, scored)
run.completed
```

When the guard activates the next topic, the order is `node.completed(guard, next_topic) → topic.changed(guard, topic N, active) → edge.traversed(guard→interviewer, next_topic)`.

`authenticity` is advisory. If it fails after the 1× HTTP retry it emits `node.failed(authenticity, will_retry=false)`, the run still traverses `authenticity → fluency` and emits `run.completed`; the application's `authenticity` stays `null`. A successful assessment is not an input to the scorer and never changes a score.

`fluency` is advisory and voice-only. In a text session the run traverses `authenticity → fluency`, emits `node.skipped(fluency, reason=text_session)`, then traverses `fluency → recruiter_gate` and emits `run.completed`; the application's `fluency` is `null`. If a voice session's fluency check fails after the 1× HTTP retry it emits `node.failed(fluency, will_retry=false)`, the run still traverses `fluency → recruiter_gate` and emits `run.completed`; the application's `fluency` stays `null`. A successful assessment is not an input to the scorer and never changes a score.

### 6.2 Planner failure after both attempts

```
run.started
node.started(planner, attempt=1) → node.completed(planner, attempt=1)
edge.traversed(planner→plan_check, planned)
node.started(plan_check, attempt=1) → node.completed(plan_check, attempt=1, invalid)
check.failed(plan_check)
loop.retry(planner, attempt=2, max_attempts=2)
edge.traversed(plan_check→planner, invalid)
node.started(planner, attempt=2) → node.completed(planner, attempt=2)
edge.traversed(planner→plan_check, planned)
node.started(plan_check, attempt=2) → node.completed(plan_check, attempt=2, invalid)
check.failed(plan_check)
node.skipped(interviewer, reason=run_failed) → node.skipped(judge, reason=run_failed) → node.skipped(guard, reason=run_failed) → node.skipped(scorer, reason=run_failed) → node.skipped(evidence_check, reason=run_failed) → node.skipped(authenticity, reason=run_failed) → node.skipped(fluency, reason=run_failed)
run.failed(error=planner_invalid_after_retries)
```

### 6.3 Transport retry and permanent failure

A retry on the same model emits `node.failed(will_retry=true)` and then a new `node.started` for the same node; it does **not** emit `loop.retry`. Two things use this pair: the 1× HTTP retry, and the one retry after `truncated` (the model stopped at its token limit) or `reply_rejected` (the interviewer's reply failed the reply check):

```
node.started(judge, attempt=1) → node.failed(judge, error=timeout, will_retry=true)
node.started(judge, attempt=2) → node.completed(judge, attempt=2)
```

If the transport retry also fails (`will_retry=false`) or a node cannot continue, what happens next depends on the node:

- **`planner` / `interviewer`, model outage.** When the model is unavailable after the transport retry (`llm_unavailable`), the failure does **not** end the run. The session stream sends a retryable `error` (`code: "llm_unavailable"`, `retryable: true`) and the run waits for the applicant's manual retry (`POST /sessions/{token}/retry`), once per failed step; §6.4 shows the sequences. Only a failure of that manual retry ends the run: `node.failed` (and `node.skipped` for downstream machine nodes) → `run.failed`, `session.ended` with `finish_reason: "failed"`, and the application becomes `failed`. No further applicant retry is offered for that step.
- **`planner` / `scorer` / `authenticity` / `fluency`, `truncated`.** A truncated reply gets the same one retry as a transport retry. If the retry is also truncated, the node follows its existing failure path: `planner` waits for the applicant's manual retry with the session `error` code `llm_unavailable` (as for an outage, §6.4); `scorer` ends the run per *Every other node*; `authenticity` and `fluency` stay advisory and the run still completes (§6.1).
- **`interviewer`, empty, `truncated` or `reply_rejected` after the retry.** The step does **not** end and the model text is never shown. The interviewer sends the fallback question instead and ends with `node.completed(interviewer)`. The fallback is the active topic's planned question when the plan has one, otherwise the fixed question "Could you tell me more about that, with a concrete example?". An empty reply is still reported as `empty_reply` before the fallback.
- **`planner` / `interviewer`, any other failure.** No manual retry is offered and the run ends at once, as in §6.2 (`planner_invalid_after_retries`) or when a message or event cannot be stored: `node.failed` (and `node.skipped` for downstream machine nodes) → `run.failed`, `session.ended` with `finish_reason: "failed"`, and the application becomes `failed`.
- **`judge`.** It is the exception: a gate with the safe default `sufficient`, so a transport outage, or a reply that is still truncated after its retry, does not end the run. The judge emits `node.failed(judge, will_retry=false)` and the run continues exactly as for invalid JSON: `edge.traversed(judge→guard, verdict)` with the default verdict `sufficient` (recorded in `node_events`) and the guard runs. There is no `run.failed`, no `session.ended(failed)`, no applicant `error` event, and no `node.skipped` for the judge's downstream nodes.
- **`authenticity`.** It is advisory, so a failure after the retry does not end the run. It emits `node.failed(authenticity, will_retry=false)`, the runner still traverses `authenticity → fluency`, and `run.completed` reports `succeeded`; the application's `authenticity` stays `null`. There is no `run.failed`, no `session.ended(failed)`, no applicant `error` event, and no `node.skipped`.
- **`fluency`.** It is advisory and voice-only, so a failure after the retry does not end the run. It emits `node.failed(fluency, will_retry=false)`, the runner still traverses `fluency → recruiter_gate`, and `run.completed` reports `succeeded`; the application's `fluency` stays `null`. There is no `run.failed`, no `session.ended(failed)`, no applicant `error` event, and no `node.skipped`.
- **Every other node.** A failure ends the run immediately: `node.failed` (and `node.skipped` for downstream machine nodes) → `run.failed`, `session.ended` with `finish_reason: "failed"`, and the application becomes `failed`.

```
node.started(judge, attempt=1) → node.failed(judge, error=timeout, will_retry=true)
node.started(judge, attempt=2) → node.failed(judge, error=llm_unavailable, will_retry=false)
edge.traversed(judge→guard, verdict)
node.started(guard, attempt=1) → node.completed(guard, attempt=1, next_topic)
topic.changed(guard, topic N, active)
edge.traversed(guard→interviewer, next_topic)
node.started(interviewer, attempt=1) → message.completed(assistant, question) → node.completed(interviewer, attempt=1)
```

A truncated reply uses the same retry pair, then the node's safe path:

```
node.started(judge, attempt=1) → node.failed(judge, error=truncated, will_retry=true)
node.started(judge, attempt=2) → node.failed(judge, error=truncated, will_retry=false)
edge.traversed(judge→guard, verdict)

node.started(interviewer, attempt=1) → node.failed(interviewer, error=truncated, will_retry=true)
node.started(interviewer, attempt=2) → message.completed(assistant, fallback question) → node.completed(interviewer, attempt=2)
```

If `evidence_check` still fails on its final allowed attempt (`max_attempts=3`), no further `loop.retry` is emitted: `check.failed` is emitted for that final attempt, the criterion becomes `needs_manual`, `evidence_check` completes, the transitions `evidence_check → authenticity → fluency → recruiter_gate` are emitted, and `run.completed` reports `needs_manual_count > 0`.

The client mock (Day 1) must be able to replay these sequences from fixture files.

### 6.4 Manual retry (applicant retry of planner or interviewer)

A `planner` model outage (`llm_unavailable`) after the retry, or a planner reply that is still truncated after its retry, does not end the run (§6.3); other failures of the planner still end it. The session stream sends `error` with `code: "llm_unavailable"`, `retryable: true`; the applicant calls `POST /sessions/{token}/retry` once per failed step. An interviewer that is empty, truncated or rejected after its retry does **not** use this path: it sends its fallback question and completes (§6.3). The manual retry emits `loop.retry` (`reason: "llm_unavailable"`, `max_attempts = attempt + <HTTP retry count>`, i.e. 4 with the 1× retry) with `feedback: ""`, and the self-loop `edge.traversed` before the step runs again. Attempt numbers continue from the last attempt the transport layer emitted; they never repeat. If the manual retry fails, the run ends per §6.3 (`run.failed` + `session.ended(failed)`) and no further retry is offered for that step.

Interviewer, with the 1× HTTP retry:

```
node.started(interviewer, attempt=1) → node.failed(interviewer, attempt=1, will_retry=true)
node.started(interviewer, attempt=2) → node.failed(interviewer, attempt=2, will_retry=false)
(applicant: POST /sessions/{token}/retry)
loop.retry(interviewer, attempt=3, max_attempts=4, reason=llm_unavailable)
edge.traversed(interviewer→interviewer, retry)
node.started(interviewer, attempt=3) → message.completed(assistant, …) → node.completed(interviewer, attempt=3)
```

Planner, with the 1× HTTP retry (the recovered planner continues into `plan_check`, which reuses the retry attempt number):

```
node.started(planner, attempt=1) → node.failed(planner, attempt=1, will_retry=true)
node.started(planner, attempt=2) → node.failed(planner, attempt=2, will_retry=false)
(applicant: POST /sessions/{token}/retry)
loop.retry(planner, attempt=3, max_attempts=4, reason=llm_unavailable)
edge.traversed(planner→planner, retry)
node.started(planner, attempt=3) → node.completed(planner, attempt=3)
edge.traversed(planner→plan_check, planned)
node.started(plan_check, attempt=3) → node.completed(plan_check, attempt=3, valid)
check.passed(plan_check)
topic.changed(plan_check, topic 1, active)
edge.traversed(plan_check→interviewer, valid)
node.started(interviewer, attempt=1) → message.completed(assistant, opening) → node.completed(interviewer, attempt=1)
```
