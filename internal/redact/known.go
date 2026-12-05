// Package redact holds the rule for keeping resolved secret values out of
// durable storage: the placeholder that replaces them, the shortest value that
// counts, and the Known set a writer redacts against. It imports only the
// standard library, so the secret chain, the run store's writers, the MCP
// client, and the engine can all share it without pulling in each other.
package redact

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Placeholder stands in for a known secret value in text a store writes.
const Placeholder = "[redacted]"

// MinLen is the length from which a value on its own counts as a secret to
// redact, both for Known and for the pieces of an MCP server address. A
// shorter value, such as the 2 in v=2, is too likely to be ordinary text, and
// replacing it everywhere would mangle the message.
const MinLen = 8

// Known is the set of secret values this process has resolved, so a writer can
// replace them before they reach durable storage. The zero value is empty and
// ready to use, and every method is safe for concurrent use.
type Known struct {
	snapshot atomic.Pointer[knownSnapshot]
	values   map[string]struct{}
	mu       sync.Mutex
}

// knownSnapshot is the immutable view Redact reads without taking the lock.
// escaped holds each value as json.Marshal writes it, which is what RedactValue
// looks for before it decodes anything.
type knownSnapshot struct {
	raw     []string
	escaped []string
}

// Add records value. Values under MinLen are ignored, and a value already
// recorded costs only the lock.
func (k *Known) Add(value string) {
	if len(value) < MinLen {
		return
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	if _, seen := k.values[value]; seen {
		return
	}

	if k.values == nil {
		k.values = make(map[string]struct{})
	}

	k.values[value] = struct{}{}
	k.snapshot.Store(buildSnapshot(k.values))
}

// buildSnapshot sorts the values, so the same set always matches in the same
// order, and pairs each with its JSON-escaped form.
func buildSnapshot(values map[string]struct{}) *knownSnapshot {
	raw := slices.Sorted(maps.Keys(values))

	escaped := make([]string, len(raw))
	for idx, value := range raw {
		escaped[idx] = jsonEscape(value)
	}

	return &knownSnapshot{raw: raw, escaped: escaped}
}

// jsonEscape returns value as it appears inside a JSON string, quotes removed,
// so a value holding a quote or an angle bracket still matches encoded output.
func jsonEscape(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return value
	}

	return string(encoded[1 : len(encoded)-1])
}

// Redact returns text with every known value replaced by Placeholder.
func (k *Known) Redact(text string) string {
	snap := k.snapshot.Load()
	if snap == nil {
		return text
	}

	return redactText(text, snap.raw)
}

// RedactValue returns value with every known value replaced in its string
// leaves and map keys, and a number leaf replaced when its whole text is known.
// The result is decoded to plain JSON types, which is what a stored row reads
// back as anyway. Value itself is never modified, and it comes back as is when
// nothing matched.
func (k *Known) RedactValue(value any) any {
	snap := k.snapshot.Load()
	if snap == nil || value == nil {
		return value
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		// The store's own encode fails on the same value and reports it.
		return value
	}

	if !slices.ContainsFunc(snap.escaped, func(escaped string) bool { return bytes.Contains(encoded, []byte(escaped)) }) {
		return value
	}

	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()

	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		// json.Marshal output always decodes. Should it ever fail, dropping the
		// value is what keeps the secret out of the store.
		return Placeholder
	}

	return redactTree(decoded, snap.raw)
}

// redactTree walks a decoded JSON value. Decoding gave it fresh maps and
// slices, so changing them in place leaves the caller's value alone. Two keys
// that redact to the same text keep the value of the key that sorts last, so
// every write of the same value stores the same result.
func redactTree(node any, values []string) any {
	switch typed := node.(type) {
	case string:
		return redactText(typed, values)
	case json.Number:
		if slices.Contains(values, typed.String()) {
			return Placeholder
		}

		return typed
	case []any:
		for idx, item := range typed {
			typed[idx] = redactTree(item, values)
		}

		return typed
	case map[string]any:
		redacted := make(map[string]any, len(typed))
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			redacted[redactText(key, values)] = redactTree(typed[key], values)
		}

		return redacted
	default:
		return node
	}
}

// matchSpan is one byte range of text that holds a known value.
type matchSpan struct {
	start int
	end   int
}

// redactText replaces each merged span with one Placeholder. Spans come from the
// original text, so two values that overlap, such as xxsecret1 and secret1234
// in xxsecret1234, are replaced as one range and leave no tail behind.
func redactText(text string, values []string) string {
	spans := mergedSpans(text, values)
	if len(spans) == 0 {
		return text
	}

	var out strings.Builder

	out.Grow(len(text))

	var last int
	for _, span := range spans {
		out.WriteString(text[last:span.start])
		out.WriteString(Placeholder)

		last = span.end
	}

	out.WriteString(text[last:])

	return out.String()
}

// mergedSpans finds every occurrence of every value in text, overlapping ones
// included, and merges the spans that overlap, in text order.
func mergedSpans(text string, values []string) []matchSpan {
	var spans []matchSpan
	for _, value := range values {
		spans = appendOccurrences(spans, text, value)
	}

	if len(spans) == 0 {
		return nil
	}

	slices.SortFunc(spans, func(left, right matchSpan) int { return cmp.Compare(left.start, right.start) })

	merged := spans[:1]
	for _, span := range spans[1:] {
		last := &merged[len(merged)-1]
		if span.start < last.end {
			last.end = max(last.end, span.end)

			continue
		}

		merged = append(merged, span)
	}

	return merged
}

// appendOccurrences adds a span for each place value starts in text. The search
// resumes one byte after each start, so a value that overlaps itself, such as
// aaaaaaaa in aaaaaaaaa, is covered whole.
func appendOccurrences(spans []matchSpan, text, value string) []matchSpan {
	for offset := 0; offset < len(text); {
		found := strings.Index(text[offset:], value)
		if found < 0 {
			return spans
		}

		start := offset + found
		spans = append(spans, matchSpan{start: start, end: start + len(value)})
		offset = start + 1
	}

	return spans
}

// Holds reports whether value holds Placeholder anywhere, in a string leaf or a
// map key at any depth. It reads a value back from the store, which always
// encodes, so an encode failure reads as no placeholder.
func Holds(value any) bool {
	encoded, err := json.Marshal(value)

	return err == nil && bytes.Contains(encoded, []byte(Placeholder))
}
