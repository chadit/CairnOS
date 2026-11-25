package procgroup

import (
	"context"
	"os/exec"
)

// Wait waits for cmd and, when ctx has ended by then, ends what is left of
// cmd's process group. os/exec stops watching ctx once it reaps the group
// leader, so a cancel that lands after the leader exited would otherwise reach
// nobody. The wait error comes back as os/exec returned it.
func Wait(ctx context.Context, cmd *exec.Cmd) error {
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		endRemaining(cmd)
	}

	//nolint:wrapcheck // callers match on *exec.ExitError and exec.ErrWaitDelay themselves
	return waitErr
}
