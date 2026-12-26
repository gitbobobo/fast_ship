package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/godbobo/fast_ship/server/internal/githubapi"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/githubapp"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// INT-135 第二轮审查修复测试：仓库键小写（W1）、同步中段 epoch 守卫（W2）、
// UTF-8 状态截断（W3）、installation_id 不覆盖（N5）、派发成功路径（N2）。

// TestReviewRepoCaseNormalization W1：项目仓库写成 GitHub 规范大小写、
// webhook 全小写时只落一套账；连续两轮共用同一本总账。
func TestReviewRepoCaseNormalization(t *testing.T) {
	e := newReviewEngineEnv(t)
	e.project.GithubOwner, e.project.GithubRepo = "Gitbobobo", "Fast_Ship"
	if err := e.svc.db.Model(e.project).Updates(map[string]any{
		"github_owner": "Gitbobobo", "github_repo": "Fast_Ship"}).Error; err != nil {
		t.Fatalf("rename project repo: %v", err)
	}
	e.enableReview(t)
	repo := "gitbobobo/fast_ship"
	ctx := context.Background()
	now := time.Now().UTC()

	if err := e.review.HandleGitHubWebhook(ctx, "pull_request", "d-c1",
		prPayload("opened", repo, 91, "sha-c1", false, false)); err != nil {
		t.Fatalf("webhook 1: %v", err)
	}
	e.svc.db.Model(&model.ReviewDebounce{}).
		Where("repo_full_name = ? AND pr_number = 91", repo).
		Update("fire_at", now.Add(-time.Second))
	e.fake.SetPR(repo, 91, &githubapi.PullRequest{HeadSHA: "sha-c1"})
	e.review.processDueDebounces(now.Add(time.Second))

	// 第二次推送：把首个 seen 行的 pr_updated_at 改旧，防过期 SHA 判定吞掉。
	e.svc.db.Model(&model.ReviewSeenSHA{}).Where("head_sha = 'sha-c1'").
		Update("pr_updated_at", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := e.review.HandleGitHubWebhook(ctx, "pull_request", "d-c2",
		prPayload("synchronize", repo, 91, "sha-c2", false, false)); err != nil {
		t.Fatalf("webhook 2: %v", err)
	}
	e.svc.db.Model(&model.ReviewDebounce{}).
		Where("repo_full_name = ? AND pr_number = 91", repo).
		Update("fire_at", now.Add(-time.Second))
	e.fake.SetPR(repo, 91, &githubapi.PullRequest{HeadSHA: "sha-c2"})
	e.review.processDueDebounces(now.Add(2 * time.Second))

	// 只有一本账，键全小写，轮次连续推进到 2。
	var ledgers []model.ReviewPullRequest
	if err := e.svc.db.Where("pr_number = 91").Find(&ledgers).Error; err != nil {
		t.Fatalf("ledgers: %v", err)
	}
	if len(ledgers) != 1 || ledgers[0].RepoFullName != repo {
		t.Fatalf("ledgers = %+v, want 1 row keyed %q", ledgers, repo)
	}
	if ledgers[0].RoundNumber != 2 || ledgers[0].HeadSHA != "sha-c2" {
		t.Fatalf("ledger round/head = %d/%q, want 2/sha-c2", ledgers[0].RoundNumber, ledgers[0].HeadSHA)
	}
	var mixedRuns, mixedDebounce, mixedSeen int64
	e.svc.db.Model(&model.ReviewRun{}).
		Where("pr_number = 91 AND repo_full_name <> ?", repo).Count(&mixedRuns)
	e.svc.db.Model(&model.ReviewDebounce{}).
		Where("repo_full_name <> lower(repo_full_name)").Count(&mixedDebounce)
	e.svc.db.Model(&model.ReviewSeenSHA{}).
		Where("pr_number = 91 AND repo_full_name <> ?", repo).Count(&mixedSeen)
	if mixedRuns+mixedDebounce+mixedSeen != 0 {
		t.Fatalf("mixed-case rows: runs=%d debounce=%d seen=%d", mixedRuns, mixedDebounce, mixedSeen)
	}
	var rounds []int
	if err := e.svc.db.Model(&model.ReviewRun{}).
		Where("repo_full_name = ? AND pr_number = 91", repo).
		Distinct().Order("round_number").Pluck("round_number", &rounds).Error; err != nil {
		t.Fatalf("rounds: %v", err)
	}
	if len(rounds) != 2 || rounds[0] != 1 || rounds[1] != 2 {
		t.Fatalf("rounds = %v, want [1 2]", rounds)
	}
}

// epochBumpClient 包一层 GitHub 客户端：写「代码审查」commit status 时先把
// 总账 sync_epoch 推进一步——模拟同步中途落地的新 webhook；W2 的守卫应让
// 本次同步的中段写库全部落空。
type epochBumpClient struct {
	githubapi.GitHubClient
	db   *gorm.DB
	repo string
	pr   int
	done bool
}

func (c *epochBumpClient) CreateCommitStatus(ctx context.Context, inst int64, repo, sha, state, sctx, desc, url string) error {
	if sctx == reviewCodeStatusContext && !c.done {
		c.done = true
		if err := c.db.Model(&model.ReviewPullRequest{}).
			Where("repo_full_name = ? AND pr_number = ?", c.repo, c.pr).
			Update("sync_epoch", gorm.Expr("sync_epoch + 1")).Error; err != nil {
			return err
		}
	}
	return c.GitHubClient.CreateCommitStatus(ctx, inst, repo, sha, state, sctx, desc, url)
}

// TestReviewSyncEpochGuard W2：同步途中 epoch 被推进 → 旧快照的状态不写回
// 总账，sync_pending 保留给新 epoch 的下轮重试。
func TestReviewSyncEpochGuard(t *testing.T) {
	e := newReviewEngineEnv(t)
	e.enableReview(t)
	repo := e.project.GithubOwner + "/" + e.project.GithubRepo
	now := time.Now().UTC()
	e.fake.SetPR(repo, 77, &githubapi.PullRequest{
		RepoFullName: repo, Number: 77, HeadSHA: "sha-g",
		Title: "t", HTMLURL: "u", BaseRef: "main", HeadRef: "feature",
	})
	// 运行已完成且干净 → codeState=success ≠ 总账现值，触发中段写库。
	run := e.seedRun(t, repo, 77, "sha-g", model.ReviewRunCompleted, now)
	e.svc.db.Model(run).Update("result_json",
		`{"summary":"ok","findings":[],"prior":[],"ui_changed":false,"ui_changed_since_last_visual":false}`)
	e.svc.db.Create(&model.ReviewPullRequest{
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		RepoFullName:  repo, PRNumber: 77, ProjectID: e.project.ID, UserID: e.user.ID,
		InstallationID: 1, HeadSHA: "sha-g", RoundNumber: 1,
		SyncPending: true, SyncEpoch: 1, UpdatedAt: now,
	})

	review := NewReviewService(e.svc.db, e.svc.projectRepo,
		repository.NewGitHubWebhookDeliveryRepository(e.svc.db),
		NewNotificationSink(e.svc.db),
		githubapp.StaticClients{Client: &epochBumpClient{GitHubClient: e.fake, db: e.svc.db, repo: repo, pr: 77}},
		fakeReviewAppSource{ok: true},
		fakeReviewPublicURL("https://fs.example.com"),
		nil, nil, repository.NewForgeIntegrationRepository(e.svc.db), e.svc.cfg, zap.NewNop())
	review.syncPendingPRs(now)

	var after model.ReviewPullRequest
	e.svc.db.First(&after, "repo_full_name = ? AND pr_number = 77", repo)
	if after.CodeStatus != "" {
		t.Fatalf("code_status = %q，epoch 推进后旧同步不得写回", after.CodeStatus)
	}
	if !after.SyncPending {
		t.Fatal("sync_pending 应保留（留给新 epoch 的下轮重试）")
	}
	// commit status 网络写已发出（不可回滚），epoch 守卫挡的只是 DB 写回。
	if got := e.fake.StatusesForContext("代码审查"); len(got) != 1 {
		t.Fatalf("code status calls = %d, want 1", len(got))
	}
	// epoch 推进后，旧快照的顶层评论与行内 review 都不应再发。
	if comments := e.fake.Comments(repo, 77); len(comments) != 0 {
		t.Fatalf("comments = %v, 旧 epoch 不应再发顶层评论", comments)
	}
	if reviews := e.fake.ReviewEvents(repo); len(reviews) != 0 {
		t.Fatalf("reviews = %v, 旧 epoch 不应再发 review", reviews)
	}
}

// TestStatusDescUTF8 W3：长中文描述按 rune 截断——产物是合法 UTF-8 且总长
// ≤140 字节；组合显示名有上限。
func TestStatusDescUTF8(t *testing.T) {
	long := strings.Repeat("审查发现问题：", 40)
	got := statusDesc(long)
	if len(got) > 140 {
		t.Fatalf("statusDesc len = %d, want ≤140", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatal("statusDesc 产出非法 UTF-8（截断劈断了多字节序列）")
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatal("截断产物应以 ... 结尾")
	}
	short := "审查通过"
	if statusDesc(short) != short {
		t.Fatal("短串应原样返回")
	}

	// 组合标签（模型 · 实例）不再截断：实例名是最有用的部分，不能被截掉。
	longModel := strings.Repeat("模型名", 30)
	label := runCombinationLabel(&model.ReviewRun{Model: longModel, InstanceID: "inst"})
	if want := longModel + " · inst"; label != want {
		t.Fatalf("label = %q, want %q（不截断）", label, want)
	}
	// 截断只发生在选项串上（k= + 值×100 共 102 字符，超过 reviewOptionsMaxRunes）。
	opts := runCombinationOptions(&model.ReviewRun{
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		Model:         "m", InstanceID: "inst",
		ModelOptionsJSON: `[{"id":"k","value":"` + strings.Repeat("值", 100) + `"}]`,
	})
	if n := utf8.RuneCountInString(opts); n > reviewOptionsMaxRunes+1 {
		t.Fatalf("options runes = %d, want ≤%d（含省略号）", n, reviewOptionsMaxRunes+1)
	}
	if !strings.HasSuffix(opts, "…") {
		t.Fatal("超长选项应以省略号结尾")
	}
}

// TestReviewWebhookNoInstallationID N5：payload 未带 installation.id（0）时
// 不覆盖总账已知的安装 id。
func TestReviewWebhookNoInstallationID(t *testing.T) {
	e := newReviewEngineEnv(t)
	e.enableReview(t)
	repo := e.project.GithubOwner + "/" + e.project.GithubRepo
	now := time.Now().UTC()

	e.svc.db.Create(&model.ReviewPullRequest{
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		RepoFullName:  repo, PRNumber: 66, ProjectID: e.project.ID, UserID: e.user.ID,
		InstallationID: 42, HeadSHA: "sha-old-i", RoundNumber: 1, UpdatedAt: now,
	})
	e.svc.db.Create(&model.ReviewSeenSHA{
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		ProjectID:     e.project.ID, RepoFullName: repo, PRNumber: 66, HeadSHA: "sha-old-i",
		AcceptedAt: now,
	})

	// 去掉 installation 字段的 payload。
	var payload map[string]any
	if err := json.Unmarshal(prPayload("synchronize", repo, 66, "sha-new-i", false, false), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	delete(payload, "installation")
	body, _ := json.Marshal(payload)

	// seen 行无 pr_updated_at（存量行形态）：异 head 投递按歧义实拉
	// 复核——登记 live PR（head 即投递的 sha-new-i）让复核通过。
	e.fake.SetPR(repo, 66, &githubapi.PullRequest{HeadSHA: "sha-new-i"})
	if err := e.review.HandleGitHubWebhook(context.Background(), "pull_request", "d-ni", body); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	var ledger model.ReviewPullRequest
	e.svc.db.First(&ledger, "repo_full_name = ? AND pr_number = 66", repo)
	if ledger.InstallationID != 42 {
		t.Fatalf("installation_id = %d, want 42（payload 缺省不覆盖）", ledger.InstallationID)
	}
}

// TestReviewLaunchRunSuccess N2：派发成功路径——launch 确认后写 dispatched_at
// 与 t3_project_id；worktree_path 保持空（回收阶段才按线程投影取真值），
// launch 全程不做任何工作区读取。
func TestReviewLaunchRunSuccess(t *testing.T) {
	e := newReviewEngineEnv(t)
	repo := e.project.GithubOwner + "/" + e.project.GithubRepo
	now := time.Now().UTC()

	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-d")
	createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")

	threadID := ""
	t3 := &fakeReviewT3{
		createFn: func(_ context.Context, _, _ string, req *T3CreateThreadRequest) (*T3ThreadLaunchResult, bool, error) {
			threadID = *req.ThreadId
			return &T3ThreadLaunchResult{ThreadId: *req.ThreadId}, true, nil
		},
	}
	review := e.withT3(t3, nil)

	run := e.seedRun(t, repo, 33, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", model.ReviewRunDispatched, now)
	e.svc.db.Model(run).Update("environment_id", env.ID)
	e.fake.SetPR(repo, 33, &githubapi.PullRequest{HeadSHA: run.HeadSHA, BaseSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})

	review.launchRun(context.Background(), run.ID, now)

	var after model.ReviewRun
	e.svc.db.First(&after, "id = ?", run.ID)
	if after.Status != model.ReviewRunDispatched {
		t.Fatalf("status = %q, want dispatched（launch 已确认，等回报）", after.Status)
	}
	if after.DispatchedAt == nil {
		t.Fatal("dispatched_at 应已落库")
	}
	if after.WorktreePath != "" {
		t.Fatalf("worktree_path = %q, want 空（launch 不再解析工作区路径）", after.WorktreePath)
	}
	if after.WorkspaceRoot != "/ws" {
		t.Fatalf("workspace_root = %q, want /ws（launch 时快照）", after.WorkspaceRoot)
	}
	if after.T3ProjectID != "t3p" || after.ThreadID != threadID {
		t.Fatalf("t3_project_id/thread_id = %q/%q", after.T3ProjectID, after.ThreadID)
	}
	if len(t3.threadWTCalls) != 0 || t3.listCalls != 0 {
		t.Fatalf("launch 不得读取工作区真值/登记: threadReads=%v listCalls=%d", t3.threadWTCalls, t3.listCalls)
	}
	if len(t3.created) != 1 || t3.created[0].ProjectId != "t3p" {
		t.Fatalf("create requests = %+v", t3.created)
	}
}

// TestReviewCleanupCancelledNoDelete N2：取消且派发未确认的运行——线程实际
// 未建成（投影 404），按有限重试走完后再按「无工作区可清」removed，绝不调用
// RemoveWorktree。
func TestReviewCleanupCancelledNoDelete(t *testing.T) {
	e := newReviewEngineEnv(t)
	repo := e.project.GithubOwner + "/" + e.project.GithubRepo
	now := time.Now().UTC()
	t3 := &fakeReviewT3{threadWTErr: errT3ThreadNotFound}
	review := e.withT3(t3, nil)

	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-cx")
	createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")

	// superseded 取消：派发已起步但 launch 未确认（无 dispatched_at/路径）。
	run := e.seedRun(t, repo, 34, "sha-cx", model.ReviewRunCancelled, now)
	// 启动结果未确认的运行现在也会先进归档阶段（可能已建成线程），归档完成后
	// 才轮到工作区回收：这里直接给 archived_at 模拟归档已完成。
	e.svc.db.Model(run).Updates(map[string]any{
		"dispatch_started_at": now, "finished_at": now, "archived_at": now,
		"error_code": "superseded", "environment_id": env.ID,
	})
	run.DispatchStartedAt, run.FinishedAt, run.ArchivedAt, run.ErrorCode, run.EnvironmentID =
		&now, &now, &now, "superseded", env.ID

	for i := 0; i < reviewWorktreeMaxTries; i++ {
		review.cleanupRunWorktree(run, now)
	}

	var after model.ReviewRun
	e.svc.db.First(&after, "id = ?", run.ID)
	if after.WorktreeState != model.ReviewWorktreeRemoved {
		t.Fatalf("worktree_state = %q, want removed（线程不存在即无工作区可清）", after.WorktreeState)
	}
	if len(t3.removed) != 0 {
		t.Fatalf("RemoveWorktree 不得被调用，removed = %v", t3.removed)
	}
	if e.cleanupFailedCount(t) != 0 {
		t.Fatal("线程不存在不应发回收失败通知")
	}
}

// TestDispatchReclaimsStaleClaim 进程在认领后、建线程前退出时，运行会停在
// dispatched + dispatch_started_at 非空、dispatched_at 为空；超过认领窗口后
// 调度阶段必须重新认领（CreateThread 按预分配 ID 幂等），不能只等超时。
func TestDispatchReclaimsStaleClaim(t *testing.T) {
	e := newReviewEngineEnv(t)
	now := time.Now().UTC()
	run := &model.ReviewRun{
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		ID:            "run-stale-claim", UserID: e.user.ID, ProjectID: e.project.ID,
		Kind: model.ReviewKindCode, RepoFullName: "o/r", PRNumber: 7,
		HeadSHA: "sha", RoundNumber: 1,
		EnvironmentID: "env-1", InstanceID: "claude", Model: "m",
		ThreadID: "th", LaunchCommandID: "lc", InitialMessageID: "im",
		Status: model.ReviewRunDispatched,
	}
	claimed := now.Add(-2 * reviewDispatchClaimTimeout)
	run.DispatchStartedAt = &claimed
	run.DeadlineAt = now.Add(time.Hour)
	run.CreatedAt, run.UpdatedAt = now, now
	if err := e.svc.db.Create(run).Error; err != nil {
		t.Fatalf("create stale run: %v", err)
	}

	e.review.dispatchRuns(now)

	var got model.ReviewRun
	if err := e.svc.db.Where("id = ?", run.ID).First(&got).Error; err != nil {
		t.Fatalf("load run: %v", err)
	}
	if got.DispatchStartedAt == nil || !got.DispatchStartedAt.After(claimed) {
		t.Fatalf("dispatch_started_at 未被重新认领: %+v", got.DispatchStartedAt)
	}
	// 测试环境没有 T3 访问面：重新认领后派发按预期失败落终态。
	if got.Status != model.ReviewRunFailed || got.ErrorCode != "dispatch_failed" {
		t.Fatalf("status = %s/%s, want failed/dispatch_failed", got.Status, got.ErrorCode)
	}
}

// 启动准备期间运行被新 SHA 取消：线程仍建成，必须落 dispatched_at 与
// thread_id，让归档/工作区回收有依据，而不是当成「从未启动」丢掉。
func TestReviewLaunchCancelledDuringPrepareStillRecordsThread(t *testing.T) {
	e := newReviewEngineEnv(t)
	repo := e.project.GithubOwner + "/" + e.project.GithubRepo
	now := time.Now().UTC()

	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-cancel-race")
	createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")

	var runID string
	t3 := &fakeReviewT3{
		createFn: func(_ context.Context, _, _ string, req *T3CreateThreadRequest) (*T3ThreadLaunchResult, bool, error) {
			// 模拟启动 RPC 期间新 webhook 取消了这个运行。
			if err := e.svc.db.Model(&model.ReviewRun{}).Where("id = ?", runID).
				Updates(map[string]any{
					"status": model.ReviewRunCancelled, "error_code": "superseded",
					"finished_at": now, "updated_at": now,
				}).Error; err != nil {
				return nil, false, err
			}
			return &T3ThreadLaunchResult{ThreadId: *req.ThreadId}, true, nil
		},
	}
	review := e.withT3(t3, nil)
	run := e.seedRun(t, repo, 34, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", model.ReviewRunDispatched, now)
	runID = run.ID
	e.svc.db.Model(run).Update("environment_id", env.ID)
	e.fake.SetPR(repo, 34, &githubapi.PullRequest{HeadSHA: run.HeadSHA, BaseSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})

	review.launchRun(context.Background(), run.ID, now)

	var after model.ReviewRun
	e.svc.db.First(&after, "id = ?", run.ID)
	if after.Status != model.ReviewRunCancelled {
		t.Fatalf("status = %q, want cancelled", after.Status)
	}
	if after.DispatchedAt == nil {
		t.Fatal("线程已建成：dispatched_at 必须落库，否则归档/回收会把运行当成从未启动")
	}
	if after.ThreadID != run.ThreadID {
		t.Fatalf("thread_id = %q, want %q", after.ThreadID, run.ThreadID)
	}
	if after.WorktreePath != "" {
		t.Fatalf("worktree_path = %q, want 空（回收时按线程投影取真值）", after.WorktreePath)
	}
}

// 删除项目前必须尽力停线程、归档并回收工作区（之后运行行会被 CASCADE 删掉，
// 调度再也发现不了这些远端资源）。
func TestCleanupBeforeProjectDelete(t *testing.T) {
	e := newReviewEngineEnv(t)
	repo := strings.ToLower(e.project.GithubOwner + "/" + e.project.GithubRepo)
	now := time.Now().UTC()
	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-del")
	createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")

	finished := now.Add(-time.Minute)
	active := e.seedRun(t, repo, 51, "sha-del", model.ReviewRunRunning, now)
	e.svc.db.Model(active).Updates(map[string]any{
		"environment_id": env.ID, "dispatch_started_at": now, "dispatched_at": now,
	})
	done := e.seedRun(t, repo, 52, "sha-done", model.ReviewRunCompleted, finished)
	e.svc.db.Model(done).Updates(map[string]any{
		"environment_id": env.ID, "dispatch_started_at": finished, "dispatched_at": finished,
		"worktree_path": "/ws/wt-del", "worktree_state": model.ReviewWorktreeNone,
	})
	// 启动响应丢失（dispatched_at 为空）但线程可能已建成的运行也要停。
	unconfirmed := e.seedRun(t, repo, 53, "sha-unconf", model.ReviewRunDispatched, now)
	e.svc.db.Model(unconfirmed).Updates(map[string]any{
		"environment_id": env.ID, "dispatch_started_at": now, "dispatched_at": nil,
	})
	// 尚未走到回收阶段（行内 worktree_path 为空）的代码运行：删除项目时按线程
	// 投影取真值后仍要回收，否则项目行 CASCADE 后这些工作区永远无人回收。
	unresolved := e.seedDispatchedRun(t, repo, 54, model.ReviewKindCode, model.ReviewRunCompleted, "", false, finished)
	e.svc.db.Model(unresolved).Update("environment_id", env.ID)

	t3 := &fakeReviewT3{
		threadWorktrees: map[string]T3ThreadWorktree{
			done.ThreadID:       {Path: "/ws/wt-del"},
			unresolved.ThreadID: {Path: "/ws/wt-thread", Branch: "br-del"},
		},
		// 项目删除入口同样要过归属核验：两条路径都得登记在案才可删。
		worktrees: []T3Worktree{
			{Path: "/ws/wt-del"},
			{Path: "/ws/wt-thread", RefNames: []string{"br-del"}},
		},
	}
	review := e.withT3(t3, nil)
	review.CleanupBeforeProjectDelete(context.Background(), e.project.ID)

	for _, want := range []string{active.ThreadID, unconfirmed.ThreadID} {
		found := false
		for _, id := range t3.stopped {
			if id == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("stopped = %v, want 包含 %s", t3.stopped, want)
		}
	}
	if len(t3.archived) != 4 {
		t.Fatalf("archived = %v, want 4 个线程", t3.archived)
	}
	if len(t3.removed) != 2 || t3.removed[0] != "/ws/wt-del" || t3.removed[1] != "/ws/wt-thread" {
		t.Fatalf("removed = %v, want [/ws/wt-del /ws/wt-thread]", t3.removed)
	}
}

// 项目删除入口不得绕过归属核验：未登记（gone）与被其他运行认领（mismatch）
// 的路径一律不删——常规回收会拒绝的路径，从删除入口同样删不掉。
func TestCleanupBeforeProjectDeleteVerifiesOwnership(t *testing.T) {
	e := newReviewEngineEnv(t)
	repo := strings.ToLower(e.project.GithubOwner + "/" + e.project.GithubRepo)
	now := time.Now().UTC()
	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-delown")
	createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")

	// 行内路径未登记：gone → 不删。
	gone := e.seedDispatchedRun(t, repo, 55, model.ReviewKindCode, model.ReviewRunCompleted, "/ws/wt-gone", true, now)
	e.svc.db.Model(gone).Update("environment_id", env.ID)
	// 行内路径被另一条仍在回收流程（state=none）的运行认领：mismatch → 不删。
	clainer := e.seedRun(t, repo, 56, "sha-claim", model.ReviewRunRunning, now)
	e.svc.db.Model(clainer).Updates(map[string]any{
		"worktree_path": "/ws/wt-claimed", "worktree_state": model.ReviewWorktreeNone,
	})
	claimed := e.seedDispatchedRun(t, repo, 57, model.ReviewKindCode, model.ReviewRunCompleted, "/ws/wt-claimed", true, now)
	e.svc.db.Model(claimed).Update("environment_id", env.ID)
	// 认领行是历史终态（removed）：不算认领者 → 可删。
	stale := e.seedDispatchedRun(t, repo, 58, model.ReviewKindCode, model.ReviewRunCompleted, "/ws/wt-free", true, now)
	e.svc.db.Model(stale).Update("worktree_state", model.ReviewWorktreeRemoved)
	released := e.seedDispatchedRun(t, repo, 59, model.ReviewKindCode, model.ReviewRunCompleted, "/ws/wt-free", true, now)
	e.svc.db.Model(released).Update("environment_id", env.ID)
	// 线程投影读不到 / 与行内路径冲突：无法证明归属 → 不删。
	unreadable := e.seedDispatchedRun(t, repo, 60, model.ReviewKindCode, model.ReviewRunCompleted, "/ws/wt-unreadable", true, now)
	e.svc.db.Model(unreadable).Update("environment_id", env.ID)
	conflict := e.seedDispatchedRun(t, repo, 61, model.ReviewKindCode, model.ReviewRunCompleted, "/ws/wt-old", true, now)
	e.svc.db.Model(conflict).Update("environment_id", env.ID)

	t3 := &fakeReviewT3{
		threadWorktrees: map[string]T3ThreadWorktree{
			gone.ThreadID:     {Path: "/ws/wt-gone"},
			claimed.ThreadID:  {Path: "/ws/wt-claimed"},
			released.ThreadID: {Path: "/ws/wt-free"},
			conflict.ThreadID: {Path: "/ws/wt-new"},
		},
		// 这条运行的线程投影读不到：项目删除入口必须跳过删除，不能降级成
		// 「行内路径 + 空分支」强删。
		threadWorktreeErrs: map[string]error{unreadable.ThreadID: errors.New("upstream down")},
		worktrees: []T3Worktree{
			{Path: "/ws/wt-claimed"},
			{Path: "/ws/wt-free"},
			{Path: "/ws/wt-unreadable"},
			{Path: "/ws/wt-old"},
		},
	}
	review := e.withT3(t3, nil)
	review.CleanupBeforeProjectDelete(context.Background(), e.project.ID)

	if len(t3.removed) != 1 || t3.removed[0] != "/ws/wt-free" {
		t.Fatalf("removed = %v, want 仅 [/ws/wt-free]（gone/mismatch/读取失败/路径冲突都不删）", t3.removed)
	}
}

// 回收用 launch 时快照的 workspace_root：绑定被删/改后仍能删对工作区。
func TestCleanupUsesLaunchWorkspaceRoot(t *testing.T) {
	e := newReviewEngineEnv(t)
	repo := strings.ToLower(e.project.GithubOwner + "/" + e.project.GithubRepo)
	now := time.Now().UTC()
	env := createT3TestEnv(t, e.svc.db, e.user.ID, "env-ws")
	binding := createTestT3Binding(t, e.svc.db, e.project.ID, env.ID, "t3p")
	finished := now.Add(-time.Minute)
	run := e.seedRun(t, repo, 61, "sha-ws", model.ReviewRunCompleted, finished)
	e.svc.db.Model(run).Updates(map[string]any{
		"environment_id": env.ID, "dispatch_started_at": finished, "dispatched_at": finished,
		"worktree_path": "/ws/wt-snap", "worktree_state": model.ReviewWorktreeNone,
		"workspace_root": "/launch-time-root", "archived_at": finished, "t3_project_id": "t3p",
	})
	// 绑定在回收前被删掉（例如用户改了项目绑定）。
	e.svc.db.Where("project_id = ? AND environment_id = ?", e.project.ID, binding.EnvironmentID).
		Delete(&model.ProjectT3Binding{})

	t3 := &fakeReviewT3{
		threadWorktrees: map[string]T3ThreadWorktree{
			run.ThreadID: {Path: "/ws/wt-snap", Branch: "br-ws"},
		},
		worktrees: []T3Worktree{{Path: "/ws/wt-snap", RefNames: []string{"br-ws"}}},
	}
	review := e.withT3(t3, nil)
	review.cleanupWorktrees(now)

	if len(t3.removed) != 1 || t3.removed[0] != "/ws/wt-snap" {
		t.Fatalf("removed = %v, want [/ws/wt-snap]", t3.removed)
	}
	if len(t3.removedCwd) != 1 || t3.removedCwd[0] != "/launch-time-root" {
		t.Fatalf("removed cwd = %v, want [/launch-time-root]", t3.removedCwd)
	}
	// 核验与删除必须同源：登记列举拿到的也是 launch 快照的 workspace_root，
	// 而不是当前绑定或 T3 项目表现查的值。
	if len(t3.listCwds) != 1 || t3.listCwds[0] != "/launch-time-root" {
		t.Fatalf("list cwd = %v, want [/launch-time-root]", t3.listCwds)
	}
}

// 旧自动化下线留下的墓碑：调度停线程、归档后删行；失败有限重试。
func TestCleanupLegacyThreads(t *testing.T) {
	e := newReviewEngineEnv(t)
	t3 := &fakeReviewT3{}
	review := e.withT3(t3, nil)
	now := time.Now().UTC()
	if err := e.svc.db.Create(&model.LegacyAutomationThread{
		UserID: e.user.ID, EnvironmentID: "env-old", ThreadID: "legacy-th", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed tomb: %v", err)
	}

	review.cleanupLegacyThreads(now)
	if len(t3.stopped) != 1 || t3.stopped[0] != "legacy-th" {
		t.Fatalf("stopped = %v, want [legacy-th]", t3.stopped)
	}
	if len(t3.archived) != 1 || t3.archived[0] != "legacy-th" {
		t.Fatalf("archived = %v, want [legacy-th]", t3.archived)
	}
	var n int64
	e.svc.db.Model(&model.LegacyAutomationThread{}).Count(&n)
	if n != 0 {
		t.Fatalf("墓碑应处理完即删，剩余 %d", n)
	}
}
