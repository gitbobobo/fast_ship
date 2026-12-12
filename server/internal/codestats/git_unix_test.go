//go:build unix

package codestats

// 进程组清理：runGit 超时取消时必须按进程组 SIGKILL——容器里 fast_ship 作
// PID 1 直启时没有 init 代收，直接杀 git 会把攥着管道的孙进程孤儿化/僵尸化。

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// hang 别名：git 起一个 sh，sh 派生后台 sleep（孙进程）并 wait——孙进程与
// sh 同进程组、共同攥着 stdout 管道，是「直接杀 git 杀不干净」的最小复现。
// stdout 首行是孙进程 PID（echo $!）。
const hangAlias = "alias.codestats-hang=!sh -c 'sleep 120 & echo $!; wait'"

// TestRunGitTimeoutKillsGrandchild ctx 超时后 runGit 必须按时返回，且孙进程
// 已随进程组被 SIGKILL（不留活孤儿；PID 1 不回收也不会变成僵尸）。
func TestRunGitTimeoutKillsGrandchild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	// 单独一轮只拿孙进程 PID：sleep 后台启动后 echo $! 到 stdout。
	start := time.Now()
	out, err := runGit(ctx, t.TempDir(), nil, "-c", hangAlias, "codestats-hang")
	if elapsed := time.Since(start); err == nil || elapsed > 10*time.Second {
		t.Fatalf("runGit 必须按时返回错误（elapsed=%v, err=%v）", elapsed, err)
	}
	firstLine := firstLine(string(out))
	pid, perr := strconv.Atoi(strings.TrimSpace(firstLine))
	if perr != nil {
		t.Fatalf("无法解析孙进程 PID: %q (err=%v, out=%q)", firstLine, err, out)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if killErr := syscall.Kill(pid, 0); killErr != nil {
			if errors.Is(killErr, syscall.ESRCH) {
				return // 孙进程已退出
			}
			t.Fatalf("kill -0 %d: %v", pid, killErr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("孙进程 %d 在超时后仍存活（未按进程组终止）", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestRunGitAliasCompletesNormally 无超时场景不受进程组配置影响：正常跑完、
// 输出原样返回。
func TestRunGitAliasCompletesNormally(t *testing.T) {
	out, err := runGit(context.Background(), t.TempDir(), nil,
		"-c", "alias.codestats-echo=!sh -c 'echo hi'", "codestats-echo")
	if err != nil {
		t.Fatalf("runGit: %v", err)
	}
	if strings.TrimSpace(string(out)) != "hi" {
		t.Fatalf("out=%q", out)
	}
}

// TestRunGitMainExitsEarlyKillsPipeGrandchild 主进程先退出但孙进程仍攥住
// stdout 管道时，WaitDelay 到期后 cleanupProcessGroupOnExit 必须补杀进程组，
// 孙进程不能残留存活。
func TestRunGitMainExitsEarlyKillsPipeGrandchild(t *testing.T) {
	// sh 派生后台 sleep（继承 stdout），打印其 PID 后立刻退出（不 wait）。
	const orphanAlias = "alias.codestats-orphan=!sh -c 'sleep 120 & echo $!'"
	start := time.Now()
	out, err := runGit(context.Background(), t.TempDir(), nil, "-c", orphanAlias, "codestats-orphan")
	if elapsed := time.Since(start); err == nil || elapsed > 10*time.Second {
		t.Fatalf("期望 WaitDelay 到期返回错误（elapsed=%v, err=%v）", elapsed, err)
	}
	pidLine := firstLine(string(out))
	pid, perr := strconv.Atoi(strings.TrimSpace(pidLine))
	if perr != nil {
		t.Fatalf("无法解析孙进程 PID: %q (err=%v, out=%q)", pidLine, err, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if killErr := syscall.Kill(pid, 0); killErr != nil {
			if errors.Is(killErr, syscall.ESRCH) {
				return
			}
			t.Fatalf("kill -0 %d: %v", pid, killErr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("主进程早退后孙进程 %d 仍存活", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
