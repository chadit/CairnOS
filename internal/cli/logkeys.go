package cli

// Structured-log attribute keys. They stay apart from the flag, command, and
// trigger constants that happen to share their text, so renaming one of those
// never changes a log line an operator searches for.
const (
	logKeyDir      = "dir"
	logKeyLink     = "link"
	logKeyOrigin   = "origin"
	logKeyRun      = "run"
	logKeySchedule = "schedule"
	logKeyTag      = "tag"
)
