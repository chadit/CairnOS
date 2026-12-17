package builtins

// Structured-log attribute keys. They stay apart from the param, meta, and
// wire constants that happen to share their text, so renaming one of those
// never changes a log line an operator searches for.
const (
	logKeyError  = "error"
	logKeyHost   = "host"
	logKeyNew    = "new"
	logKeyOld    = "old"
	logKeyPath   = "path"
	logKeyRef    = "ref"
	logKeySource = "source"
)
