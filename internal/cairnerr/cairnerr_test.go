package cairnerr_test

import (
	"errors"
	"testing"

	"github.com/chadit/CairnOS/internal/cairnerr"
)

// errCause stands in for whatever a wrapped failure happened to be.
var errCause = errors.New("a dial that timed out")

func TestEqualComparesTheWireFormOnly(t *testing.T) {
	t.Parallel()

	const (
		code    = "runner.flaky"
		message = "second attempt failed"
	)

	cases := []struct {
		first  *cairnerr.Error
		second *cairnerr.Error
		name   string
		want   bool
	}{
		{name: "both absent", want: true},
		{name: "one absent", second: &cairnerr.Error{Code: code, Message: message}},
		{
			name:   "same code and message",
			first:  &cairnerr.Error{Code: code, Message: message},
			second: &cairnerr.Error{Code: code, Message: message},
			want:   true,
		},
		{
			// The reason this function exists: a value read back out of a store
			// has no cause, and the one that went in may have had one. They
			// describe the same failure.
			name:   "same wire form, different cause",
			first:  &cairnerr.Error{Code: code, Message: message, Cause: errCause},
			second: &cairnerr.Error{Code: code, Message: message},
			want:   true,
		},
		{
			name:   "different code",
			first:  &cairnerr.Error{Code: "runner.timeout", Message: message},
			second: &cairnerr.Error{Code: code, Message: message},
		},
		{
			name:   "different message",
			first:  &cairnerr.Error{Code: code, Message: "first attempt failed"},
			second: &cairnerr.Error{Code: code, Message: message},
		},
		{
			name:   "same details",
			first:  (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", "2"),
			second: (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", "2"),
			want:   true,
		},
		{
			// A store decodes a number back as whatever its codec chose, so the
			// details are compared as they read rather than by dynamic type.
			name:   "a detail that changed type in transit",
			first:  (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", 2),
			second: (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", "2"),
			want:   true,
		},
		{
			name:   "different details",
			first:  (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", "2"),
			second: (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", "3"),
		},
		{
			name:   "a detail the other does not carry",
			first:  (&cairnerr.Error{Code: code, Message: message}).WithDetail("attempt", "2"),
			second: &cairnerr.Error{Code: code, Message: message},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := cairnerr.Equal(testCase.first, testCase.second); got != testCase.want {
				t.Fatalf("Equal(%v, %v) = %t, want %t",
					testCase.first, testCase.second, got, testCase.want)
			}
		})
	}
}

// TestUnwrapExposesTheCause proves the cause stays on the chain, so a caller
// can still match the underlying failure with errors.Is even though Equal
// leaves the cause out.
func TestUnwrapExposesTheCause(t *testing.T) {
	t.Parallel()

	wrapped := &cairnerr.Error{Code: "runner.flaky", Message: "second attempt failed", Cause: errCause}

	if !errors.Is(wrapped, errCause) {
		t.Fatal("the wrapped cause is no longer reachable with errors.Is")
	}
}

// TestErrorTextNamesCodeAndMessage pins the text both error types print, which
// is what logs and the aggregated API message show a reader.
func TestErrorTextNamesCodeAndMessage(t *testing.T) {
	t.Parallel()

	const emptyListText = "no errors"

	first := &cairnerr.Error{Code: "workflow.invalid", Message: "unknown input \"surprise\""}
	second := &cairnerr.Error{Code: "workflow.cycle", Message: "dependency cycle: a -> b -> a"}

	cases := []struct {
		err  error
		name string
		want string
	}{
		{name: "one error", err: first, want: "workflow.invalid: unknown input \"surprise\""},
		{name: "list of none", err: cairnerr.Errors{}, want: emptyListText},
		{name: "nil list", err: cairnerr.Errors(nil), want: emptyListText},
		{name: "list of one", err: cairnerr.Errors{first}, want: "1 error(s): workflow.invalid: unknown input \"surprise\""},
		{
			name: "list of several",
			err:  cairnerr.Errors{first, second},
			want: "2 error(s): workflow.invalid: unknown input \"surprise\"; workflow.cycle: dependency cycle: a -> b -> a",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := testCase.err.Error(); got != testCase.want {
				t.Fatalf("Error() = %q, want %q", got, testCase.want)
			}
		})
	}
}
