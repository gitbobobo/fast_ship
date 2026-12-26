package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/githubapi"
	"github.com/godbobo/fast_ship/server/internal/model"
)

// 真实 Git + SQLite，只有远程平台与 T3 替换为内存适配器。执行提示词里的
// 补取与 diff 命令，证明即使审查目录脏且缺少目标对象也不影响开发者。
func TestReviewObjectsE2E(t *testing.T) {
	ctx := context.Background()
	git := func(dir string, args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(d, v string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d, "file"), []byte(v+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	src, root := t.TempDir(), t.TempDir()
	git(src, "init", "-b", "main")
	git(src, "config", "user.name", "Tester")
	git(src, "config", "user.email", "test@example.org")
	write(src, "base")
	git(src, "add", "file")
	git(src, "commit", "-m", "base")
	base := git(src, "rev-parse", "HEAD")
	git(root, "clone", "--no-local", src, ".")
	write(root, "staged")
	git(root, "add", "file")
	write(root, "dirty")
	git(src, "switch", "-c", "topic")
	write(src, "changed")
	git(src, "commit", "-am", "topic")
	head := git(src, "rev-parse", "HEAD")
	snapshot := func() string {
		return git(root, "show-ref") + git(root, "worktree", "list", "--porcelain") + git(root, "diff") + git(root, "diff", "--cached")
	}
	before := snapshot()
	e := newReviewEngineEnv(t)
	repo := e.project.GithubOwner + "/" + e.project.GithubRepo
	now := time.Now().UTC()
	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-objects")
	createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")
	t3 := &fakeReviewT3{createFn: func(_ context.Context, _, _ string, r *T3CreateThreadRequest) (*T3ThreadLaunchResult, bool, error) {
		if r.Workspace.Type != "root" || r.Workspace.BaseRef != nil || r.Workspace.StartFromOrigin != nil {
			t.Fatalf("workspace: %+v", r.Workspace)
		}
		return &T3ThreadLaunchResult{ThreadId: *r.ThreadId}, true, nil
	}}
	review := e.withT3(t3, nil)
	e.svc.db.Create(&model.ReviewPullRequest{IntegrationID: model.ForgeIntegrationBuiltinGitHubID, RepoFullName: repo, PRNumber: 42, ProjectID: e.project.ID, UserID: e.user.ID, InstallationID: 42, HeadSHA: head, RoundNumber: 1, UpdatedAt: now})
	launch := func(baseSHA string) *model.ReviewRun {
		t.Helper()
		e.fake.SetPR(repo, 42, &githubapi.PullRequest{RepoFullName: repo, Number: 42, HeadSHA: head, BaseSHA: baseSHA, BaseRef: "main"})
		run := e.seedRun(t, repo, 42, head, model.ReviewRunDispatched, now)
		e.svc.db.Model(run).Updates(map[string]any{"base_ref": "main", "environment_id": env.ID, "model": run.ID, "dispatch_started_at": now})
		review.launchRun(ctx, run.ID, now)
		e.svc.db.First(run, "id = ?", run.ID)
		return run
	}
	run := launch(base)
	if run.BaseSHA != base || run.DispatchedAt == nil || run.WorktreeState != model.ReviewWorktreeRemoved {
		t.Fatalf("未派发: %+v", run)
	}
	review.retryFailedPreparations(now)
	if len(t3.prepCalls) != 0 {
		t.Fatal("root 审查触发工作树准备重试")
	}
	prompt := t3.created[0].Message.Text
	fetch := regexp.MustCompile("git fetch [^`]+").FindString(prompt)
	if fetch == "" {
		t.Fatal("缺少补取指令")
	}
	git(root, strings.Fields(fetch)[1:]...)
	if _, err := os.Stat(filepath.Join(root, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatal("写入了 FETCH_HEAD")
	}
	if !strings.Contains(prompt, "git diff "+base+"..."+head) || !strings.Contains(git(root, "diff", base+"..."+head), "+changed") || git(root, "show", head+":file") != "changed" || before != snapshot() {
		t.Fatal("审查对象错误或改变了本地工作目录")
	}
	token := regexp.MustCompile("fsr_[a-zA-Z0-9_-]+").FindString(prompt)
	if _, err := review.ResolveRunToken(ctx, token, true, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := review.AgentHistory(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := review.AgentSubmitResult(ctx, run.ID, []byte(`{"summary":"ok","findings":[],"prior":[],"ui_changed":false,"ui_changed_since_last_visual":false}`)); err != nil {
		t.Fatal(err)
	}
	second := launch(strings.Repeat("a", 40))
	if second.BaseSHA != base || second.DispatchedAt == nil {
		t.Fatalf("同轮基线漂移: %+v", second)
	}
	for i := 0; i < 2; i++ {
		if err := review.AgentSubmitResult(ctx, second.ID, []byte(`{"error":"objects_unavailable"}`)); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.db.First(second, "id = ?", second.ID)
	if second.Status != model.ReviewRunFailed || second.ErrorCode != "objects_unavailable" {
		t.Fatal("缺对象未及时失败")
	}
	invalid := launch("invalid")
	if invalid.Status != model.ReviewRunFailed || len(t3.created) != 2 {
		t.Fatal("无效基线不能建线程")
	}
	review.archiveRuns(now.Add(time.Minute))
	review.cleanupWorktrees(now.Add(time.Minute))
	if len(t3.archived) != 2 {
		t.Fatalf("应归档两个线程，实际 %v", t3.archived)
	}
	review.CleanupBeforeProjectDelete(ctx, e.project.ID)
	if len(t3.threadWTCalls)+t3.listCalls+len(t3.removed) != 0 {
		t.Fatal("root 审查触发了工作区回收")
	}
}

func TestReviewObjectID(t *testing.T) {
	for _, v := range []string{"", "main", "--all", strings.Repeat("0", 40), strings.Repeat("x", 40), strings.Repeat("a", 39)} {
		if reviewObjectID(v) {
			t.Errorf("非法 SHA %q", v)
		}
	}
}
