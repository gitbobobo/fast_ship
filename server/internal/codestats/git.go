package codestats

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// gitCommandError 是 git 非零退出时携带 stderr 首行的错误。runGit 的 stderr 是
// 自己收的缓冲（cmd.Output 只在 Stderr 为 nil 时才把 stderr 填进
// exec.ExitError），所以不把缓冲带进错误，上层就只剩一句「exit status 128」，
// 用户看不出是仓库不存在、无权限还是网络不通。
type gitCommandError struct {
	detail string
	err    error
}

func (e *gitCommandError) Error() string { return e.detail }

func (e *gitCommandError) Unwrap() error { return e.err }

// runGit 默认 GitRun 实现：env 追加到当前进程环境（凭证只经环境变量进入
// git，不进 .git/config、不出现在命令行参数），dir 为工作目录。
func runGit(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	return runGitCmd(ctx, nil, dir, env, args...)
}

// runGitWithStdin 与 runGit 相同，但把 stdin 喂给子进程（update-index
// --index-info、cat-file --batch-check 这类需要）。仅包内默认 runner 使用：
// 注入的 Options.GitRun 契约不带 stdin，需要 stdin 的增量调用在注入模式下
// 整体回落全量路径，保持 GitRun 签名与既有假实现完全向后兼容。
func runGitWithStdin(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	return runGitCmd(ctx, stdin, dir, env, args...)
}

// runGitCmd 统一出口：配置进程组（超时按组杀，不留孤儿孙进程）后跑 git。
func runGitCmd(ctx context.Context, stdin []byte, dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	configureProcessGroup(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	cleanupProcessGroupOnExit(cmd, ctx, err)
	if err != nil {
		// git 二进制不存在（PATH 缺失等）按哨兵收敛：调用方 errors.Is 判定。
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return out, fmt.Errorf("%w: %v", ErrNoGit, err)
		}
		if detail := firstLine(stderr.String()); detail != "" {
			return out, &gitCommandError{detail: detail, err: err}
		}
		return out, err
	}
	return out, nil
}

// firstLine 取多行输出的首个非空行（git 的失败原因总在第一行，后续是提示）。
func firstLine(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// gitEnvAuth 为带凭证的克隆 URL 生成 git 环境变量：http.<scheme>://<host>/.extraheader
// 按 URL 范围注入请求头（git 只对匹配 scheme+host 的请求携带，不随重定向
// 外泄到其它主机），GIT_TERMINAL_PROMPT=0 防交互挂起。HeaderValue 为空
// （本地测试仓库无凭证）时不注入任何配置。
func gitEnvAuth(spec Spec) []string {
	if spec.HeaderValue == "" {
		return []string{"GIT_TERMINAL_PROMPT=0"}
	}
	// 取 scheme://host/（host 含端口）；URL 解析失败退回全局 http.extraheader
	// 兜底——宁可范围宽也不能把凭证写进仓库配置。
	key := "http.extraheader"
	if schemeEnd := strings.Index(spec.CloneURL, "://"); schemeEnd > 0 {
		rest := spec.CloneURL[schemeEnd+3:]
		host := rest
		if slash := strings.Index(rest, "/"); slash >= 0 {
			host = rest[:slash]
		}
		if host != "" {
			key = "http." + spec.CloneURL[:schemeEnd] + "://" + host + "/.extraheader"
		}
	}
	return []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=" + key,
		"GIT_CONFIG_VALUE_0=" + spec.HeaderName + ": " + spec.HeaderValue,
	}
}

// caEnv 把集成自定义 CA 落成临时 PEM（0600）并返回 GIT_SSL_CAINFO 环境项：
// Forgejo 自签实例的 git 传输要用它，否则 API 走得通、克隆却因证书校验失败。
// cleanup 必须在本轮 git 调用全部结束后调用。
func caEnv(spec Spec) (env []string, cleanup func(), err error) {
	if strings.TrimSpace(spec.CACertPEM) == "" {
		return nil, func() {}, nil
	}
	f, err := os.CreateTemp("", "codestats-ca-*.pem")
	if err != nil {
		return nil, nil, err
	}
	name := f.Name()
	remove := func() { _ = os.Remove(name) }
	if _, err := f.WriteString(spec.CACertPEM); err != nil {
		f.Close()
		remove()
		return nil, nil, err
	}
	if err := f.Close(); err != nil {
		remove()
		return nil, nil, err
	}
	return []string{"GIT_SSL_CAINFO=" + name}, remove, nil
}

// gitEnvPlain 只关交互，不带凭证。
func gitEnvPlain() []string { return []string{"GIT_TERMINAL_PROMPT=0"} }
