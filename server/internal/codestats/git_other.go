//go:build !unix

package codestats

import (
	"context"
	"os/exec"
)

// configureProcessGroup 非 Unix 平台没有进程组语义（syscall.SysProcAttr
// 无 Setpgid），退回 os/exec 默认行为：只终止直接子进程。
func configureProcessGroup(cmd *exec.Cmd) {}

func cleanupProcessGroupOnExit(cmd *exec.Cmd, ctx context.Context, err error) {}
