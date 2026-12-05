package engine

import "errors"

// Sentinel errors for the engine package. Run and action failures carry
// canonical cairnerr codes instead; these sentinels cover the argument and
// configuration checks underneath that machinery.
var (
	// ErrNilWorkflow reports RunWorkflow called without a parsed workflow.
	ErrNilWorkflow = errors.New("nil workflow")

	// ErrNilRun reports ReplayRun called without the prior run to seed from.
	ErrNilRun = errors.New("nil run")

	// ErrRunNotHeld reports ResumeRun called on a run that is not parked. Only a
	// held run may resume; a terminal run whose approval gate was orphaned by a
	// failure or cancel that beat the park must stay terminal.
	ErrRunNotHeld = errors.New("run not held")

	// ErrRedactedInput is the cause behind a replay or resume refused because
	// the writer replaced a secret in the run's stored inputs.
	ErrRedactedInput = errors.New("stored run input is redacted")

	// ErrNoSecretSource reports a secrets reference with no secret source
	// configured on the engine.
	ErrNoSecretSource = errors.New("no secret source configured")

	// ErrNonScalarEmbed reports a reference embedded in surrounding text that
	// resolved to an object or a list; only scalars render into strings.
	ErrNonScalarEmbed = errors.New("embedded reference resolves to a non-scalar value")
)
