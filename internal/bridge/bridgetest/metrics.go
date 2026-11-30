package bridgetest

import (
	"context"
	"sync"

	"github.com/chadit/CairnOS/internal/store"
)

// Counter names the workspace record is filed under, one per bridge.Metrics
// method.
const (
	counterUpdate      = "update"
	counterTurn        = "turn"
	counterConfirm     = "confirm"
	counterSendFailure = "send_failure"
)

// Label is the transport and identity pair every bridge counter carries.
type Label struct {
	Transport string
	Identity  string
}

// Metrics is a bridge.Metrics recorder that keeps the labels as well as the
// counts, so a test proves the transport and identity actually reach telemetry
// rather than only that a counter moved. It also keeps the workspace each count
// arrived under, filed by counter, which shows whether the caller's own context
// reached that counter.
type Metrics struct {
	updates      map[Label]map[string]int
	confirms     map[Label]map[string]int
	workspaces   map[string][]string
	sendFailures []Label
	turnsOK      int
	turnsError   int
	mu           sync.Mutex
}

// NewMetrics builds a zeroed recorder.
func NewMetrics() *Metrics {
	return &Metrics{
		updates:    map[Label]map[string]int{},
		confirms:   map[Label]map[string]int{},
		workspaces: map[string][]string{},
	}
}

// Update counts one inbound outcome under its labels.
func (m *Metrics) Update(ctx context.Context, transport, identity, outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.workspaces[counterUpdate] = append(m.workspaces[counterUpdate], store.WorkspaceFromContext(ctx))

	countIn(m.updates, Label{Transport: transport, Identity: identity}, outcome)
}

// Turn counts one delivered turn. The labels are covered by the other three
// counters, so this one keeps just the tallies the turn assertions read.
func (m *Metrics) Turn(ctx context.Context, _, _ string, succeeded bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.workspaces[counterTurn] = append(m.workspaces[counterTurn], store.WorkspaceFromContext(ctx))

	if succeeded {
		m.turnsOK++

		return
	}

	m.turnsError++
}

// Confirm counts one resolved confirmation under its labels.
func (m *Metrics) Confirm(ctx context.Context, transport, identity, outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.workspaces[counterConfirm] = append(m.workspaces[counterConfirm], store.WorkspaceFromContext(ctx))

	countIn(m.confirms, Label{Transport: transport, Identity: identity}, outcome)
}

// SendFailure records one failed outbound send with its labels.
func (m *Metrics) SendFailure(ctx context.Context, transport, identity string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.workspaces[counterSendFailure] = append(m.workspaces[counterSendFailure], store.WorkspaceFromContext(ctx))

	m.sendFailures = append(m.sendFailures, Label{Transport: transport, Identity: identity})
}

// TurnWorkspaces returns the workspace each turn count arrived under, in order.
func (m *Metrics) TurnWorkspaces() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]string(nil), m.workspaces[counterTurn]...)
}

// countIn bumps one outcome under one label set, creating the inner map on first
// contact so the callers stay two lines each.
func countIn(counts map[Label]map[string]int, label Label, outcome string) {
	byOutcome, ok := counts[label]
	if !ok {
		byOutcome = map[string]int{}
		counts[label] = byOutcome
	}

	byOutcome[outcome]++
}

// UpdateCount reads one update outcome count for one transport and identity.
func (m *Metrics) UpdateCount(transport, identity, outcome string) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.updates[Label{Transport: transport, Identity: identity}][outcome]
}

// ConfirmCount reads one confirm outcome count for one transport and identity.
func (m *Metrics) ConfirmCount(transport, identity, outcome string) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.confirms[Label{Transport: transport, Identity: identity}][outcome]
}

// TurnCounts reads the ok and error turn tallies.
func (m *Metrics) TurnCounts() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.turnsOK, m.turnsError
}

// SendFailures returns the labels every recorded send failure carried, in order.
func (m *Metrics) SendFailures() []Label {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]Label(nil), m.sendFailures...)
}
