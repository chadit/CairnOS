package builtins

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/pkg/runner"
)

// MessageName is the registry name of the chat-message runner.
const MessageName = "message"

// Message params. to and text reuse the keys the email runner already spells
// the same two ideas with.
const (
	paramIdentity  = "identity"
	paramThread    = "thread"
	paramThreadKey = "thread_key"
)

// Stable machine codes the send path reports.
const (
	codeMessageUnavailable = MessageName + ".unavailable"
	codeMessageSend        = MessageName + ".send"
	codeMessageThreadBoth  = MessageName + ".thread_conflict"
	codeMessageThreadStore = MessageName + ".thread_store"
)

// MessageThreads remembers the root post each thread_key opened; the run store
// satisfies it. A lookup miss is store.ErrMessageThreadNotFound.
type MessageThreads interface {
	LookupMessageThread(ctx context.Context, thread store.MessageThread) (string, error)
	BindMessageThread(ctx context.Context, thread store.MessageThread, rootID string) error
}

// OutgoingMessage is one post the runner hands the send seam. To is a target
// in any form the message params accept, and Thread is the root post to reply
// under, empty for a new top-level post.
type OutgoingMessage struct {
	Identity string
	To       string
	Text     string
	Thread   string
}

// MessageSender is the send seam this runner drives. It is declared here rather
// than taken from the messaging package so pkg/runner and its built-ins stay the
// boundary an external runner author sees: serve adapts its identity registry
// onto this one call, and a test substitutes a recorder.
type MessageSender interface {
	// Send posts msg.Text as msg.Identity to msg.To, rooted on msg.Thread when
	// it is set, and returns the created message's id.
	Send(ctx context.Context, msg OutgoingMessage) (string, error)
}

// Message posts a chat message through one of serve's configured identities, so
// a workflow reaches a channel or a person on the same connection the bridge
// answers on.
//
// Config: none. Params: identity, to, text, and an optional thread or
// thread_key. The target is one of #channel, @user, channel:<id>, or user:<id>.
type Message struct {
	sender  MessageSender
	threads MessageThreads
}

// MessageFactory adapts a send seam to the registry contract. A nil sender is
// the ordinary one-shot case: `cairnos run`, the scheduler, and the MCP server
// hold no identity registry. Registering anyway keeps `cairnos validate` and a
// local run agreeing with serve about which runner names exist; Execute is
// where a host that cannot send says so.
func MessageFactory(sender MessageSender, threads MessageThreads) runner.Factory {
	return func(_ map[string]any) (runner.Runner, error) {
		return &Message{sender: sender, threads: threads}, nil
	}
}

// Name implements runner.Runner.
func (*Message) Name() string {
	return MessageName
}

// Validate implements runner.Runner: params must carry string identity, to, and
// text values, with at most one of thread and thread_key.
func (*Message) Validate(task *runner.Task) error {
	if err := requireStringParam(task, paramIdentity, MessageName); err != nil {
		return err
	}

	if err := requireStringParam(task, paramTo, MessageName); err != nil {
		return err
	}

	if err := requireStringParam(task, paramText, MessageName); err != nil {
		return err
	}

	if err := optionalStringParam(task, paramThread, MessageName); err != nil {
		return err
	}

	if err := optionalStringParam(task, paramThreadKey, MessageName); err != nil {
		return err
	}

	// Validate treats a null as absent, so a null thread beside a thread_key
	// names one root, not two.
	if task.Params[paramThread] != nil && task.Params[paramThreadKey] != nil {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeMessageThreadBoth,
			Message: fmt.Sprintf("%s and %s are mutually exclusive: pick a fixed root or a remembered one", paramThread, paramThreadKey),
		}
	}

	return nil
}

// Execute implements runner.Runner. The created message id is the output so a
// later action can answer in the same thread without a lookup.
func (m *Message) Execute(ctx context.Context, task *runner.Task) (runner.Result, error) {
	if err := m.Validate(task); err != nil {
		return runner.Result{}, err
	}

	if m.sender == nil {
		return runner.Result{}, &runner.Error{
			Class: runner.ClassPermanent, Code: codeMessageUnavailable,
			Message: "no messaging identity is reachable; the message runner sends only from cairnos serve",
		}
	}

	identity, _ := task.Params[paramIdentity].(string)
	target, _ := task.Params[paramTo].(string)
	text, _ := task.Params[paramText].(string)
	thread, _ := task.Params[paramThread].(string)
	key, _ := task.Params[paramThreadKey].(string)

	start := time.Now()

	messageID, err := m.dispatch(ctx, OutgoingMessage{Identity: identity, To: target, Text: text, Thread: thread}, key)
	if err != nil {
		return runner.Result{}, err
	}

	return runner.Result{
		Output: messageID,
		Usage:  runner.Usage{Latency: time.Since(start)},
		Meta:   map[string]string{paramIdentity: identity, paramTo: target},
	}, nil
}

// dispatch sends a keyed message through the thread store so every run of the
// workflow lands under the root post its key opened.
func (m *Message) dispatch(ctx context.Context, msg OutgoingMessage, key string) (string, error) {
	if key != "" {
		return m.sendKeyed(ctx, msg, key)
	}

	messageID, err := m.sender.Send(ctx, msg)
	if err != nil {
		return "", classifySend(ctx, fmt.Errorf("post to %s: %w", msg.To, err))
	}

	return messageID, nil
}

// sendKeyed replies under the root this key opened, or opens one. A root the
// server lost is replaced rather than failing every later run of the workflow.
func (m *Message) sendKeyed(ctx context.Context, msg OutgoingMessage, key string) (string, error) {
	if m.threads == nil {
		return "", &runner.Error{
			Class: runner.ClassPermanent, Code: codeMessageThreadStore,
			Message: paramThreadKey + " needs the run store, which this host did not hand the message runner",
		}
	}

	thread := store.MessageThread{Identity: msg.Identity, Target: msg.To, Key: key}

	rootID, err := m.threads.LookupMessageThread(ctx, thread)
	if err != nil && !errors.Is(err, store.ErrMessageThreadNotFound) {
		return "", classifySend(ctx, &runner.Error{
			Class: runner.ClassTransient, Code: codeMessageThreadStore,
			Message: fmt.Sprintf("look up thread: %v", err), Cause: err,
		})
	}

	if rootID != "" {
		reply := msg
		reply.Thread = rootID

		messageID, err := m.sender.Send(ctx, reply)
		if err == nil {
			return messageID, nil
		}

		if !errors.Is(err, ErrMessageThreadMissing) {
			return "", classifySend(ctx, fmt.Errorf("reply in thread %s: %w", rootID, err))
		}
	}

	return m.openThread(ctx, msg, thread)
}

// openThread posts msg as a new root and remembers it under thread. A failed
// bind is permanent whatever the context says, because the post already went
// out and a retry would post the same root a second time.
func (m *Message) openThread(ctx context.Context, msg OutgoingMessage, thread store.MessageThread) (string, error) {
	msg.Thread = ""

	rootID, err := m.sender.Send(ctx, msg)
	if err != nil {
		return "", classifySend(ctx, fmt.Errorf("open thread %s: %w", thread.Key, err))
	}

	if err := m.threads.BindMessageThread(ctx, thread, rootID); err != nil {
		return "", &runner.Error{
			Class: runner.ClassPermanent, Code: codeMessageThreadStore,
			Message: fmt.Sprintf("posted %s but could not remember it for %s %s: %v", rootID, paramThreadKey, thread.Key, err),
			Cause:   err,
		}
	}

	return rootID, nil
}

// classifySend maps a failed send or thread lookup, the two steps a caller's
// stop can cut short. One the caller's cancel or deadline ended comes back
// unclassified with the context's error. Otherwise it keeps the send seam's
// classification, and anything unclassified is transient because an unnamed
// send failure is usually a connection that comes back.
func classifySend(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("send message: %w", ctx.Err())
	}

	if _, ok := errors.AsType[*runner.Error](cause); ok {
		return cause
	}

	return &runner.Error{
		Class: runner.ClassTransient, Code: codeMessageSend,
		Message: "send message: " + cause.Error(), Cause: cause,
	}
}
