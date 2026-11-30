package chat

import "github.com/chadit/CairnOS/pkg/runner"

// RunWorkflowToolName is the registry name of the confirmation-gated workflow trigger the
// chat agent holds. It is the one tool whose call the chat agent
// intercepts instead of executing: a call raises a confirmation gate rather
// than running anything.
const RunWorkflowToolName = "run_workflow"

// run_workflow tool argument keys.
const (
	argWorkflow = "workflow"
	argInputs   = "inputs"
)

// JSON Schema keywords the tools' Describe schemas repeat.
const (
	schemaType        = "type"
	schemaObject      = "object"
	schemaString      = "string"
	schemaDescription = "description"
	schemaProperties  = "properties"
	schemaRequired    = "required"
)

// runWorkflowSpec is the descriptor side of the confirmation gate. The driver
// only needs this spec: applyDecision intercepts every run_workflow call and
// turns it into a ConfirmationRequired event, so nothing executes the tool.
// The description tells the driver that a call proposes a workflow for the
// user to confirm, so the model knows the tool is a request, not an action.
func runWorkflowSpec() runner.ToolSpec {
	return runner.ToolSpec{
		Name: RunWorkflowToolName,
		Description: "Propose running a CairnOS workflow. " +
			"Calling this does not run anything: it asks the user to confirm the workflow and its inputs first, " +
			"and only an explicit approval triggers the run. Use it when the conversation calls for real work, " +
			"naming the workflow and any inputs it needs.",
		InputSchema: map[string]any{
			schemaType: schemaObject,
			schemaProperties: map[string]any{
				argWorkflow: map[string]any{
					schemaType:        schemaString,
					schemaDescription: "the workflow name to run",
				},
				argInputs: map[string]any{
					schemaType:        schemaObject,
					schemaDescription: "inputs the workflow declares",
				},
			},
			schemaRequired: []string{argWorkflow},
		},
	}
}

// proposalFrom reads a run_workflow tool call's arguments into a Proposal. The
// estimated budget is filled by the caller from the workflow definition or the
// turn cap, since the tool arguments do not carry it.
func proposalFrom(arguments map[string]any) Proposal {
	name, _ := arguments[argWorkflow].(string)
	inputs, _ := arguments[argInputs].(map[string]any)

	return Proposal{WorkflowName: name, Inputs: inputs}
}
