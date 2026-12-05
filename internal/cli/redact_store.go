package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/redact"
	"github.com/chadit/CairnOS/internal/store"
)

// redactWith wraps the store roles that write run history, so every row they
// write has each value in known replaced first. Each wrapper redacts a copy and
// hands the caller's struct back with only the store's own stamps, such as a
// chat message's sequence, so the engine keeps the real values for the live run.
func (s *runStores) redactWith(known *redact.Known) {
	s.writer = redactingRunWriter{RunWriter: s.writer, known: known}
	s.steps = redactingStepStore{AgentStepStore: s.steps, known: known}
	s.chat = redactingChatStore{ChatStore: s.chat, known: known}
	s.approvals = redactingApprovalStore{ApprovalStore: s.approvals, known: known}
}

// redactingRunWriter redacts run inputs, run errors, and action results.
type redactingRunWriter struct {
	store.RunWriter

	known *redact.Known
}

func (w redactingRunWriter) CreateRun(ctx context.Context, run *store.Run) error {
	stored := *run

	// An outer wrapper may already have replaced the secret, leaving this one
	// nothing to change, so a flag the caller set stays set.
	var replaced bool

	stored.Inputs, replaced = redactInputs(w.known, run.Inputs)
	stored.InputsRedacted = run.InputsRedacted || replaced
	stored.Error = redactError(w.known, run.Error)

	err := w.RunWriter.CreateRun(ctx, &stored)

	stored.Inputs, stored.Error = run.Inputs, run.Error
	*run = stored

	if err != nil {
		return fmt.Errorf("create redacted run: %w", err)
	}

	return nil
}

func (w redactingRunWriter) UpdateRunStatus(ctx context.Context, id string, status store.RunStatus, runErr *cairnerr.Error) error {
	if err := w.RunWriter.UpdateRunStatus(ctx, id, status, redactError(w.known, runErr)); err != nil {
		return fmt.Errorf("update redacted run status: %w", err)
	}

	return nil
}

func (w redactingRunWriter) UpsertActionResult(ctx context.Context, result *store.ActionResult) error {
	stored := *result
	stored.Output = w.known.RedactValue(result.Output)
	stored.Meta = redactMeta(w.known, result.Meta)
	stored.Error = redactError(w.known, result.Error)

	err := w.RunWriter.UpsertActionResult(ctx, &stored)

	stored.Output, stored.Meta, stored.Error = result.Output, result.Meta, result.Error
	*result = stored

	if err != nil {
		return fmt.Errorf("upsert redacted action result: %w", err)
	}

	return nil
}

// redactingStepStore redacts an agent step's tool arguments and result.
type redactingStepStore struct {
	store.AgentStepStore

	known *redact.Known
}

func (w redactingStepStore) AppendAgentStep(ctx context.Context, step *store.AgentStep) error {
	stored := *step
	stored.Input = w.known.RedactValue(step.Input)
	stored.Output = w.known.RedactValue(step.Output)

	err := w.AgentStepStore.AppendAgentStep(ctx, &stored)

	stored.Input, stored.Output = step.Input, step.Output
	*step = stored

	if err != nil {
		return fmt.Errorf("append redacted agent step: %w", err)
	}

	return nil
}

// redactingChatStore redacts a chat message's content, which is also what the
// full-text index and the model's later turns read.
type redactingChatStore struct {
	store.ChatStore

	known *redact.Known
}

func (w redactingChatStore) AppendMessage(ctx context.Context, message *store.ChatMessage) error {
	stored := *message
	stored.Content = w.known.Redact(message.Content)

	err := w.ChatStore.AppendMessage(ctx, &stored)

	stored.Content = message.Content
	*message = stored

	if err != nil {
		return fmt.Errorf("append redacted chat message: %w", err)
	}

	return nil
}

// redactingApprovalStore redacts an approval gate's message, which can quote
// upstream outputs.
type redactingApprovalStore struct {
	store.ApprovalStore

	known *redact.Known
}

func (w redactingApprovalStore) CreateApproval(ctx context.Context, approval *store.Approval) error {
	stored := *approval
	stored.Message = w.known.Redact(approval.Message)

	err := w.ApprovalStore.CreateApproval(ctx, &stored)

	stored.Message = approval.Message
	*approval = stored

	if err != nil {
		return fmt.Errorf("create redacted approval: %w", err)
	}

	return nil
}

// redactInputs redacts each input value on its own, so the result stays the
// map the run row expects even when one value has to be dropped whole. It also
// reports whether any value changed, which the run row records so replay and
// approval know the stored inputs are not the ones the run ran with.
func redactInputs(known *redact.Known, inputs map[string]any) (map[string]any, bool) {
	if inputs == nil {
		return nil, false
	}

	redacted := make(map[string]any, len(inputs))

	var replaced bool

	for name, value := range inputs {
		redacted[name] = known.RedactValue(value)
		replaced = replaced || !sameJSON(value, redacted[name])
	}

	return redacted, replaced
}

// sameJSON reports whether two values encode to the same JSON. RedactValue
// hands back a decoded copy when a known value's text only sits inside a longer
// number, so the encodings, not the values, tell a real replacement apart.
func sameJSON(original, redacted any) bool {
	before, err := json.Marshal(original)
	if err != nil {
		// RedactValue hands back a value that does not encode unchanged, and
		// the store's own encode then refuses the row.
		return true
	}

	after, err := json.Marshal(redacted)

	return err == nil && bytes.Equal(before, after)
}

func redactMeta(known *redact.Known, meta map[string]string) map[string]string {
	if meta == nil {
		return nil
	}

	redacted := make(map[string]string, len(meta))
	for key, value := range meta {
		redacted[key] = known.Redact(value)
	}

	return redacted
}

// redactError returns a copy, because the engine still matches on and reports
// the original error after the write.
func redactError(known *redact.Known, runErr *cairnerr.Error) *cairnerr.Error {
	if runErr == nil {
		return nil
	}

	redacted := *runErr
	redacted.Message = known.Redact(runErr.Message)

	if runErr.Details != nil {
		details, isMap := known.RedactValue(runErr.Details).(map[string]any)
		if !isMap {
			details = map[string]any{"redacted": redact.Placeholder}
		}

		redacted.Details = details
	}

	return &redacted
}
