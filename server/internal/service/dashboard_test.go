package service

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/repository"
)

// fakeCodeStatsReader 代码统计读侧假实现：按预设返回行/错误。
type fakeCodeStatsReader struct {
	projects []repository.CodeProjectRef
	syncs    []model.CodeRepoSync
	daily    []model.CodeRepoDailyChange
	projErr  error
	syncErr  error
	dailyErr error
}

func (f *fakeCodeStatsReader) ListUserProjects(string) ([]repository.CodeProjectRef, error) {
	return f.projects, f.projErr
}

func (f *fakeCodeStatsReader) ListByRepoKeys([]string) ([]model.CodeRepoSync, error) {
	return f.syncs, f.syncErr
}

func (f *fakeCodeStatsReader) ListDailyByRepoKeys([]string) ([]model.CodeRepoDailyChange, error) {
	return f.daily, f.dailyErr
}

func newDashboardServiceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	cleanupTestDB(t, db)
	if err := db.AutoMigrate(
		&model.User{}, &model.Project{}, &model.Issue{}, &model.IssueInternalMeta{},
		&model.IssueRecommendation{}, &model.ReviewRun{}, &model.ReviewPullRequest{},
		&model.Version{}, &model.QuotaAccount{}, &model.IssuePullRequest{},
		&model.BotScheduleTask{}, &model.Bot{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// newDashboardService 不带代码统计读侧：两块按降级返回，既有用例不受影响。
func newDashboardService(t *testing.T, db *gorm.DB) *DashboardService {
	t.Helper()
	return NewDashboardService(repository.NewDashboardRepository(db), nil)
}

// newDashboardServiceWithCodeStats 注入代码统计假实现。
func newDashboardServiceWithCodeStats(t *testing.T, db *gorm.DB, codeStats codeStatsReader) *DashboardService {
	t.Helper()
	return NewDashboardService(repository.NewDashboardRepository(db), codeStats)
}

func dashboardSeedUser(t *testing.T, db *gorm.DB) string {
	t.Helper()
	id := uuid.NewString()
	if err := db.Create(&model.User{ID: id, Username: "u" + id[:8], Email: id[:8] + "@example.com", PasswordHash: "x", CreatedAt: time.Now(), UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	return id
}

func dashboardSeedProject(t *testing.T, db *gorm.DB, userID, name string) string {
	t.Helper()
	id := uuid.NewString()
	if err := db.Create(&model.Project{ID: id, UserID: userID, Name: name, CreatedAt: time.Now(), UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	return id
}

func dashboardSeedIssue(t *testing.T, db *gorm.DB, projectID string, created time.Time) string {
	t.Helper()
	id := uuid.NewString()
	if err := db.Create(&model.Issue{ID: id, ProjectID: projectID, Title: "i-" + id[:8], State: model.IssueStateOpen, CreatedAt: created, UpdatedAt: created}).Error; err != nil {
		t.Fatalf("create issue: %v", err)
	}
	return id
}

func TestDashboardFlowBlock(t *testing.T) {
	db := newDashboardServiceTestDB(t)
	userID := dashboardSeedUser(t, db)
	now := time.Now().UTC()
	pid := dashboardSeedProject(t, db, userID, "项目A")

	// 3 open（2 默认 todo + 1 显式 todo）+ 1 in_progress + 1 done
	for i := 0; i < 2; i++ {
		dashboardSeedIssue(t, db, pid, now)
	}
	iid := dashboardSeedIssue(t, db, pid, now)
	if err := db.Create(&model.IssueInternalMeta{IssueID: iid, WorkflowStatus: model.IssueWorkflowStatusTodo, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	prog := dashboardSeedIssue(t, db, pid, now)
	if err := db.Create(&model.IssueInternalMeta{IssueID: prog, WorkflowStatus: model.IssueWorkflowStatusInProgress, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	done := dashboardSeedIssue(t, db, pid, now)
	// 周期样本：2 天前 started，1 天前 completed（零时长样本另造一条）
	started := now.Add(-48 * time.Hour)
	completed := now.Add(-24 * time.Hour)
	if err := db.Create(&model.IssueInternalMeta{IssueID: done, WorkflowStatus: model.IssueWorkflowStatusDone, StartedAt: &started, CompletedAt: &completed, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	done2 := dashboardSeedIssue(t, db, pid, now)
	zero := now.Add(-24 * time.Hour)
	if err := db.Create(&model.IssueInternalMeta{IssueID: done2, WorkflowStatus: model.IssueWorkflowStatusDone, StartedAt: &zero, CompletedAt: &zero, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	// 今天创建 2 条 internal + 1 条 github
	dashboardSeedIssue(t, db, pid, now)
	dashboardSeedIssue(t, db, pid, now)
	if err := db.Create(&model.Issue{ID: uuid.NewString(), ProjectID: pid, Title: "gh", State: model.IssueStateOpen, Source: model.IssueSourceGitHub, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}

	svc := newDashboardService(t, db)
	resp, err := svc.GetOverview(context.Background(), userID)
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	flow := resp.Flow
	if flow == nil || flow.Complete != nil {
		t.Fatalf("flow must be present and complete: %+v", flow)
	}

	sumOpen := 0
	for _, row := range resp.OpenIssuesByProject {
		sumOpen += row.OpenIssueCount
	}
	if flow.TodoCount+flow.InProgressCount != sumOpen {
		t.Fatalf("identity todo+in_progress=%d != Σopen=%d", flow.TodoCount+flow.InProgressCount, sumOpen)
	}
	if flow.TodoCount != 6 || flow.InProgressCount != 1 {
		t.Fatalf("buckets=%d/%d, want 6/1（显式 todo 归待办；无 meta 的 open 含 github 同步也入桶）", flow.TodoCount, flow.InProgressCount)
	}
	if len(flow.DailyCreated) != dashboardResolvedWindowDays {
		t.Fatalf("daily_created=%d, want %d", len(flow.DailyCreated), dashboardResolvedWindowDays)
	}
	today := now.Truncate(24 * time.Hour).Format("2006-01-02")
	for _, point := range flow.DailyCreated {
		if point.Date == today && point.CreatedCount != 8 {
			t.Fatalf("today created=%d, want 8（全部 internal 创建，github 排除）", point.CreatedCount)
		}
	}
	if len(flow.CycleTimeByProject) != 1 {
		t.Fatalf("cycle rows=%d, want 1（零时长剔除后只剩项目A）", len(flow.CycleTimeByProject))
	}
	cycle := flow.CycleTimeByProject[0]
	if cycle.CompletedCount != 1 || cycle.MedianDays <= 0 {
		t.Fatalf("cycle=%+v, want 1 sample with positive median", cycle)
	}
	// 恒等式：Σcycle completed_count ≤ Σdaily_resolved
	sumResolved := 0
	for _, point := range resp.DailyResolved {
		sumResolved += point.ResolvedCount
	}
	sumCycle := 0
	for _, row := range flow.CycleTimeByProject {
		sumCycle += row.CompletedCount
	}
	if sumCycle > sumResolved {
		t.Fatalf("Σcycle %d > Σresolved %d", sumCycle, sumResolved)
	}
	if flow.BacklogAge.Under7d+flow.BacklogAge.D7To30d+flow.BacklogAge.Over30d != sumOpen {
		t.Fatalf("backlog age identity broken: %+v vs Σopen=%d", flow.BacklogAge, sumOpen)
	}
}

// dashboardCycleTimeByProject：空切片返回空列表；偶数样本取中间两数均值；
// 排序 completed_count 降序、项目名升序；截前 limit。
func TestDashboardCycleTimeMedian(t *testing.T) {
	// 空切片：无项目行
	if got := dashboardCycleTimeByProject(nil, 5); len(got) != 0 {
		t.Fatalf("empty samples must give empty list, got %+v", got)
	}

	// 偶数样本（1、3 天）→ 中位数 2.0
	p1 := repository.DashboardCycleTimeSample{ProjectID: "甲", ProjectName: "甲",
		StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p1.CompletedAt = p1.StartedAt.Add(24 * time.Hour)
	p2 := repository.DashboardCycleTimeSample{ProjectID: "甲", ProjectName: "甲",
		StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p2.CompletedAt = p2.StartedAt.Add(72 * time.Hour)
	got := dashboardCycleTimeByProject([]repository.DashboardCycleTimeSample{p1, p2}, 5)
	if len(got) != 1 || got[0].MedianDays != 2.0 || got[0].CompletedCount != 2 {
		t.Fatalf("median=%+v, want 2.0/2", got)
	}

	// 零时长剔除：started==completed 的样本不进计数
	zero := repository.DashboardCycleTimeSample{ProjectID: "乙", ProjectName: "乙",
		StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), CompletedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	got = dashboardCycleTimeByProject([]repository.DashboardCycleTimeSample{zero}, 5)
	if len(got) != 0 {
		t.Fatalf("zero-duration sample must be dropped, got %+v", got)
	}

	// 排序与截断：completed_count 降序，同数按项目名升序
	samples := []repository.DashboardCycleTimeSample{
		repository.DashboardCycleTimeSample{ProjectID: "丙", ProjectName: "丙", StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), CompletedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
		repository.DashboardCycleTimeSample{ProjectID: "乙", ProjectName: "乙", StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), CompletedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
		repository.DashboardCycleTimeSample{ProjectID: "甲", ProjectName: "甲", StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), CompletedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
		repository.DashboardCycleTimeSample{ProjectID: "甲", ProjectName: "甲", StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), CompletedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
	}
	got = dashboardCycleTimeByProject(samples, 2)
	// 同 completed_count 按项目名字典序（Unicode 码点：丙 U+4E19 < 乙 U+4E59 < 甲 U+7532）
	if len(got) != 2 || got[0].ProjectName != "甲" || got[0].CompletedCount != 2 || got[1].ProjectName != "丙" {
		t.Fatalf("sort/limit broken: %+v", got)
	}
}

// flow 块子查询失败 → 整块降级 complete=false、结构完整、绝不 500。
// 去掉 started_at 列只打断 GetCycleTimeSamples（概览核心查询不读该列）。
func TestDashboardFlowDegradedOnError(t *testing.T) {
	db := newDashboardServiceTestDB(t)
	userID := dashboardSeedUser(t, db)
	if err := db.Exec("ALTER TABLE issue_internal_meta DROP COLUMN started_at").Error; err != nil {
		t.Fatalf("drop column: %v", err)
	}
	svc := newDashboardService(t, db)
	resp, err := svc.GetOverview(context.Background(), userID)
	if err != nil {
		t.Fatalf("GetOverview must not fail: %v", err)
	}
	if resp.Flow == nil {
		t.Fatal("flow block must degrade, not disappear")
	}
	if resp.Flow.Complete == nil || *resp.Flow.Complete {
		t.Fatal("flow complete must be present and false")
	}
	if resp.Flow.DailyCreated == nil || resp.Flow.CycleTimeByProject == nil {
		t.Fatal("degraded flow must keep complete structure")
	}
}

// 代码规模读侧：按 repo_key 去重（两项目共用一库只算一次）、code_lines 降序、
// 项目名升序、total 只累加 ready、languages 按 code 降序、搁置项目排除。
func TestDashboardCodeScaleAggregation(t *testing.T) {
	shared := repository.CodeProjectRef{ProjectID: "p-甲", ProjectName: "甲项目",
		CodeOwner: "Org", CodeRepo: "Alpha"}
	other := repository.CodeProjectRef{ProjectID: "p-乙", ProjectName: "乙项目",
		CodeIntegrationID: "forge-1", CodeOwner: "org", CodeRepo: "beta"}
	// 与 shared 同仓不同大小写：同一 repo_key，去重后归并。
	sharedLower := repository.CodeProjectRef{ProjectID: "p-丙", ProjectName: "丙项目",
		CodeOwner: "org", CodeRepo: "alpha"}

	fake := &fakeCodeStatsReader{
		projects: []repository.CodeProjectRef{shared, other, sharedLower},
		syncs: []model.CodeRepoSync{
			{RepoKey: "github-default/org/alpha", Status: model.CodeRepoSyncStatusReady,
				CodeLines: 100, HeadSHA: "sha-alpha",
				LanguagesJSON: `[{"name":"Go","code":80,"comment":15,"blank":5,"files":3},{"name":"JSON","code":20,"comment":0,"blank":0,"files":1}]`},
			{RepoKey: "forge-1/org/beta", Status: model.CodeRepoSyncStatusReady,
				CodeLines: 200, HeadSHA: "sha-beta"},
		},
	}
	svc := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), fake)
	resp, err := svc.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	scale := resp.CodeScale
	if scale == nil || scale.Complete != nil {
		t.Fatalf("scale must be present and complete: %+v", scale)
	}
	if len(scale.Repos) != 2 {
		t.Fatalf("repos=%d, want 2（共用仓库去重）", len(scale.Repos))
	}
	// code_lines 降序：beta(200) 在前，alpha(100) 在后。
	if scale.Repos[0].RepoKey != "forge-1/org/beta" || scale.Repos[1].RepoKey != "github-default/org/alpha" {
		t.Fatalf("sort by code_lines broken: %+v", scale.Repos)
	}
	if scale.TotalCodeLines != 300 {
		t.Fatalf("total=%d, want 300", scale.TotalCodeLines)
	}
	alpha := scale.Repos[1]
	if len(alpha.ProjectIds) != 2 || len(alpha.ProjectNames) != 2 {
		t.Fatalf("alpha refs: %+v", alpha)
	}
	// 项目名升序：丙(U+4E19) < 甲(U+7532)；乙项目绑定的是 beta，不在此行。
	if alpha.ProjectNames[0] != "丙项目" || alpha.ProjectNames[1] != "甲项目" ||
		alpha.ProjectIds[0] != "p-丙" || alpha.ProjectIds[1] != "p-甲" {
		t.Fatalf("project name order: %+v", alpha)
	}
	if alpha.Owner != "org" || alpha.Repo != "alpha" {
		t.Fatalf("owner/repo must be lowercase normalized: %+v", alpha)
	}
	if alpha.HeadSha == nil || *alpha.HeadSha != "sha-alpha" {
		t.Fatalf("head sha: %+v", alpha.HeadSha)
	}
	// languages 按 code 降序。
	if len(alpha.Languages) != 2 || alpha.Languages[0].Name != "Go" || alpha.Languages[1].Name != "JSON" {
		t.Fatalf("languages order: %+v", alpha.Languages)
	}
}

// 代码规模读侧：非 ready 行不给行数、带原因；库里没有采集行的仓库按 pending
// 展示（同样是 status≠ready 的原因行）。
func TestDashboardCodeScaleNonReadyRows(t *testing.T) {
	bound := repository.CodeProjectRef{ProjectID: "p-1", ProjectName: "项目一",
		CodeIntegrationID: "forge-1", CodeOwner: "o", CodeRepo: "r"}
	fake := &fakeCodeStatsReader{
		projects: []repository.CodeProjectRef{bound},
		syncs: []model.CodeRepoSync{
			{RepoKey: "forge-1/o/r", Status: model.CodeRepoSyncStatusFailed, ErrorMessage: "克隆失败：连接超时"},
		},
	}
	svc := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), fake)
	resp, err := svc.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	scale := resp.CodeScale
	if len(scale.Repos) != 1 {
		t.Fatalf("repos=%d, want 1", len(scale.Repos))
	}
	row := scale.Repos[0]
	if row.Status != model.CodeRepoSyncStatusFailed || row.CodeLines != 0 {
		t.Fatalf("failed row: %+v", row)
	}
	if row.Error == nil || *row.Error != "克隆失败：连接超时" {
		t.Fatalf("error message: %+v", row.Error)
	}
	if row.HeadSha != nil || len(row.Languages) != 0 {
		t.Fatalf("non-ready row must not carry stats: %+v", row)
	}
	if scale.TotalCodeLines != 0 {
		t.Fatalf("total must exclude non-ready rows, got %d", scale.TotalCodeLines)
	}

	// 无采集行：pending + 默认原因。
	fake.syncs = nil
	resp, err = svc.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	row = resp.CodeScale.Repos[0]
	if row.Status != model.CodeRepoSyncStatusPending || row.Error == nil || *row.Error == "" {
		t.Fatalf("pending row: %+v", row)
	}
}

// 代码规模/代码变更读侧查询失败：对应块 complete=false、结构完整、整页不 500。
func TestDashboardCodeBlocksDegradedOnError(t *testing.T) {
	fake := &fakeCodeStatsReader{projErr: context.DeadlineExceeded}
	svc := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), fake)
	resp, err := svc.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview must not fail: %v", err)
	}
	if resp.CodeScale == nil || resp.CodeScale.Complete == nil || *resp.CodeScale.Complete {
		t.Fatalf("scale must degrade: %+v", resp.CodeScale)
	}
	if resp.CodeChanges == nil || resp.CodeChanges.Complete == nil || *resp.CodeChanges.Complete {
		t.Fatalf("changes must degrade: %+v", resp.CodeChanges)
	}
	if resp.CodeScale.Repos == nil || resp.CodeChanges.Projects == nil || resp.CodeChanges.Repos == nil {
		t.Fatal("degraded blocks must keep complete structure")
	}

	// syncs 查询失败同样只降级。
	fake2 := &fakeCodeStatsReader{syncErr: context.DeadlineExceeded,
		projects: []repository.CodeProjectRef{{ProjectID: "p", ProjectName: "项目", CodeOwner: "o", CodeRepo: "r"}}}
	svc2 := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), fake2)
	resp2, err := svc2.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview must not fail: %v", err)
	}
	if resp2.CodeScale.Complete == nil || *resp2.CodeScale.Complete {
		t.Fatalf("scale must degrade on syncs error: %+v", resp2.CodeScale)
	}

	// daily 查询失败只降级 code_changes。
	fake3 := &fakeCodeStatsReader{dailyErr: context.DeadlineExceeded,
		projects: []repository.CodeProjectRef{{ProjectID: "p", ProjectName: "项目", CodeOwner: "o", CodeRepo: "r"}},
		syncs:    []model.CodeRepoSync{{RepoKey: "github-default/o/r", Status: model.CodeRepoSyncStatusReady}},
	}
	svc3 := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), fake3)
	resp3, err := svc3.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview must not fail: %v", err)
	}
	if resp3.CodeScale.Complete != nil {
		t.Fatalf("scale must stay complete: %+v", resp3.CodeScale)
	}
	if resp3.CodeChanges.Complete == nil || *resp3.CodeChanges.Complete {
		t.Fatalf("changes must degrade on daily error: %+v", resp3.CodeChanges)
	}
	// 结构完整：projects 照常返回，repos 为空数组而非缺省。
	if resp3.CodeChanges.Repos == nil || len(resp3.CodeChanges.Repos) != 0 {
		t.Fatalf("degraded changes must keep empty repos structure: %+v", resp3.CodeChanges.Repos)
	}
	if len(resp3.CodeChanges.Projects) != 1 {
		t.Fatalf("degraded changes must keep projects: %+v", resp3.CodeChanges.Projects)
	}
}

// 空数据形状：没有任何项目时两块均为空结构且不降级。
func TestDashboardCodeBlocksEmpty(t *testing.T) {
	svc := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), &fakeCodeStatsReader{})
	resp, err := svc.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	if resp.CodeScale == nil || resp.CodeScale.Complete != nil {
		t.Fatalf("scale empty shape: %+v", resp.CodeScale)
	}
	if len(resp.CodeScale.Repos) != 0 || resp.CodeScale.TotalCodeLines != 0 {
		t.Fatalf("scale must be empty: %+v", resp.CodeScale)
	}
	if resp.CodeChanges == nil || resp.CodeChanges.Complete != nil {
		t.Fatalf("changes empty shape: %+v", resp.CodeChanges)
	}
	if len(resp.CodeChanges.Projects) != 0 || len(resp.CodeChanges.Repos) != 0 {
		t.Fatalf("changes must be empty: %+v", resp.CodeChanges)
	}
}

// 代码变更读侧：projects 含未绑定（不可选原因）、ready（可选）、failed（原因）
// 三类；repos 只含被引用仓库、逐日 30 条缺日补 0、库值落对日期。
func TestDashboardCodeChangesBlock(t *testing.T) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	readyDate := today.Format("2006-01-02")
	fake := &fakeCodeStatsReader{
		projects: []repository.CodeProjectRef{
			{ProjectID: "p-1", ProjectName: "未绑定"},
			{ProjectID: "p-2", ProjectName: "就绪", CodeOwner: "o", CodeRepo: "ready"},
			{ProjectID: "p-3", ProjectName: "失败", CodeIntegrationID: "forge-1", CodeOwner: "o", CodeRepo: "broken"},
		},
		syncs: []model.CodeRepoSync{
			{RepoKey: "github-default/o/ready", Status: model.CodeRepoSyncStatusReady},
			{RepoKey: "forge-1/o/broken", Status: model.CodeRepoSyncStatusFailed, ErrorMessage: "推送时网络中断"},
		},
		daily: []model.CodeRepoDailyChange{
			{RepoKey: "github-default/o/ready", Date: readyDate, Additions: 12, Deletions: 3},
		},
	}
	svc := newDashboardServiceWithCodeStats(t, newDashboardServiceTestDB(t), fake)
	resp, err := svc.GetOverview(context.Background(), "u1")
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	changes := resp.CodeChanges
	if changes.Complete != nil {
		t.Fatalf("changes must be complete: %+v", changes)
	}
	if len(changes.Projects) != 3 {
		t.Fatalf("projects=%d, want 3（全部未搁置项目）", len(changes.Projects))
	}
	unbound := changes.Projects[0]
	if unbound.RepoKey != nil || unbound.UnavailableReason == nil || *unbound.UnavailableReason != "未绑定代码仓" {
		t.Fatalf("unbound project: %+v", unbound)
	}
	ready := changes.Projects[1]
	if ready.RepoKey == nil || *ready.RepoKey != "github-default/o/ready" || ready.UnavailableReason != nil {
		t.Fatalf("ready project: %+v", ready)
	}
	broken := changes.Projects[2]
	// 下拉项只说状态短句：原始报错（推送时网络中断）留在 code_scale.repos[].error
	if broken.RepoKey != nil || broken.UnavailableReason == nil || *broken.UnavailableReason != "代码仓采集失败" {
		t.Fatalf("failed project: %+v", broken)
	}
	if len(changes.Repos) != 2 {
		t.Fatalf("repos=%d, want 2", len(changes.Repos))
	}
	for _, repo := range changes.Repos {
		if len(repo.Daily) != dashboardResolvedWindowDays {
			t.Fatalf("daily=%d, want %d", len(repo.Daily), dashboardResolvedWindowDays)
		}
	}
	var readyRepo *api.DashboardCodeChangesRepo
	for i := range changes.Repos {
		if changes.Repos[i].RepoKey == "github-default/o/ready" {
			readyRepo = &changes.Repos[i]
		}
	}
	if readyRepo == nil || readyRepo.Status != model.CodeRepoSyncStatusReady {
		t.Fatalf("ready repo missing: %+v", changes.Repos)
	}
	if readyRepo.Daily[len(readyRepo.Daily)-1].Date != readyDate ||
		readyRepo.Daily[len(readyRepo.Daily)-1].Additions != 12 ||
		readyRepo.Daily[len(readyRepo.Daily)-1].Deletions != 3 {
		t.Fatalf("today row must carry stored values: %+v", readyRepo.Daily[len(readyRepo.Daily)-1])
	}
	// 缺日补 0：昨天一条为 0。
	yesterday := readyRepo.Daily[len(readyRepo.Daily)-2]
	if yesterday.Additions != 0 || yesterday.Deletions != 0 {
		t.Fatalf("missing day must be zero: %+v", yesterday)
	}
}
