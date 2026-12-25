package bezhook

import "syscall"

// endWithParent makes the kernel stop a provider when BezHook is killed. An
// orphaned tunnel would keep a public address on a local port that some other
// program may open later.
func endWithParent(attr *syscall.SysProcAttr) { attr.Pdeathsig = syscall.SIGTERM }
