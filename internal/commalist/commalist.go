// Package commalist parses the comma-separated lists that environment
// variables, CLI flags, and memory-file front matter carry. It imports nothing
// from this module, so config, memory, and the CLI share one parser without a
// dependency between them.
package commalist

import "strings"

// Split returns the entries of a comma-separated list, each trimmed of
// surrounding whitespace, with empty entries dropped. Order, repeated
// entries, and whitespace inside an entry are kept as written. A list with no
// entries, blank or only commas, returns nil.
func Split(raw string) []string {
	var entries []string

	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			entries = append(entries, trimmed)
		}
	}

	return entries
}
