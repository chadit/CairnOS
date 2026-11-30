package agentloop

import "errors"

// Reasons the loop refuses a delegate ask before any child spawns. Their text
// is the transcript note and step output the driver reads.
var (
	// errDelegateNoGoal refuses an ask that names no goal.
	errDelegateNoGoal = errors.New("delegate requires a non-empty goal")

	// errDelegateNoBudget refuses an ask once the parent's spend has reached
	// its budget, leaving nothing to hand the child.
	errDelegateNoBudget = errors.New("no budget headroom remains")
)

// Canonical agent.* error codes the loop owns.
const (
	// CodeMaxIterations marks a loop that used every driver iteration
	// without reaching a final answer.
	CodeMaxIterations = "agent.max_iterations"
	// CodeBudgetExhausted marks a loop whose estimated spend reached the
	// action's budget_usd.
	CodeBudgetExhausted = "agent.budget_exhausted"
	// CodeBadToolCall marks two consecutive driver turns that were
	// unparseable or named a tool outside the allowlist.
	CodeBadToolCall = "agent.bad_tool_call"
	// CodeDriverIncapable marks a driver that is not registered or lacks
	// native tool calling (runner.ToolCaller).
	CodeDriverIncapable = "agent.driver_incapable"
	// CodeDelegateBypassed marks DelegateTool.Execute running outside the
	// loop's interception, which the loop refuses so an unwalled child can
	// never spawn.
	CodeDelegateBypassed = "agent.delegate_bypassed"
)
