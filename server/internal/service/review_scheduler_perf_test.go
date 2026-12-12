package service

// 调度热路径的执行计划锁定：10s reviewTick 曾对 15k+ 行 review_runs 每轮跑
// 四次全表扫描（NAS 生产空闲期每 10s ~80MiB rchar、5 小时 157GB 的读放大），
// 根因之一是查询用绑定参数枚举（status IN (?,?)），SQLite 的部分索引可用性
// 判定要求查询谓词蕴含索引 WHERE 子句，绑定参数与字面量之间不成立蕴含。
// 本文件用生产 SQLite 驱动建表、按 createBootIndexes / botSchemaDDL 的对应
// 条目建手工索引，以查询/删除回调捕获生产方法实际执行的 SQL，再逐条跑
// EXPLAIN QUERY PLAN 断言命中部分索引/时间索引、绝不裸扫全表；另覆盖
// delivery/redelivery 保留期清理的 10 分钟节流行为。

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
)

// ---- 捕获与断言设施 ----

// schedCapturedSQL 是一条被执行的 SQL 快照（含占位符参数）。
type schedCapturedSQL struct {
	sql  string
	vars []any
}

// captureSchedulerSQL 注册 query/delete 回调，捕获每条执行的 SQL 与参数，
// 返回取空函数。query 回调手动 BuildQuerySQL（SQL 已构建时为 no-op，重复
// 构建安全）；delete 走 After（内置回调已构建并执行完，Statement.SQL 就绪）。
func captureSchedulerSQL(t *testing.T, db *gorm.DB) func() []schedCapturedSQL {
	t.Helper()
	var mu sync.Mutex
	var captured []schedCapturedSQL
	reg := func(err error) {
		if err != nil {
			t.Fatalf("register capture callback: %v", err)
		}
	}
	reg(db.Callback().Query().Before("gorm:query").Register("test:sched_eqp_query", func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		callbacks.BuildQuerySQL(tx)
		captured = append(captured, schedCapturedSQL{
			sql:  tx.Statement.SQL.String(),
			vars: append([]any{}, tx.Statement.Vars...),
		})
	}))
	reg(db.Callback().Delete().After("gorm:delete").Register("test:sched_eqp_delete", func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, schedCapturedSQL{
			sql:  tx.Statement.SQL.String(),
			vars: append([]any{}, tx.Statement.Vars...),
		})
	}))
	return func() []schedCapturedSQL {
		mu.Lock()
		defer mu.Unlock()
		out := captured
		captured = nil
		return out
	}
}

// takeSchedSQL 按子串挑出目标 SQL 快照。
func takeSchedSQL(t *testing.T, queries []schedCapturedSQL, substr string) schedCapturedSQL {
	t.Helper()
	for _, q := range queries {
		if strings.Contains(q.sql, substr) {
			return q
		}
	}
	t.Fatalf("没有捕获到含 %q 的 SQL，全部：%v", substr, queries)
	return schedCapturedSQL{}
}

// explainSchedSQL 对捕获快照跑 EXPLAIN QUERY PLAN，返回逐行 detail。
func explainSchedSQL(t *testing.T, db *gorm.DB, q schedCapturedSQL) []string {
	t.Helper()
	type eqpRow struct{ Detail string }
	var plan []eqpRow
	if err := db.Raw("EXPLAIN QUERY PLAN "+q.sql, q.vars...).Scan(&plan).Error; err != nil {
		t.Fatalf("explain %q: %v", q.sql, err)
	}
	details := make([]string, 0, len(plan))
	for _, row := range plan {
		details = append(details, row.Detail)
	}
	return details
}

// assertSchedIndexHit 断言计划命中指定索引，且对目标表不存在裸 SCAN（索引
// 全扫 SCAN ... USING (COVERING) INDEX 是允许的——部分索引无键约束时的正常
// 形态，行集已被索引 WHERE 子句收敛）。
func assertSchedIndexHit(t *testing.T, name, table, index string, details []string) {
	t.Helper()
	joined := strings.Join(details, "\n")
	t.Logf("EQP[%s]\n%s", name, joined)
	if !strings.Contains(joined, index) {
		t.Fatalf("%s 必须命中 %s：\n%s", name, index, joined)
	}
	for _, d := range details {
		if strings.Contains(d, "SCAN "+table) && !strings.Contains(d, "USING INDEX") {
			t.Fatalf("%s 不得裸扫 %s：\n%s", name, table, joined)
		}
	}
}

// ---- 测试库与夹具 ----

// newSchedulerPerfDB 生产驱动内存库：迁移调度涉及表，再按 createBootIndexes
// 对应条目建手工索引（DDL 与 cmd/server 逐字一致——部分索引谓词与查询字面量
// 必须同构，两边漂移任何一侧本文件会先红）。
func newSchedulerPerfDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(
		&model.User{}, &model.Project{},
		&model.ProjectReviewSettings{},
		&model.ReviewRun{}, &model.ReviewRunToken{},
		&model.ReviewPullRequest{},
		&model.ReviewDebounce{},
		&model.GitHubWebhookDelivery{}, &model.GitHubWebhookRedelivery{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 共享缓存内存库的 connectionOpener 在句柄关闭前常驻（INT-205 泄漏守卫）。
	cleanupTestDB(t, db)
	for _, idx := range []string{
		// createBootIndexes 调度热路径条目。
		"CREATE INDEX IF NOT EXISTS idx_review_runs_queued ON review_runs(user_id, created_at ASC, id ASC) WHERE status = 'queued'",
		"CREATE INDEX IF NOT EXISTS idx_review_runs_active_user ON review_runs(user_id) WHERE status IN ('dispatched', 'running')",
		"CREATE INDEX IF NOT EXISTS idx_review_runs_dispatch_pending ON review_runs(created_at ASC) WHERE status = 'dispatched'",
		"CREATE INDEX IF NOT EXISTS idx_review_runs_active_code ON review_runs(created_at ASC, id ASC) WHERE kind = 'code' AND status IN ('dispatched', 'running') AND dispatched_at IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS idx_review_runs_cancelled_interrupt ON review_runs(id) WHERE status = 'cancelled' AND dispatch_started_at IS NOT NULL AND stop_attempted_at IS NULL",
		`CREATE INDEX IF NOT EXISTS idx_review_runs_archive_pending ON review_runs(finished_at ASC) WHERE dispatch_started_at IS NOT NULL AND archived_at IS NULL AND status IN ('completed', 'failed', 'timed_out', 'cancelled') AND (dispatched_at IS NOT NULL OR (COALESCE(error_code, '') <> 'dispatch_failed' AND COALESCE(error_code, '') <> 'pr_closed'))`,
		"CREATE INDEX IF NOT EXISTS idx_review_runs_worktree_pending ON review_runs(finished_at ASC) WHERE kind = 'code' AND worktree_state IN ('none', 'branch_pending') AND status IN ('completed', 'failed', 'timed_out', 'cancelled')",
		// 既有条目：在途截止（markTimeouts）与项目设置唯一反查。
		"CREATE INDEX IF NOT EXISTS idx_review_runs_active_deadline ON review_runs(deadline_at) WHERE status IN ('dispatched', 'running')",
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_project_review_settings_repo ON project_review_settings(integration_id, repo_full_name) WHERE enabled = 1",
		// syncPendingPRs：升级后的 (updated_at ASC) 部分索引。
		"CREATE INDEX IF NOT EXISTS idx_review_pull_requests_sync_pending ON review_pull_requests(updated_at ASC) WHERE sync_pending = 1",
		// delivery/redelivery 保留期清理。
		"CREATE INDEX IF NOT EXISTS idx_github_webhook_deliveries_received_at ON github_webhook_deliveries(received_at)",
		"CREATE INDEX IF NOT EXISTS idx_github_webhook_redeliveries_updated_at ON github_webhook_redeliveries(updated_at)",
	} {
		if err := db.Exec(idx).Error; err != nil {
			t.Fatalf("create index: %v", err)
		}
	}
	return db
}

// newSchedulerPerfService 构造只含调度阶段依赖的 ReviewService：t3 用
// fakeReviewT3（各阶段查询后的 T3 调用全部落桩），sink/clients 为 nil（夹具
// 保证不进入需要它们的分支）。节流/重试计数表按真实使用初始化。
func newSchedulerPerfService(t *testing.T, db *gorm.DB) *ReviewService {
	t.Helper()
	return &ReviewService{
		db:               db,
		deliveries:       repository.NewGitHubWebhookDeliveryRepository(db),
		redeliveries:     repository.NewGitHubWebhookRedeliveryRepository(db),
		logger:           zap.NewNop(),
		t3:               &fakeReviewT3{},
		prLocks:          map[string]*sync.Mutex{},
		projectLocks:     map[string]*sync.Mutex{},
		prepRetryChecked: map[string]time.Time{},
		worktreeTries:    map[string]int{},
		worktreeBackoff:  map[string]*worktreeBackoffEntry{},
	}
}

// seedSchedulerRun 落一行可定制的 review_runs（缺省 queued 代码运行）。
func seedSchedulerRun(t *testing.T, db *gorm.DB, mut func(*model.ReviewRun)) model.ReviewRun {
	t.Helper()
	now := time.Now().UTC()
	run := model.ReviewRun{
		ID:     "run-" + uuid.NewString(),
		UserID: "user-perf", ProjectID: "proj-perf",
		Kind:         model.ReviewKindCode,
		RepoFullName: "owner/perf", PRNumber: 1, HeadSHA: "head-1", RoundNumber: 1,
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		EnvironmentID: "env-1", InstanceID: "inst", Model: "m",
		ThreadID: uuid.NewString(), LaunchCommandID: uuid.NewString(), InitialMessageID: uuid.NewString(),
		Status:        model.ReviewRunQueued,
		DeadlineAt:    now.Add(time.Hour),
		WorktreeState: model.ReviewWorktreeNone,
		WorktreePath:  "/wt",
		CreatedAt:     now, UpdatedAt: now,
	}
	if mut != nil {
		mut(&run)
	}
	if err := db.Create(&run).Error; err != nil {
		t.Fatalf("seed review run: %v", err)
	}
	return run
}

// seedSchedulerHistory 批量历史终态归档行：不命中任何调度查询，但让部分索引
// 与全表之间有真实的行数差距（plan 与行数无关，差距让索引选择可复核）。
func seedSchedulerHistory(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	now := time.Now().UTC().Add(-30 * 24 * time.Hour)
	rows := make([]model.ReviewRun, 0, n)
	for i := 0; i < n; i++ {
		fin := now.Add(time.Duration(i) * time.Minute)
		rows = append(rows, model.ReviewRun{
			ID:     "hist-" + uuid.NewString(),
			UserID: "user-perf", ProjectID: "proj-perf",
			Kind:         model.ReviewKindCode,
			RepoFullName: "owner/perf", PRNumber: i + 1, HeadSHA: "h", RoundNumber: 1,
			IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
			EnvironmentID: "env-1", InstanceID: "inst", Model: "m",
			ThreadID: uuid.NewString(), LaunchCommandID: uuid.NewString(), InitialMessageID: uuid.NewString(),
			Status:     model.ReviewRunCompleted,
			DeadlineAt: fin, DispatchStartedAt: &fin, DispatchedAt: &fin,
			FinishedAt: &fin, ArchivedAt: &fin,
			WorktreeState: model.ReviewWorktreeRemoved,
			CreatedAt:     fin.Add(-time.Hour), UpdatedAt: fin,
		})
	}
	if err := db.CreateInBatches(&rows, 50).Error; err != nil {
		t.Fatalf("seed history: %v", err)
	}
}

// ---- EQP：review 调度热路径 ----

// TestReviewScheduler_EQP_IndexHits 对 10s reviewTick 的每条扫描用生产方法
// 真实执行的 SQL 跑 EXPLAIN QUERY PLAN，锁部分索引/时间索引命中。
func TestReviewScheduler_EQP_IndexHits(t *testing.T) {
	db := newSchedulerPerfDB(t)
	svc := newSchedulerPerfService(t, db)
	seedSchedulerHistory(t, db, 300)
	now := time.Now().UTC()

	// 夹具：每个阶段恰好一行目标态。
	seedSchedulerRun(t, db, nil) // queued：promoteQueuedRuns / promoteQueuedRunsTx
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunRunning
		r.DispatchedAt = &now
		r.DeadlineAt = now.Add(-time.Minute) // 已过期：markTimeouts
	})
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunCancelled
		disp := now.Add(-time.Hour)
		r.DispatchStartedAt = &disp // 取消且已派发、未中断：interruptCancelledRuns
	})
	seedSchedulerRun(t, db, nil) // queued：promoteQueuedRuns / promoteQueuedRunsTx
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunRunning
		disp := now.Add(-time.Hour)
		r.DispatchStartedAt = &disp
		r.DispatchedAt = &disp
		r.DeadlineAt = now.Add(-time.Minute) // 已过期：markTimeouts
	})
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunCancelled
		disp := now.Add(-time.Hour)
		r.DispatchStartedAt = &disp // 取消且已派发、未中断：interruptCancelledRuns
	})
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunDispatched
		disp := now.Add(-time.Hour)
		r.DispatchStartedAt = &disp
		r.DispatchedAt = &disp // 已认领且已启动：retryFailedPreparations；不可再被 dispatchRuns 认领
	})
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunFailed
		fin := now.Add(-reviewArchiveSettleWait - time.Hour)
		disp := fin.Add(-time.Hour)
		r.DispatchStartedAt = &disp
		r.DispatchedAt = &disp
		r.FinishedAt = &fin // 终态未归档且超收尾宽限：archiveRuns
	})
	seedSchedulerRun(t, db, func(r *model.ReviewRun) {
		r.Status = model.ReviewRunFailed
		fin := now.Add(-2 * time.Hour)
		r.ArchivedAt = &fin
		fin2 := fin
		r.FinishedAt = &fin2 // 已归档待回收工作区：cleanupWorktrees
	})
	ledger := model.ReviewPullRequest{
		ProjectID: "proj-perf", RepoFullName: "owner/perf", PRNumber: 7,
		IntegrationID: model.ForgeIntegrationBuiltinGitHubID,
		UserID:        "user-perf",
		SyncPending:   true,
		UpdatedAt:     now.Add(-time.Hour),
	}
	// 无 enabled 设置行：主查询 EXISTS 过滤为空（不进入 syncOnePR 的网络面），
	// syncOnePR 的准入复核单独经 syncTargetStillCurrent 触发。
	if err := db.Create(&ledger).Error; err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	if err := db.Create(&model.GitHubWebhookDelivery{
		DeliveryID: "d-1", Event: "push", ReceivedAt: now.Add(-30 * 24 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
	if err := db.Create(&model.GitHubWebhookRedelivery{
		GUID: "g-1", Attempts: 1,
		CreatedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-30 * 24 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed redelivery: %v", err)
	}

	take := captureSchedulerSQL(t, db)

	// 逐个执行生产阶段（捕获真实 SQL）。promote 之后把刚提升行的认领时刻
	// 补上（与真实派发路径一致），让 dispatchRuns 的认领查询只执行不再命中
	//（launchRun 的线程创建不在本测试范围）。
	svc.processDueDebounces(now)
	svc.sweepDeliveryRetention(now)
	svc.promoteQueuedRuns(now)
	if err := db.Model(&model.ReviewRun{}).
		Where("status = ? AND dispatch_started_at IS NULL", model.ReviewRunDispatched).
		Update("dispatch_started_at", now).Error; err != nil {
		t.Fatalf("backfill dispatch_started_at: %v", err)
	}
	svc.dispatchRuns(now)
	svc.retryFailedPreparations(now)
	svc.markTimeouts(now)
	svc.interruptCancelledRuns(now)
	svc.syncPendingPRs(now)
	_ = svc.syncTargetStillCurrent(&ledger, ledger.SyncEpoch)
	svc.archiveRuns(now)
	svc.cleanupWorktrees(now)
	// webhook 反查与 Forgejo 轮询（enabled = 1 字面量化的两条设置行扫描）。
	if _, _, err := svc.findEnabledReviewProjectTx(db, model.ForgeIntegrationBuiltinGitHubID, "owner/perf"); err != nil {
		t.Fatalf("findEnabledReviewProjectTx: %v", err)
	}
	svc.pollForgejoOpenPRs(now)

	queries := take()

	type eqpCase struct {
		name, substr, table, index string
	}
	for _, tc := range []eqpCase{
		// promoteQueuedRuns 主查询：DISTINCT user_id 走 queued 部分索引覆盖扫。
		{"promoteQueuedRuns", "DISTINCT", "review_runs", "idx_review_runs_queued"},
		// promoteQueuedRunsTx 在途计数。
		{"promoteQueuedRunsTx_count", "count(", "review_runs", "idx_review_runs_active_user"},
		// promoteQueuedRunsTx 队列挑行。
		{"promoteQueuedRunsTx_queued", "`kind`", "review_runs", "idx_review_runs_queued"},
		// dispatchRuns 认领。
		{"dispatchRuns", "NOT EXISTS", "review_runs", "idx_review_runs_dispatch_pending"},
		// 准备失败重试扫描。
		{"retryFailedPreparations", "dispatched_at IS NOT NULL", "review_runs", "idx_review_runs_active_code"},
		// 超时扫描。
		{"markTimeouts", "deadline_at <=", "review_runs", "idx_review_runs_active_deadline"},
		// 取消中断扫描。
		{"interruptCancelledRuns", "stop_attempted_at IS NULL", "review_runs", "idx_review_runs_cancelled_interrupt"},
		// 归档扫描。
		{"archiveRuns", "archived_at IS NULL", "review_runs", "idx_review_runs_archive_pending"},
		// 工作区回收扫描。
		{"cleanupWorktrees", "worktree_state IN", "review_runs", "idx_review_runs_worktree_pending"},
		// 待同步 PR：updated_at 部分索引 + EXISTS 子查询按设置表主键点查。
		{"syncPendingPRs", "sync_pending = 1", "review_pull_requests", "idx_review_pull_requests_sync_pending"},
		// syncOnePR 准入复核：project_id 主键点查（enabled = 1 仅作行上过滤），
		// 不得裸扫设置表。
		{"syncTargetStillCurrent", "FROM `project_review_settings`", "project_review_settings", "SEARCH project_review_settings"},
		// webhook 反查：同仓库唯一索引点查。
		{"findEnabledReviewProjectTx", "FROM `project_review_settings` WHERE project_review_settings.enabled = 1", "project_review_settings", "idx_project_review_settings_repo"},
		// Forgejo 轮询：enabled 部分索引收敛扫描。
		{"pollForgejoOpenPRs", "integration_id <> ?", "project_review_settings", "idx_project_review_settings_repo"},
		// delivery/redelivery 保留期清理。
		{"deliveryRetention", "DELETE FROM `github_webhook_deliveries`", "github_webhook_deliveries", "idx_github_webhook_deliveries_received_at"},
		{"redeliveryRetention", "DELETE FROM `github_webhook_redeliveries`", "github_webhook_redeliveries", "idx_github_webhook_redeliveries_updated_at"},
	} {
		q := takeSchedSQL(t, queries, tc.substr)
		details := explainSchedSQL(t, db, q)
		assertSchedIndexHit(t, tc.name, tc.table, tc.index, details)
	}
}

// ---- EQP：bot 5s 定时扫描 ----

// TestBotScheduleScan_EQP_IndexHits 未完成 schedule run 的按键集分页扫描必须
// 走 idx_bot_runs_active_schedule 部分索引（bot_runs 随历史运行无限增长，
// 全表扫每 5s 一次是 NAS 生产空闲读放大的另一来源）。
func TestBotScheduleScan_EQP_IndexHits(t *testing.T) {
	db := newSchedulerPerfDB(t)
	if err := db.AutoMigrate(repository.BotModels()...); err != nil {
		t.Fatalf("migrate bot models: %v", err)
	}
	// 生产索引来自 EnsureBotSchema（botSchemaDDL 含 idx_bot_runs_active_schedule）。
	if err := repository.EnsureBotSchema(db); err != nil {
		t.Fatalf("ensure bot schema: %v", err)
	}
	bots := &BotService{db: db, logger: zap.NewNop()}
	now := time.Now().UTC()
	seedBotRun := func(kind string, finished *time.Time, createdAt time.Time) {
		t.Helper()
		run := model.BotRun{
			ID: "botrun-" + uuid.NewString(), BotID: "bot-1",
			TriggerSource: model.BotTriggerSchedule, TriggerKey: "k-" + uuid.NewString(),
			TriggerContextJSON: "{}", Status: model.BotRunStatusRunning,
			SessionKind: kind, ConfigSnapshotJSON: "{}",
			CreatedAt:  createdAt,
			FinishedAt: finished,
		}
		if err := db.Create(&run).Error; err != nil {
			t.Fatalf("seed bot run: %v", err)
		}
	}
	for i := 0; i < 150; i++ {
		seedBotRun(model.BotSessionKindSchedule, nil, now.Add(-time.Duration(200-i)*time.Minute))
	}
	fin := now.Add(-time.Hour)
	seedBotRun(model.BotSessionKindSchedule, &fin, now.Add(-2*time.Hour)) // 已结束：排除
	seedBotRun(model.BotSessionKindMain, nil, now.Add(-3*time.Hour))      // 主线：排除

	take := captureSchedulerSQL(t, db)
	got := bots.listUnfinishedScheduleRuns()
	queries := take()

	if len(got) != 150 {
		t.Fatalf("应扫到全部 150 条未完成 schedule run，实得 %d", len(got))
	}
	// 瘦投影：游标推进与唤醒所需的三列。
	first := takeSchedSQL(t, queries, "finished_at IS NULL AND session_kind = 'schedule'")
	if strings.Contains(first.sql, "`status`") || strings.Contains(first.sql, "bot_runs.*") {
		t.Fatalf("扫描必须瘦投影（只取 id/bot_id/created_at），实际：\n%s", first.sql)
	}
	for _, q := range queries {
		if !strings.Contains(q.sql, "finished_at IS NULL AND session_kind = 'schedule'") {
			continue
		}
		details := explainSchedSQL(t, db, q)
		assertSchedIndexHit(t, "botScheduleScan", "bot_runs", "idx_bot_runs_active_schedule", details)
	}
}

// ---- 行为：delivery/redelivery 保留期清理节流 ----

// TestSweepDeliveryRetention_Throttles 首次调用立即执行；10 分钟窗口内跳过
// （行保留）；到期后执行（行删除）。按传入 now 判定，假时钟可推进。
func TestSweepDeliveryRetention_Throttles(t *testing.T) {
	db := newSchedulerPerfDB(t)
	svc := newSchedulerPerfService(t, db)
	now := time.Now().UTC()

	seedStale := func(tag string) {
		t.Helper()
		stale := now.Add(-reviewDeliveryRetention - time.Hour)
		if err := db.Create(&model.GitHubWebhookDelivery{
			DeliveryID: "d-" + tag, Event: "push", ReceivedAt: stale,
		}).Error; err != nil {
			t.Fatalf("seed delivery: %v", err)
		}
		if err := db.Create(&model.GitHubWebhookRedelivery{
			GUID: "g-" + tag, Attempts: 1,
			CreatedAt: stale, UpdatedAt: stale,
		}).Error; err != nil {
			t.Fatalf("seed redelivery: %v", err)
		}
	}
	countStale := func() int64 {
		t.Helper()
		var n int64
		if err := db.Model(&model.GitHubWebhookDelivery{}).
			Where("received_at < ?", now.Add(-reviewDeliveryRetention)).
			Count(&n).Error; err != nil {
			t.Fatalf("count deliveries: %v", err)
		}
		var m int64
		if err := db.Model(&model.GitHubWebhookRedelivery{}).
			Where("updated_at < ?", now.Add(-reviewDeliveryRetention)).
			Count(&m).Error; err != nil {
			t.Fatalf("count redeliveries: %v", err)
		}
		return n + m
	}

	// 首次（lastDeliverySweep 零值）：立即执行，超龄行被删。
	seedStale("a")
	svc.sweepDeliveryRetention(now)
	if got := countStale(); got != 0 {
		t.Fatalf("首次清理应删掉超龄行，剩余 %d", got)
	}

	// 窗口内（+5min）：节流跳过，新超龄行保留。
	seedStale("b")
	svc.sweepDeliveryRetention(now.Add(5 * time.Minute))
	if got := countStale(); got != 2 {
		t.Fatalf("10 分钟窗口内必须跳过清理，超龄行应保留 2 条，实得 %d", got)
	}

	// 到期（+11min）：执行清理。
	svc.sweepDeliveryRetention(now.Add(11 * time.Minute))
	if got := countStale(); got != 0 {
		t.Fatalf("窗口到期后应执行清理，剩余 %d", got)
	}
}
