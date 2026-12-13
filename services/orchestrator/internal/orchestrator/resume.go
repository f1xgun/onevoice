package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/hitl"
	"github.com/f1xgun/onevoice/pkg/imagegen"
	"github.com/f1xgun/onevoice/pkg/llm"
	"github.com/f1xgun/onevoice/pkg/tools"
)

// ResumeRequest carries the FRESH state passed to Resume at approval-
// resolution time. "Fresh" is load-bearing for TOCTOU.
// See docs/orchestrator/resume.md.
type ResumeRequest struct {
	BatchID                  string
	BusinessApprovals        map[string]domain.ToolFloor
	ProjectApprovalOverrides map[string]domain.ToolFloor
	ActiveIntegrations       []string
	WhitelistMode            domain.WhitelistMode
	AllowedTools             []string
	// The handler default only applies to snapshots without a saved model.
	Model         string
	FallbackModel string
	Tier          string
}

// Resume continues a paused agent turn from its persisted PendingToolCallBatch
// snapshot. See docs/orchestrator/resume.md for the goroutine lifecycle.
func (o *Orchestrator) Resume(ctx context.Context, req ResumeRequest) (<-chan Event, error) {
	ch := make(chan Event, 32)
	fail := func(code, content string) (<-chan Event, error) {
		select {
		case ch <- Event{Type: EventError, Code: code, Content: content}:
		case <-ctx.Done():
		}
		close(ch)
		return ch, nil
	}

	if o.pendingRepo == nil {
		slog.ErrorContext(ctx, "resume: HITL not configured but resume requested", "batch_id", req.BatchID)
		return fail("internal_error", friendlyInternalErrorMessage(ctx))
	}

	batch, err := o.pendingRepo.GetByBatchID(ctx, req.BatchID)
	if err != nil {
		slog.ErrorContext(ctx, "resume: approval batch not found", "error", err, "batch_id", req.BatchID)
		return fail("internal_error", friendlyInternalErrorMessage(ctx))
	}
	switch batch.Status {
	case "resolving", "resuming":
	case "expired":
		return fail("approval_expired", friendlyApprovalExpiredMessage(ctx))
	default:
		return fail("invalid_batch_state", friendlyInternalErrorMessage(ctx))
	}

	go func() {
		defer close(ch)
		defer recoverToError(ctx, ch)
		o.resumeGoroutine(ctx, batch, req, ch)
	}()
	return ch, nil
}

// snapshotDecoded carries the decoded fields of a pause snapshot.
// See docs/orchestrator/resume.md for V1-legacy vs V2-envelope semantics.
type snapshotDecoded struct {
	Model                   string `json:"model,omitempty"`
	ImageGenUsed            int64  `json:"image_gen_used,omitempty"`
	Messages                []llm.Message
	SystemPlatform          string
	SystemBusiness          string
	PDnAllowlist            []string
	AccumulatedInputTokens  int
	AccumulatedOutputTokens int
	Legacy                  bool
}

// decodeSnapshot reads batch.ModelMessages into a snapshotDecoded. Accepts
// versioned envelope ({...}) and legacy raw array ([...]). Shape is
// discriminated by the first non-whitespace byte.
func decodeSnapshot(raw []byte) (snapshotDecoded, error) {
	var out snapshotDecoded
	if len(raw) == 0 {
		return out, nil
	}
	i := 0
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
		i++
	}
	if i >= len(raw) {
		return out, nil
	}
	if raw[i] == '{' {
		var env modelMessagesSnapshotV2
		if uErr := json.Unmarshal(raw, &env); uErr != nil {
			return snapshotDecoded{}, uErr
		}
		out.Model = env.Model
		out.ImageGenUsed = env.ImageGenUsed
		out.Messages = env.Messages
		out.SystemPlatform = env.SystemPlatform
		out.SystemBusiness = env.SystemBusiness
		out.PDnAllowlist = env.PDnAllowlist
		out.AccumulatedInputTokens = env.AccumulatedInputTokens
		out.AccumulatedOutputTokens = env.AccumulatedOutputTokens
		return out, nil
	}
	var msgs []llm.Message
	if uErr := json.Unmarshal(raw, &msgs); uErr != nil {
		return snapshotDecoded{}, uErr
	}
	out.Messages = msgs
	out.Legacy = true
	return out, nil
}

// resumeUserUUID parses the persisted batch user id into the uuid.UUID form the
// LLM router rate-limits on. On an empty or malformed id it logs a structured
// warning and returns uuid.Nil — mirroring the chat handler's fresh-run path so
// the router RE-ENABLES limiting rather than silently bypassing it. Without this
// the resume RunState would carry a zero UserUUID, and router.checkRateLimit
// skips the per-user request / daily-spend guard whenever UserID == uuid.Nil.
func resumeUserUUID(ctx context.Context, userID string) uuid.UUID {
	if userID == "" {
		slog.WarnContext(ctx, "resume: batch has empty user_id, leaving UserUUID zero (rate limit may not key per-user)")
		return uuid.Nil
	}
	u, err := uuid.Parse(userID)
	if err != nil {
		slog.WarnContext(ctx, "resume: malformed user_id on batch, leaving UserUUID zero",
			"user_id", userID, "error", err)
		return uuid.Nil
	}
	return u
}

// resumeGoroutine is the body of the spawned resume goroutine. Extracted from
// Resume so tests can target narrower helpers and the spawn wrapper stays
// trivially inspectable. See docs/orchestrator/resume.md.
func (o *Orchestrator) resumeGoroutine(ctx context.Context, batch *domain.PendingToolCallBatch, req ResumeRequest, out chan<- Event) {
	snap, err := decodeSnapshot(batch.ModelMessages)
	if err != nil {
		slog.ErrorContext(ctx, "resume: corrupt pause snapshot", "error", err, "batch_id", batch.ID)
		select {
		case out <- Event{Type: EventError, Code: "internal_error", Content: friendlyInternalErrorMessage(ctx)}:
		case <-ctx.Done():
		}
		return
	}
	if snap.Legacy {
		slog.DebugContext(ctx, "resume: legacy snapshot detected — using provider scrub fallback",
			"batch_id", batch.ID,
		)
	}
	activeIntegrations := req.ActiveIntegrations
	if batch.PlatformScopeSet {
		activeIntegrations = tools.IntersectSelectedPlatforms(activeIntegrations, batch.SelectedPlatforms)
	}
	state := &RunState{
		Messages:                 snap.Messages,
		SystemPlatform:           snap.SystemPlatform,
		SystemBusiness:           snap.SystemBusiness,
		PDnAllowlist:             snap.PDnAllowlist,
		AvailableTools:           o.tools.AvailableForWhitelist(ctx, activeIntegrations, req.WhitelistMode, req.AllowedTools),
		SelectedPlatforms:        append([]string(nil), batch.SelectedPlatforms...),
		PlatformScopeSet:         batch.PlatformScopeSet,
		BusinessApprovals:        req.BusinessApprovals,
		ProjectApprovalOverrides: req.ProjectApprovalOverrides,
		ConversationID:           batch.ConversationID,
		BusinessID:               batch.BusinessID,
		ProjectID:                batch.ProjectID,
		UserID:                   batch.UserID,
		UserUUID:                 resumeUserUUID(ctx, batch.UserID),
		MessageID:                batch.MessageID,
		Model:                    cmp.Or(req.Model, snap.Model, req.FallbackModel),
		Tier:                     req.Tier,
		Iter:                     batch.IterationIdx + 1,
		AccumulatedInputTokens:   snap.AccumulatedInputTokens,
		AccumulatedOutputTokens:  snap.AccumulatedOutputTokens,
	}

	ctx = a2a.WithBusinessID(ctx, batch.BusinessID)
	ctx = a2a.WithConversationID(ctx, batch.ConversationID)
	ctx = a2a.WithTier(ctx, state.Tier)
	ctx = imagegen.WithTurnBudgetUsed(ctx, snap.ImageGenUsed)

	o.dispatchApprovedCalls(ctx, batch, req, state, out)

	if ctx.Err() != nil {
		return
	}
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	err = o.pendingRepo.MarkResolved(markCtx, batch.ID)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "resume: failed to mark batch resolved",
			"error", err,
			"batch_id", batch.ID,
		)
	}

	_, _, _ = o.stepRun(ctx, state, out)
}

// dispatchApprovedCalls is the parallel fan-out core. WaitGroup joins all
// in-flight dispatches; mutex on state.Messages keeps appends race-safe
// (go test -race invariant). Events are emitted in goroutine-completion
// order; consumers correlate by ToolCallID.
// See docs/orchestrator/resume.md.
func (o *Orchestrator) dispatchApprovedCalls(
	ctx context.Context,
	batch *domain.PendingToolCallBatch,
	req ResumeRequest,
	state *RunState,
	out chan<- Event,
) {
	var wg sync.WaitGroup
	defer wg.Wait() // Cancellation can also exit through a synchronous rejection send.
	var mu sync.Mutex

	sendOrCancel := func(ev Event) bool {
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	// offered is the FRESH whitelist boundary, recomputed at resolution time from
	// the production resume body (state.AvailableTools = AvailableForWhitelist over
	// the current active_integrations / whitelist_mode / allowed_tools). The
	// approval batch was frozen at pause; a whitelist revocation between pause and
	// approve does not touch the business/project approval maps hitl.Resolve reads,
	// so the Resolve gate below is whitelist-blind. Re-asserting the offered set
	// here is the same invariant enforceOffered guards on the fresh-run dispatch
	// path: a whitelist-withheld tool can never reach NATS via a HITL approval.
	offered := offeredToolSet(state.AvailableTools)

	for i := range batch.Calls {
		if ctx.Err() != nil {
			break
		}
		call := batch.Calls[i]

		if call.Verdict != "approve" && call.Verdict != "edit" {
			source, reason, note := rejectionByDecisionState, reasonDecisionUnavailable, decisionUnavailableNote
			if call.Verdict == "reject" {
				source, reason, note = rejectionByOwner, call.RejectReason, ownerRejectionNote
				if reason == "" {
					reason = reasonUserRejected
				}
			}
			rejectionMsg := buildRejectionMessage(source, reason, note)
			mu.Lock()
			state.Messages = append(state.Messages, llm.Message{
				Role:       "tool",
				Content:    rejectionMsg,
				ToolCallID: call.CallID,
			})
			mu.Unlock()
			if !sendOrCancel(Event{
				Type:       EventToolRejected,
				ToolCallID: call.CallID,
				ToolName:   call.ToolName,
				Content:    reason,
			}) {
				return
			}
			continue
		}

		if !offered[call.ToolName] {
			rejectionMsg := buildRejectionMessage(rejectionByPolicy, reasonPolicyForbidden, policyForbiddenNote)
			mu.Lock()
			state.Messages = append(state.Messages, llm.Message{
				Role:       "tool",
				Content:    rejectionMsg,
				ToolCallID: call.CallID,
			})
			mu.Unlock()
			if !sendOrCancel(Event{
				Type:       EventToolRejected,
				ToolCallID: call.CallID,
				ToolName:   call.ToolName,
				Content:    reasonPolicyForbidden,
			}) {
				return
			}
			continue
		}

		floor := o.tools.Floor(call.ToolName)
		effective := hitl.Resolve(floor, req.BusinessApprovals, req.ProjectApprovalOverrides, call.ToolName)
		if effective == domain.ToolFloorForbidden {
			rejectionMsg := buildRejectionMessage(rejectionByPolicy, reasonPolicyRevoked, policyRevokedNote)
			mu.Lock()
			state.Messages = append(state.Messages, llm.Message{
				Role:       "tool",
				Content:    rejectionMsg,
				ToolCallID: call.CallID,
			})
			mu.Unlock()
			if !sendOrCancel(Event{
				Type:       EventToolRejected,
				ToolCallID: call.CallID,
				ToolName:   call.ToolName,
				Content:    reasonPolicyRevoked,
			}) {
				return
			}
			continue
		}

		// A retry also needs the edited history for already-dispatched calls.
		args := call.Arguments
		if call.Verdict == "edit" && call.EditedArgs != nil {
			args = make(map[string]interface{}, len(call.Arguments)+len(call.EditedArgs))
			maps.Copy(args, call.Arguments)
			maps.Copy(args, call.EditedArgs)
			if raw, err := json.Marshal(args); err != nil {
				slog.WarnContext(ctx, "resume: failed to encode edited arguments", "error", err, "call_id", call.CallID)
			} else {
				mu.Lock()
				setAssistantArgs(state.Messages, call.CallID, string(raw))
				mu.Unlock()
			}
		}

		if call.Dispatched {
			mu.Lock()
			state.Messages = append(state.Messages, llm.Message{
				Role:       "tool",
				Content:    `{"dispatched":true,"note":"result not persisted across resume"}`,
				ToolCallID: call.CallID,
			})
			mu.Unlock()
			continue
		}

		wg.Add(1)
		go func(c domain.PendingCall) {
			defer wg.Done()
			resultProduced := false
			defer func() {
				execErr := recoverToolPanic(ctx, recover())
				if execErr == nil || resultProduced {
					return
				}
				errStr := execErr.Error()
				mu.Lock()
				state.Messages = append(state.Messages, llm.Message{
					Role:       "tool",
					Content:    fmt.Sprintf(`{"error":%q}`, errStr),
					ToolCallID: c.CallID,
				})
				mu.Unlock()
				_ = sendOrCancel(Event{
					Type:               EventToolResult,
					ToolCallID:         c.CallID,
					ToolName:           c.ToolName,
					ToolDisplayName:    o.tools.DisplayName(c.ToolName),
					ToolDisplayNameKey: o.tools.DisplayNameKey(c.ToolName),
					ToolError:          errStr,
					Code:               a2a.CodeOf(execErr),
				})
			}()

			approvalID := fmt.Sprintf("%s-%s", batch.ID, c.CallID)

			if !sendOrCancel(Event{
				Type:               EventToolCall,
				ToolCallID:         c.CallID,
				ToolName:           c.ToolName,
				ToolDisplayName:    o.tools.DisplayName(c.ToolName),
				ToolDisplayNameKey: o.tools.DisplayNameKey(c.ToolName),
				ToolArgs:           args,
			}) {
				return
			}

			callCtx, cancel := o.toolCallContext(ctx)
			result, execErr := o.tools.ExecuteWithApproval(callCtx, c.ToolName, args, approvalID)
			cancel()

			mu.Lock()
			errStr := ""
			var resultJSON []byte
			if execErr != nil {
				errStr = execErr.Error()
				resultJSON = []byte(fmt.Sprintf(`{"error":%q}`, errStr))
			} else {
				if b, marshalErr := json.Marshal(result); marshalErr == nil {
					resultJSON = b
				} else {
					resultJSON = []byte(fmt.Sprintf(`{"error":"marshal failed: %s"}`, marshalErr.Error()))
				}
			}
			state.Messages = append(state.Messages, llm.Message{
				Role:       "tool",
				Content:    string(resultJSON),
				ToolCallID: c.CallID,
			})
			resultProduced = true
			mu.Unlock()

			markCtx, cancelMark := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancelMark()
			if markErr := o.pendingRepo.MarkDispatched(markCtx, batch.ID, c.CallID); markErr != nil {
				slog.WarnContext(ctx, "resume: failed to mark call dispatched",
					"error", markErr,
					"batch_id", batch.ID,
					"call_id", c.CallID,
				)
			}

			_ = sendOrCancel(Event{
				Type:               EventToolResult,
				ToolCallID:         c.CallID,
				ToolName:           c.ToolName,
				ToolDisplayName:    o.tools.DisplayName(c.ToolName),
				ToolDisplayNameKey: o.tools.DisplayNameKey(c.ToolName),
				ToolResult:         result,
				ToolError:          errStr,
				Code:               a2a.CodeOf(execErr),
			})
		}(call)
	}
}

// Search newest first so a reused call ID cannot rewrite an earlier turn.
func setAssistantArgs(messages []llm.Message, callID, args string) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		for j, tc := range messages[i].ToolCalls {
			if tc.ID == callID {
				messages[i].ToolCalls[j].Function.Arguments = args
				return
			}
		}
	}
}
