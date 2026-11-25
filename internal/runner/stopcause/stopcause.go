// Package stopcause builds the error a runner returns when its context ended
// a call, so every runner tells a canceled call from a timed-out one the same
// way, in its code and in its message.
package stopcause

import (
	"context"
	"errors"

	"github.com/chadit/CairnOS/pkg/runner"
)

// Wrap classifies cause for a call whose context ctx has already ended. A
// passed deadline gives a transient <name>.timeout, which a retry under a fresh
// deadline can clear. Any other ending gives a permanent <name>.canceled,
// because someone asked the call to stop and a retry would start it again. One
// check picks both the code and the message.
func Wrap(ctx context.Context, cause error, name, subject string) *runner.Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &runner.Error{
			Class:   runner.ClassTransient,
			Code:    name + ".timeout",
			Message: subject + " timed out",
			Cause:   cause,
		}
	}

	return &runner.Error{
		Class:   runner.ClassPermanent,
		Code:    name + ".canceled",
		Message: subject + " canceled",
		Cause:   cause,
	}
}
