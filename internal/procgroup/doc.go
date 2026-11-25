// Package procgroup ends a command together with every process it forked. The
// command starts in a process group of its own, and its cancel signals that
// group, so a script that runs its real work as a child cannot leave the child
// running after the command is canceled.
//
// The cancel acts only the first time it runs, and what it sends depends on
// the signal the caller picks:
//
//   - SIGKILL goes out and then repeats every few milliseconds until the group
//     is empty. If the group still has members when the command's WaitDelay
//     has passed, they get one last SIGKILL. One SIGKILL to a group can miss a
//     child that is mid-fork on macOS, and the repeat catches it.
//   - Any other signal, such as SIGTERM, goes out once, because a second one
//     would kill the cleanup a trap runs in answer to the first. If the group
//     still has members when WaitDelay has passed, they get SIGKILL, which ends
//     a child the first signal missed or one that ignores it.
//   - A WaitDelay of 0 means the first signal is the only one.
//
// Wait runs the cancel itself when the context has ended by the time the
// command's Wait returns and os/exec never ran it, which happens when the
// cancel lands after the leader exited. The same rules apply, with WaitDelay
// counted from that moment.
//
// Windows has no process group to signal. KillOnCancel builds only where one
// exists, and Wait there only waits.
package procgroup
