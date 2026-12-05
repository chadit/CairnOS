package redact_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/chadit/CairnOS/internal/redact"
)

// Fake values for the redaction cases. None is a real credential.
const (
	fakeToken       = "fake-token-0001"
	fakeShortValue  = "fake5"
	fakeMarkupValue = `fake"quote<tag>0001`
	fakeDigitsValue = "12345678"
)

// The output fields more than one case uses.
const (
	headerKey = "header"
	itemsKey  = "items"
	bodyKey   = "body"
)

// knownWith returns a set holding values, the state a writer sees once the
// chain has resolved them.
func knownWith(values ...string) *redact.Known {
	var known redact.Known
	for _, value := range values {
		known.Add(value)
	}

	return &known
}

func TestKnownKeepsAValueUnderTheLengthFloor(t *testing.T) {
	t.Parallel()

	known := knownWith(fakeShortValue)

	text := "code " + fakeShortValue
	if got := known.Redact(text); got != text {
		t.Fatalf("Redact = %q, want %q kept because it is under 8 bytes", got, text)
	}
}

func TestKnownRedactValueFindsAValueWithQuoteAndAngleBracketInNestedOutput(t *testing.T) {
	t.Parallel()

	known := knownWith(fakeMarkupValue)

	output := map[string]any{
		itemsKey: []any{map[string]any{headerKey: "token " + fakeMarkupValue + " end"}},
	}

	encoded, err := json.Marshal(known.RedactValue(output))
	if err != nil {
		t.Fatalf("encode redacted value: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode redacted value: %v", err)
	}

	want := map[string]any{itemsKey: []any{map[string]any{headerKey: "token " + redact.Placeholder + " end"}}}
	if !reflect.DeepEqual(decoded, want) {
		t.Fatalf("RedactValue = %s, want %v", encoded, want)
	}
}

func TestKnownRedactValueLeavesTheCallersValueUntouched(t *testing.T) {
	t.Parallel()

	known := knownWith(fakeToken)

	output := map[string]any{"token": fakeToken}
	known.RedactValue(output)

	if output["token"] != fakeToken {
		t.Fatalf("caller's map holds %q after RedactValue, want the real value kept", output["token"])
	}
}

func TestKnownRedactsALongerValueWholeWhenItContainsAShorterOne(t *testing.T) {
	t.Parallel()

	longer := fakeToken + "-extended"
	known := knownWith(fakeToken, longer)

	if got := known.Redact("x " + longer + " y"); got != "x "+redact.Placeholder+" y" {
		t.Fatalf("Redact = %q, want the longer value replaced whole", got)
	}
}

// TestKnownRedactValueReplacesOnlyTheLeavesThatHoldASecret checks that a match
// replaces the string, key, or number it sits in and keeps the rest of the
// output, including a number that merely contains the secret's digits.
func TestKnownRedactValueReplacesOnlyTheLeavesThatHoldASecret(t *testing.T) {
	t.Parallel()

	known := knownWith(fakeDigitsValue, fakeToken)

	cases := []struct {
		output any
		name   string
		want   string
	}{
		{
			name:   "number containing the secret digits keeps every field",
			output: map[string]any{"id": 991234567800, "name": "ok", "note": "token " + fakeToken},
			want:   `{"id":991234567800,"name":"ok","note":"token [redacted]"}`,
		},
		{
			name:   "number leaf equal to a secret",
			output: map[string]any{"pin": 12345678, "count": 3},
			want:   `{"count":3,"pin":"[redacted]"}`,
		},
		{
			name:   "nested maps and slices",
			output: map[string]any{"pages": []any{map[string]any{"auth": "Bearer " + fakeToken}, []any{fakeToken, "plain"}}},
			want:   `{"pages":[{"auth":"Bearer [redacted]"},["[redacted]","plain"]]}`,
		},
		{
			name:   "secret as a map key",
			output: map[string]any{fakeToken: "value", "other": "kept"},
			want:   `{"[redacted]":"value","other":"kept"}`,
		},
		{
			name:   "two keys that redact alike keep the value of the key that sorts last",
			output: map[string]any{fakeToken: "token key", fakeDigitsValue: "digits key"},
			want:   `{"[redacted]":"token key"}`,
		},
	}

	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			// Go randomizes map iteration on every range, so one call could pass by
			// luck on a walk in map order; every call has to give the same result.
			for range mapOrderTries {
				encoded, err := json.Marshal(known.RedactValue(row.output))
				if err != nil {
					t.Fatalf("encode redacted value: %v", err)
				}

				if string(encoded) != row.want {
					t.Fatalf("RedactValue = %s, want %s", encoded, row.want)
				}
			}
		})
	}
}

// mapOrderTries is how many times a redaction case runs. A walk in map order
// picks either of two colliding keys' values on each call, so 200 calls all
// giving the expected one by chance is far below one in a billion.
const mapOrderTries = 200

// TestKnownRedactsTwoOverlappingValuesAsOneRange checks that two values sharing
// bytes at different offsets leave no tail of either behind.
func TestKnownRedactsTwoOverlappingValuesAsOneRange(t *testing.T) {
	t.Parallel()

	known := knownWith("xxsecret1", "secret1234")

	if got, want := known.Redact("got xxsecret1234 back"), "got "+redact.Placeholder+" back"; got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}
}

func TestKnownAddAndRedactRunTogetherSafely(t *testing.T) {
	t.Parallel()

	var (
		known redact.Known
		group sync.WaitGroup
	)

	values := []string{"fake-concurrent-01", "fake-concurrent-02", "fake-concurrent-03"}

	for _, value := range values {
		group.Go(func() { known.Add(value) })
		group.Go(func() { known.Redact(value) })
	}

	group.Wait()

	for _, value := range values {
		if got := known.Redact(value); got != redact.Placeholder {
			t.Fatalf("Redact(%q) = %q after every Add finished, want %q", value, got, redact.Placeholder)
		}
	}
}

// BenchmarkKnownRedactValue measures what RedactValue adds to one store write
// for a typical action output: nothing resolved, a resolved value the output
// does not hold, and one it does.
func BenchmarkKnownRedactValue(b *testing.B) {
	body := strings.Repeat("a typical response line\n", 64)
	output := map[string]any{
		"status_code": 200,
		bodyKey:       body,
		"headers":     map[string]any{"content-type": "application/json"},
	}

	resolved := func(b *testing.B) *redact.Known {
		b.Helper()

		var known redact.Known
		known.Add(fakeToken)

		return &known
	}

	cases := []struct {
		known  *redact.Known
		output map[string]any
		name   string
	}{
		{name: "nothing resolved", known: &redact.Known{}, output: output},
		{name: "resolved, no match", known: resolved(b), output: output},
		{name: "resolved, match", known: resolved(b), output: map[string]any{bodyKey: body + fakeToken}},
	}

	for _, bench := range cases {
		b.Run(bench.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				bench.known.RedactValue(bench.output)
			}
		})
	}
}

// TestHoldsFindsThePlaceholderAtAnyDepth checks the read-back test replay and
// resume use on stored inputs and outputs.
func TestHoldsFindsThePlaceholderAtAnyDepth(t *testing.T) {
	t.Parallel()

	cases := []struct {
		value any
		name  string
		want  bool
	}{
		{name: "whole string", value: redact.Placeholder, want: true},
		{name: "inside a string", value: "token=" + redact.Placeholder, want: true},
		{name: "nested value", value: map[string]any{itemsKey: []any{"untouched", map[string]any{headerKey: redact.Placeholder}}}, want: true},
		{name: "map key", value: map[string]any{redact.Placeholder: 1}, want: true},
		{name: "no placeholder", value: map[string]any{itemsKey: []any{"plain text", 3}}, want: false},
		{name: "nil", value: nil, want: false},
	}

	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			if got := redact.Holds(row.value); got != row.want {
				t.Fatalf("Holds(%#v) = %v, want %v", row.value, got, row.want)
			}
		})
	}
}
