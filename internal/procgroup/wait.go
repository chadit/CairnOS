package procgroup

import (
	"context"
	"fmt"
	"os/exec"
)

// Wait waits for cmd and, when ctx has ended by then, ends what is left of
// cmd's process group. os/exec stops watching ctx once it reaps the group
// leader, so a cancel that lands after the leader exited would otherwise reach
// nobody. The wait error comes back wrapped, so a caller matches an
// *exec.ExitError or exec.ErrWaitDelay with errors.As or errors.Is.
func Wait(ctx context.Context, cmd *exec.Cmd) error {
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		endRemaining(cmd)
	}

	if waitErr != nil {
		return fmt.Errorf("wait for process group: %w", waitErr)
	}

	return nil
}
