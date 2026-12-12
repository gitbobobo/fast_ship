//go:build unix

package codestats

// git 子进程组清理：容器里 fast_ship 常作 PID 1 运行，直接 SIGKILL git 会把
// 它派生的孙进程（传输辅助、索引辅助等）孤儿化，PID 1 不回收时就在容器里
// 积成僵尸。把 git 放进独立进程组，超时取消时按组 SIGKILL，一次性带走整棵
// 子树；WaitDelay 只给管道排水留宽限，防止某个孙进程攥着 stdout 不放把
// Wait 挂死。

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// waitDelay ctx 取消后等待子进程退出/关管道的宽限：进程组 SIGKILL 后秒级
// 内必然退出，5s 只是防御管道排水异常。
const waitDelay = 5 * time.Second

// configureProcessGroup 给命令设置独立进程组与按组终止的 Cancel 钩子。
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// 负数 PID = 按进程组杀。组里已无进程时内核返回 ESRCH，属正常。
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = waitDelay
}

// cleanupProcessGroupOnExit 在主进程早于后代退出、后代仍攥住管道导致
// WaitDelay 到期（exec.ErrWaitDelay）或 ctx 已取消时补杀整个进程组：
// os/exec 在主进程退出后会停止 context watcher，仅靠 Cancel 覆盖不到「主进程
// 已退但孙进程仍活」的路径；此时孙进程仍在原 PGID 中，PGID 不会被复用。
func cleanupProcessGroupOnExit(cmd *exec.Cmd, ctx context.Context, err error) {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	if errors.Is(err, exec.ErrWaitDelay) || ctx.Err() != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
