package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/codestats"
	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/githubapi"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/repository"
)

// fakeCodeRepoSyncer 采集器假实现：记录调用并按预设返回结果/错误。
type fakeCodeRepoSyncer struct {
	syncCalls   []codestats.Spec
	removeCalls []string
	existing    []string
	outcome     codestats.SyncOutcome
	err         error
	// errs 按 RepoKey 覆盖返回错误（多仓库差异化结果用）。
	errs map[string]error
}

func (f *fakeCodeRepoSyncer) Sync(_ context.Context, spec codestats.Spec) (codestats.SyncOutcome, error) {
	f.syncCalls = append(f.syncCalls, spec)
	if err, ok := f.errs[spec.RepoKey]; ok {
		return codestats.SyncOutcome{}, err
	}
	return f.outcome, f.err
}

func (f *fakeCodeRepoSyncer) Remove(key string) error {
	f.removeCalls = append(f.removeCalls, key)
	return nil
}

func (f *fakeCodeRepoSyncer) List() ([]string, error) { return f.existing, nil }

// fakeCodeGitHubClients 内置 GitHub 凭证面假实现：恒返回可断言的安装 id 与
// 令牌；err 非空时模拟 App 未配置/解析失败。
type fakeCodeGitHubClients struct {
	err error
}

func (f *fakeCodeGitHubClients) ClientFor(context.Context) (githubapi.GitHubClient, error) {
	if f.err != nil {
		return nil, f.err
	}
	return fakeInstallationClient{}, nil
}

// fakeInstallationClient 只补采集链路用到的两个方法，其余方法由既有
// stubGitHubClient 兜底（误调用即测试失败）。
type fakeInstallationClient struct {
	stubGitHubClient
}

func (fakeInstallationClient) ResolveInstallation(_ context.Context, repoFullName string) (int64, error) {
	if repoFullName == "" {
		return 0, errors.New("空仓库名")
	}
	return 7, nil
}

func (fakeInstallationClient) Bearer(_ context.Context, installationID int64) (string, error) {
	if installationID != 7 {
		return "", errors.New("unexpected installation")
	}
	return "gh-installation-token", nil
}

func newCollectorTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newDashboardServiceTestDB(t)
	if err := db.AutoMigrate(&model.CodeRepoSync{}, &model.CodeRepoDailyChange{}); err != nil {
		t.Fatalf("migrate code repo stats: %v", err)
	}
	return db
}

func newCollector(t *testing.T, db *gorm.DB, syncer CodeRepoSyncer, ghClients PRGitHubClients) *CodeRepoCollector {
	t.Helper()
	return NewCodeRepoCollector(
		repository.NewCodeRepoStatsRepository(db),
		syncer,
		ghClients,
		NewForgeClientSource(repository.NewForgeIntegrationRepository(db), &config.Config{Encryption: config.EncryptionConfig{Key: "12345678901234567890123456789012"}}, zap.NewNop()),
		&config.Config{},
		zap.NewNop(),
	)
}

func seedCollectorProject(t *testing.T, db *gorm.DB, userID, name, integrationID, owner, repo string, shelved bool) {
	t.Helper()
	p := &model.Project{ID: uuid.NewString(), UserID: userID, Name: name,
		CodeIntegrationID: integrationID, CodeGithubOwner: owner, CodeGithubRepo: repo,
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if shelved {
		now := time.Now().UTC()
		until := now.Add(24 * time.Hour)
		p.ShelvedAt = &now
		p.ShelvedUntil = &until
	}
	if err := db.Create(p).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}
}

// 一轮采集：按 (集成, owner, repo) 去重（共享仓库只采一次）、搁置项目仍被
// 采集、结果落库（ready/30 天逐日/语言 JSON）、凭证按集成类型拼装（内置
// GitHub 走安装令牌 basic，forgejo 行不存在按 failed 落库）。
func TestRunRoundPersistsAndDedups(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "甲", "", "Org", "Shared", false)
	seedCollectorProject(t, db, userID, "乙", "", "org", "shared", false) // 同仓不同大小写
	seedCollectorProject(t, db, userID, "丙", "fj-missing", "o", "other", false)
	seedCollectorProject(t, db, userID, "搁置仍采集", "", "o", "shelved", true)

	syncer := &fakeCodeRepoSyncer{
		outcome: codestats.SyncOutcome{
			Cloned:      true,
			HeadChanged: true,
			Result: &codestats.Result{
				DefaultBranch: "main",
				HeadSHA:       "sha-1",
				CodeLines:     42,
				Languages:     []codestats.Language{{Name: "Go", Code: 42, Comment: 1, Blank: 2, Files: 3}},
				Daily:         datedDaily(time.Now()),
				SizeBytes:     1024,
			},
		},
	}
	collector := newCollector(t, db, syncer, &fakeCodeGitHubClients{})
	collector.runRound(context.Background())

	// 去重后 3 个仓库；forge 集成行缺失的仓库在凭证解析阶段就失败，
	// 实际发起 Sync 的是 shared 与 shelved 两个。
	if len(syncer.syncCalls) != 2 {
		t.Fatalf("sync calls=%d, want 2: %+v", len(syncer.syncCalls), syncer.syncCalls)
	}
	keys := map[string]codestats.Spec{}
	for _, spec := range syncer.syncCalls {
		keys[spec.RepoKey] = spec
	}
	shared, ok := keys["github-default/org/shared"]
	if !ok {
		t.Fatalf("shared repo missing: %+v", syncer.syncCalls)
	}
	// 内置 GitHub：克隆 URL 走部署 GitHub 基址，凭证为安装令牌 basic。
	if shared.CloneURL != "https://github.com/Org/Shared.git" {
		t.Fatalf("shared clone url: %s", shared.CloneURL)
	}
	if shared.HeaderName != "Authorization" || shared.HeaderValue != "Basic eC1hY2Nlc3MtdG9rZW46Z2gtaW5zdGFsbGF0aW9uLXRva2Vu" {
		t.Fatalf("shared header: %q / %q", shared.HeaderName, shared.HeaderValue)
	}

	// 落库：3 行；shared 与 shelved ready；fj-missing 集成行不存在按 failed。
	var rows []model.CodeRepoSync
	if err := db.Order("repo_key").Find(&rows).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	byKey := map[string]model.CodeRepoSync{}
	for _, row := range rows {
		byKey[row.RepoKey] = row
	}
	if len(rows) != 3 {
		t.Fatalf("rows=%d, want 3: %+v", len(rows), rows)
	}
	sharedRow := byKey["github-default/org/shared"]
	if sharedRow.Status != model.CodeRepoSyncStatusReady || sharedRow.CodeLines != 42 ||
		sharedRow.HeadSHA != "sha-1" || sharedRow.StatsSHA != "sha-1" || sharedRow.SizeBytes != 1024 {
		t.Fatalf("shared row: %+v", sharedRow)
	}
	if sharedRow.LanguagesJSON == "" || sharedRow.DefaultBranch != "main" {
		t.Fatalf("shared row stats: %+v", sharedRow)
	}
	if sharedRow.LastSyncedAt == nil || sharedRow.StatsUpdatedAt == nil {
		t.Fatalf("shared row timestamps: %+v", sharedRow)
	}
	shelvedRow := byKey["github-default/o/shelved"]
	if shelvedRow.Status != model.CodeRepoSyncStatusReady {
		t.Fatalf("搁置项目的仓库仍要采集: %+v", shelvedRow)
	}
	failedRow := byKey["fj-missing/o/other"]
	if failedRow.Status != model.CodeRepoSyncStatusFailed || failedRow.ErrorMessage == "" {
		t.Fatalf("forge 集成缺失必须 failed + 原因: %+v", failedRow)
	}
	// 逐日 30 行整段覆盖。
	var dailyCount int64
	if err := db.Model(&model.CodeRepoDailyChange{}).
		Where("repo_key = ?", "github-default/org/shared").Count(&dailyCount).Error; err != nil {
		t.Fatalf("count daily: %v", err)
	}
	if dailyCount != 30 {
		t.Fatalf("daily rows=%d, want 30", dailyCount)
	}
}

// 失败降级：单仓库失败只影响该行。Sync 报错 → failed + 原因；
// ErrRepoTooLarge → too_large；其余仓库不受影响。
func TestRunRoundFailureDegradation(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "失败仓", "", "o", "bad", false)
	seedCollectorProject(t, db, userID, "超大仓", "", "o", "huge", false)
	seedCollectorProject(t, db, userID, "正常仓", "", "o", "good", false)

	syncer := &fakeCodeRepoSyncer{
		outcome: codestats.SyncOutcome{
			HeadChanged: true,
			Result:      &codestats.Result{DefaultBranch: "main", HeadSHA: "s", CodeLines: 5, Daily: datedDaily(time.Now())},
		},
	}
	syncer.errs = map[string]error{
		"github-default/o/bad":  errors.New("克隆仓库失败: 连接超时"),
		"github-default/o/huge": codestats.ErrRepoTooLarge,
	}
	collector := newCollector(t, db, syncer, &fakeCodeGitHubClients{})
	collector.runRound(context.Background())

	byKey := collectorRows(t, db)
	if row := byKey["github-default/o/bad"]; row.Status != model.CodeRepoSyncStatusFailed ||
		row.ErrorMessage != "克隆仓库失败: 连接超时" {
		t.Fatalf("bad row: %+v", row)
	}
	if row := byKey["github-default/o/huge"]; row.Status != model.CodeRepoSyncStatusTooLarge {
		t.Fatalf("huge row: %+v", row)
	}
	if row := byKey["github-default/o/good"]; row.Status != model.CodeRepoSyncStatusReady || row.CodeLines != 5 {
		t.Fatalf("good row must stay ready: %+v", row)
	}
}

// HEAD 无变化 + 行非 ready（上轮统计失败）：不声明已落库统计，强制重算
// 一次自愈，而不是永远卡在「无变化」分支。fetch 本身能修好半途中断的
// 对象，所以不再删克隆重来。
func TestRunRoundResyncsFailedRowOnUnchanged(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "项目", "", "o", "r", false)

	syncer := &fakeCodeRepoSyncer{
		existing: []string{"github-default/o/r"},
		outcome: codestats.SyncOutcome{
			Cloned:      true,
			HeadChanged: true,
			Result: &codestats.Result{
				DefaultBranch: "main", HeadSHA: "sha-fresh", CodeLines: 9,
				Daily: datedDaily(time.Now()),
			},
		},
	}
	collector := newCollector(t, db, syncer, &fakeCodeGitHubClients{})
	// 上一轮统计失败留下的行。
	now := time.Now().UTC()
	stats := repository.NewCodeRepoStatsRepository(db)
	if err := stats.EnsureSyncRow("github-default/o/r", model.ForgeIntegrationBuiltinGitHubID, "o", "r", now); err != nil {
		t.Fatal(err)
	}
	if err := stats.MarkSyncStatus("github-default/o/r", model.CodeRepoSyncStatusFailed, "统计崩溃", now); err != nil {
		t.Fatal(err)
	}
	collector.runRound(context.Background())

	if len(syncer.syncCalls) != 1 {
		t.Fatalf("failed 行必须强制重算，sync calls=%d", len(syncer.syncCalls))
	}
	if got := syncer.syncCalls[0].KnownStatsSHA; got != "" {
		t.Fatalf("非 ready 行不能声称已落库统计，KnownStatsSHA=%q", got)
	}
	if len(syncer.removeCalls) != 0 {
		t.Fatalf("不应删克隆: %v", syncer.removeCalls)
	}
	row := collectorRows(t, db)["github-default/o/r"]
	if row.Status != model.CodeRepoSyncStatusReady {
		t.Fatalf("重算后应 ready: %+v", row)
	}
}

// ready 行且已落库统计就是这个提交：把 stats_sha 作为 KnownStatsSHA 传下去，
// 让采集器自行判定无需重算，只推进时间戳。
func TestRunRoundSkipsWhenStatsCurrent(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "项目", "", "o", "r", false)

	syncer := &fakeCodeRepoSyncer{existing: []string{"github-default/o/r"}}
	now := time.Now().UTC()
	stats := repository.NewCodeRepoStatsRepository(db)
	if err := stats.EnsureSyncRow("github-default/o/r", model.ForgeIntegrationBuiltinGitHubID, "o", "r", now); err != nil {
		t.Fatal(err)
	}
	if err := stats.SaveSyncResult("github-default/o/r", "main", "sha-cur", "[]", 5, 1, nil, now); err != nil {
		t.Fatal(err)
	}

	newCollector(t, db, syncer, &fakeCodeGitHubClients{}).runRound(context.Background())

	if len(syncer.syncCalls) != 1 {
		t.Fatalf("sync calls=%d, want 1", len(syncer.syncCalls))
	}
	if got := syncer.syncCalls[0].KnownStatsSHA; got != "sha-cur" {
		t.Fatalf("ready 行应把 stats_sha 告诉采集器，got %q", got)
	}
	row := collectorRows(t, db)["github-default/o/r"]
	if row.Status != model.CodeRepoSyncStatusReady || row.CodeLines != 5 {
		t.Fatalf("空轮不能改统计: %+v", row)
	}
	if row.LastSyncedAt == nil || !row.LastSyncedAt.After(now) {
		t.Fatalf("空轮必须推进 last_synced_at: %+v", row.LastSyncedAt)
	}
}

// 一轮收尾清理：未被任何项目引用的克隆删目录 + 删库行；仍被引用的不动。
func TestRunRoundCleansUnreferenced(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "存活", "", "o", "alive", false)

	now := time.Now().UTC()
	stats := repository.NewCodeRepoStatsRepository(db)
	// 孤儿：克隆还在、库行还在，但已没有项目引用。
	if err := stats.EnsureSyncRow("github-default/o/orphan", model.ForgeIntegrationBuiltinGitHubID, "o", "orphan", now); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.CodeRepoDailyChange{RepoKey: "github-default/o/orphan", Date: "2026-06-01", Additions: 1}).Error; err != nil {
		t.Fatal(err)
	}

	syncer := &fakeCodeRepoSyncer{
		existing: []string{"github-default/o/alive", "github-default/o/orphan"},
		outcome: codestats.SyncOutcome{
			HeadChanged: true,
			Result:      &codestats.Result{DefaultBranch: "main", HeadSHA: "s", CodeLines: 5, Daily: datedDaily(time.Now())},
		},
	}
	collector := newCollector(t, db, syncer, &fakeCodeGitHubClients{})
	collector.runRound(context.Background())

	if len(syncer.removeCalls) != 1 || syncer.removeCalls[0] != "github-default/o/orphan" {
		t.Fatalf("remove calls=%v", syncer.removeCalls)
	}
	var count int64
	if err := db.Model(&model.CodeRepoSync{}).Where("repo_key = ?", "github-default/o/orphan").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("orphan sync row must be deleted: count=%d err=%v", count, err)
	}
	if err := db.Model(&model.CodeRepoDailyChange{}).Where("repo_key = ?", "github-default/o/orphan").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("orphan daily rows must be deleted: count=%d err=%v", count, err)
	}
	if syncer.syncCalls[0].RepoKey != "github-default/o/alive" {
		t.Fatalf("被引用仓库必须照常采集: %+v", syncer.syncCalls)
	}
}

// 只有库行没有目录的孤儿也要清：凭证/首次克隆就失败的仓库从来没落过克隆，
// 只看磁盘枚举永远选不中它们，解绑后这些行会永久留着。
func TestRunRoundCleansOrphanRowsWithoutClone(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "存活", "", "o", "alive", false)

	now := time.Now().UTC()
	stats := repository.NewCodeRepoStatsRepository(db)
	if err := stats.EnsureSyncRow("github-default/o/ghost", model.ForgeIntegrationBuiltinGitHubID, "o", "ghost", now); err != nil {
		t.Fatal(err)
	}
	syncer := &fakeCodeRepoSyncer{
		existing: []string{"github-default/o/alive"},
		outcome: codestats.SyncOutcome{
			HeadChanged: true,
			Result:      &codestats.Result{DefaultBranch: "main", HeadSHA: "s", CodeLines: 5, Daily: datedDaily(time.Now())},
		},
	}
	newCollector(t, db, syncer, &fakeCodeGitHubClients{}).runRound(context.Background())

	if len(syncer.removeCalls) != 1 || syncer.removeCalls[0] != "github-default/o/ghost" {
		t.Fatalf("remove calls=%v", syncer.removeCalls)
	}
	var count int64
	if err := db.Model(&model.CodeRepoSync{}).Where("repo_key = ?", "github-default/o/ghost").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("orphan sync row must be deleted: count=%d err=%v", count, err)
	}
}

// 凭证解析失败（App 未配置）按 failed 落库，绝不 panic、不中断整轮。
func TestRunRoundCredentialFailure(t *testing.T) {
	db := newCollectorTestDB(t)
	userID := dashboardSeedUser(t, db)
	seedCollectorProject(t, db, userID, "项目", "", "o", "r", false)

	syncer := &fakeCodeRepoSyncer{}
	collector := newCollector(t, db, syncer, &fakeCodeGitHubClients{err: errors.New("App 未配置")})
	collector.runRound(context.Background())

	if len(syncer.syncCalls) != 0 {
		t.Fatalf("凭证失败不得发起 Sync: %+v", syncer.syncCalls)
	}
	row := collectorRows(t, db)["github-default/o/r"]
	if row.Status != model.CodeRepoSyncStatusFailed || row.ErrorMessage == "" {
		t.Fatalf("credential failure row: %+v", row)
	}
}

// Kick 缓冲 1 合并：连发多次不阻塞、不 panic。
func TestKickCoalesces(t *testing.T) {
	collector := NewCodeRepoCollector(nil, &fakeCodeRepoSyncer{}, nil, nil, &config.Config{}, zap.NewNop())
	for i := 0; i < 10; i++ {
		collector.Kick()
	}
}

// 项目写路径叫醒采集轮：Create 成功后 Kick 恰好一次，失败不叫醒。
func TestProjectWriteKicksCollector(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "kick-user")
	ps := newTestProjectService(svc)
	kicker := &fakeKicker{}
	ps.SetCodeSyncKicker(kicker)

	if _, err := ps.Create(user.ID, &CreateProjectRequest{Name: "kick-project"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if kicker.kicks != 1 {
		t.Fatalf("Create 后 kicks=%d, want 1", kicker.kicks)
	}

	// 更新（改绑代码仓）与删除同样各叫醒一次。
	proj, _, err := ps.List(user.ID, 1, 10, false)
	if err != nil || len(proj) == 0 {
		t.Fatalf("list: %v %v", proj, err)
	}
	if _, err := ps.Update(proj[0].Id, user.ID, &UpdateProjectRequest{
		CodeRepositoryUrl: OptionalStringUpdate{Set: true, Value: "o/repo"},
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if kicker.kicks != 2 {
		t.Fatalf("Update 后 kicks=%d, want 2", kicker.kicks)
	}
	if err := ps.Delete(proj[0].Id, user.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if kicker.kicks != 3 {
		t.Fatalf("Delete 后 kicks=%d, want 3", kicker.kicks)
	}
}

// 搁置/恢复不叫醒采集轮：采集目标集合不看搁置状态（ListBoundProjects 只挑
// 绑定了代码仓的项目），叫醒只会白跑一整轮串行采集。
func TestProjectShelveDoesNotKickCollector(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "shelve-kick-user")
	ps := newTestProjectService(svc)
	kicker := &fakeKicker{}
	ps.SetCodeSyncKicker(kicker)

	proj, err := ps.Create(user.ID, &CreateProjectRequest{Name: "shelve-kick"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if kicker.kicks != 1 {
		t.Fatalf("Create 后 kicks=%d, want 1", kicker.kicks)
	}
	if _, err := ps.Shelve(proj.Id, user.ID, &api.ShelveProjectRequest{}); err != nil {
		t.Fatalf("shelve: %v", err)
	}
	if _, err := ps.Unshelve(proj.Id, user.ID); err != nil {
		t.Fatalf("unshelve: %v", err)
	}
	if kicker.kicks != 1 {
		t.Fatalf("搁置/恢复不得叫醒采集轮，kicks=%d", kicker.kicks)
	}
}

// datedDaily 构造含日期的 30 天逐日产出（结束于 testDay，含当天）。
func datedDaily(end time.Time) []codestats.DailyChange {
	daily := make([]codestats.DailyChange, 0, 30)
	for i := 29; i >= 0; i-- {
		daily = append(daily, codestats.DailyChange{
			Date:      end.AddDate(0, 0, -i).UTC().Format("2006-01-02"),
			Additions: 1,
			Deletions: 2,
		})
	}
	return daily
}

// collectorRows 按 repo_key 取全部采集行。
func collectorRows(t *testing.T, db *gorm.DB) map[string]model.CodeRepoSync {
	t.Helper()
	var rows []model.CodeRepoSync
	if err := db.Find(&rows).Error; err != nil {
		t.Fatalf("query sync rows: %v", err)
	}
	byKey := make(map[string]model.CodeRepoSync, len(rows))
	for _, row := range rows {
		byKey[row.RepoKey] = row
	}
	return byKey
}

// fakeKicker 记录 Kick 次数的最小实现。
type fakeKicker struct{ kicks int }

func (f *fakeKicker) Kick() { f.kicks++ }

// 生命周期：Start 后 Stop 必须把在跑的一轮取消并立刻返回（不是等一小时
// ticker）；这条链路之前只有 runRound 的测试，Stop 卡住会静默拖住关机。
func TestStartStopReturnsPromptly(t *testing.T) {
	db := newCollectorTestDB(t)
	collector := newCollector(t, db, &fakeCodeRepoSyncer{}, &fakeCodeGitHubClients{})
	collector.Start()

	done := make(chan struct{})
	go func() {
		collector.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop 未在 10s 内返回")
	}
}
