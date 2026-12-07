package repository

// Dashboard 冷查询改造的行为与执行计划锁定——state 下推 LEFT JOIN、
// Flow 五项聚合单次扫描、PR 关联 EXISTS 半连接、精准索引命中。EQP 断言用查询
// 回调捕获生产方法实际执行的 SQL 与参数（不重写查询形状），再逐条跑
// EXPLAIN QUERY PLAN。

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
)

// capturedQuery 是一条被执行的 SQL 快照（含占位符参数）。
type capturedQuery struct {
	sql  string
	vars []any
}

// captureQueries 注册查询回调，捕获每条执行的 SQL 与参数，返回取空函数。
// 不重构生产方法即可拿到真实 SQL 形状（回调挂在 gorm:query 之后，语句已构建）。
func captureQueries(t *testing.T, db *gorm.DB) func() []capturedQuery {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedQuery
	// Scan 走 Rows() → gorm:row 回调；SQL 在回调内此刻尚未构建，手动
	// BuildQuerySQL（SQL 非空时为 no-op，重复构建安全）。
	if err := db.Callback().Row().Before("gorm:row").Register("test:eqp_capture", func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		callbacks.BuildQuerySQL(tx)
		captured = append(captured, capturedQuery{
			sql:  tx.Statement.SQL.String(),
			vars: append([]any{}, tx.Statement.Vars...),
		})
	}); err != nil {
		t.Fatalf("register capture callback: %v", err)
	}
	return func() []capturedQuery {
		mu.Lock()
		defer mu.Unlock()
		out := captured
		captured = nil
		return out
	}
}

// explainCaptured 对捕获快照跑 EXPLAIN QUERY PLAN，返回逐行 detail。
func explainCaptured(t *testing.T, db *gorm.DB, q capturedQuery) []string {
	t.Helper()
	type eqpRow struct {
		Detail string
	}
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

// takeQuery 按子串挑出目标 SQL 快照（dashboard 方法各执行一条）。
func takeQuery(t *testing.T, queries []capturedQuery, substr string) capturedQuery {
	t.Helper()
	for _, q := range queries {
		if strings.Contains(q.sql, substr) {
			return q
		}
	}
	t.Fatalf("没有捕获到含 %q 的 SQL，全部：%v", substr, queries)
	return capturedQuery{}
}

// TestDashboardOpenIssueCounts_PushdownKeepsZeroAndClosedOnlyProjects state 下推
// JOIN ON 后，零 issue 项目与只有关闭 issue 的项目必须保留行且计数为 0，
// done 的 open issue 不计入（未完成口径不变）。
func TestDashboardOpenIssueCounts_PushdownKeepsZeroAndClosedOnlyProjects(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	repo := NewDashboardRepository(db)
	now := time.Now().UTC()

	zero := dashboardTestProject(t, db, userID, "零issue", now, false)
	closedOnly := dashboardTestProject(t, db, userID, "只有关闭", now, false)
	mixed := dashboardTestProject(t, db, userID, "混合", now, false)

	for i := 0; i < 2; i++ {
		iid := dashboardTestIssue(t, db, closedOnly, "i")
		if err := db.Model(&model.Issue{}).Where("id = ?", iid).Update("state", model.IssueStateClosed).Error; err != nil {
			t.Fatalf("close issue: %v", err)
		}
	}
	openDone := dashboardTestIssue(t, db, mixed, "open done")
	if err := db.Create(&model.IssueInternalMeta{IssueID: openDone, WorkflowStatus: model.IssueWorkflowStatusDone, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("create meta: %v", err)
	}
	dashboardTestIssue(t, db, mixed, "open plain")

	rows, err := repo.GetOpenIssueCounts(userID)
	if err != nil {
		t.Fatalf("GetOpenIssueCounts: %v", err)
	}
	byID := map[string]int{}
	for _, row := range rows {
		byID[row.ProjectID] = row.OpenIssueCount
	}
	if len(rows) != 3 {
		t.Fatalf("期望 3 个项目行（零 issue 与全关闭都不丢行），got %d", len(rows))
	}
	if byID[zero] != 0 || byID[closedOnly] != 0 {
		t.Fatalf("零 issue/全关闭项目计数必须为 0：%+v", byID)
	}
	if byID[mixed] != 1 {
		t.Fatalf("open done 不得计入，混合项目计数 want 1 got %d", byID[mixed])
	}
}

// TestDashboardFlowIssueStats_MatchesSplitQueries 合并扫描与拆开的两条查询
// （拆分前的 GetWorkflowBuckets + GetBacklogAge，见 dashboard_flow_legacy_test.go）逐项一致，并覆盖 meta 缺行（未设置
// 归待办）与三档边界。
func TestDashboardFlowIssueStats_MatchesSplitQueries(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	repo := NewDashboardRepository(db)
	now := time.Now().UTC()
	pid := dashboardTestProject(t, db, userID, "项目A", now, false)
	shelved := dashboardTestProject(t, db, userID, "搁置", now, true)

	mk := func(projectID string, status *model.IssueWorkflowStatus, created time.Time) {
		iid := dashboardTestIssue(t, db, projectID, "i")
		if err := db.Model(&model.Issue{}).Where("id = ?", iid).Update("created_at", created).Error; err != nil {
			t.Fatalf("update created_at: %v", err)
		}
		if status != nil {
			if err := db.Create(&model.IssueInternalMeta{IssueID: iid, WorkflowStatus: *status, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
				t.Fatalf("create meta: %v", err)
			}
		}
	}
	noStatus := (*model.IssueWorkflowStatus)(nil)
	todo := model.IssueWorkflowStatusTodo
	inProgress := model.IssueWorkflowStatusInProgress
	done := model.IssueWorkflowStatusDone
	mk(pid, noStatus, now.Add(-24*time.Hour))        // 未设置 → todo；<7d
	mk(pid, &todo, now.Add(-10*24*time.Hour))        // todo；7-30d
	mk(pid, &inProgress, now.Add(-40*24*time.Hour))  // in_progress；>30d
	mk(pid, &done, now.Add(-2*24*time.Hour))         // done：全部排除
	mk(shelved, &inProgress, now.Add(-24*time.Hour)) // 搁置排除

	under7 := now.Add(-7 * 24 * time.Hour)
	under30 := now.Add(-30 * 24 * time.Hour)

	flow, err := repo.GetFlowIssueStats(userID, under7, under30)
	if err != nil {
		t.Fatalf("GetFlowIssueStats: %v", err)
	}
	buckets, err := repo.legacyWorkflowBuckets(userID)
	if err != nil {
		t.Fatalf("GetWorkflowBuckets: %v", err)
	}
	age, err := repo.legacyBacklogAge(userID, under7, under30)
	if err != nil {
		t.Fatalf("GetBacklogAge: %v", err)
	}

	if flow.TodoCount != buckets.TodoCount || flow.InProgressCount != buckets.InProgressCount {
		t.Fatalf("两桶不一致：flow=%+v buckets=%+v", flow, buckets)
	}
	if flow.Under7d != age.Under7d || flow.D7To30d != age.D7To30d || flow.Over30d != age.Over30d {
		t.Fatalf("三档不一致：flow=%+v age=%+v", flow, age)
	}
	if flow.TodoCount != 2 || flow.InProgressCount != 1 || flow.Under7d != 1 || flow.D7To30d != 1 || flow.Over30d != 1 {
		t.Fatalf("夹具期望 2/1/1/1/1，got %+v", flow)
	}
	// 恒等式：todo+in_progress == 三档之和。
	if flow.TodoCount+flow.InProgressCount != flow.Under7d+flow.D7To30d+flow.Over30d {
		t.Fatalf("恒等式破坏：%+v", flow)
	}
}

// TestDashboardFlowIssueStats_OpenCountIdentity 生产聚合的恒等式锁定：
// todo+in_progress == 三档之和 == Σopen_issue_count（概览计数）。夹具覆盖
// meta 缺行、workflow_status 空串、todo/in_progress/done 与搁置项目排除——
// 分母口径一旦在两处实现间分叉（历史形态：GetOpenIssueCounts 与 Flow 分桶
// 各写一份「开启且未完成」），本测试直接失败。
func TestDashboardFlowIssueStats_OpenCountIdentity(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	repo := NewDashboardRepository(db)
	now := time.Now().UTC()
	pid := dashboardTestProject(t, db, userID, "项目A", now, false)
	shelved := dashboardTestProject(t, db, userID, "搁置项目", now, true)

	// status 为 nil 表示不建 meta 行（LEFT JOIN 出 NULL）。
	mk := func(projectID string, status *model.IssueWorkflowStatus, created time.Time) {
		iid := dashboardTestIssue(t, db, projectID, "i")
		if err := db.Model(&model.Issue{}).Where("id = ?", iid).Update("created_at", created).Error; err != nil {
			t.Fatalf("update created_at: %v", err)
		}
		if status == nil {
			return
		}
		if err := db.Create(&model.IssueInternalMeta{IssueID: iid, WorkflowStatus: *status, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("create meta: %v", err)
		}
	}
	empty := model.IssueWorkflowStatus("")
	todo := model.IssueWorkflowStatusTodo
	inProgress := model.IssueWorkflowStatusInProgress
	done := model.IssueWorkflowStatusDone
	mk(pid, nil, now.Add(-24*time.Hour))             // meta 缺行 → 待办；<7d
	mk(pid, &empty, now.Add(-10*24*time.Hour))       // 空串 → 待办；7-30d
	mk(pid, &todo, now.Add(-40*24*time.Hour))        // 待办；>30d
	mk(pid, &inProgress, now.Add(-24*time.Hour))     // 进行中；<7d
	mk(pid, &done, now.Add(-24*time.Hour))           // done：全部排除
	mk(shelved, &inProgress, now.Add(-24*time.Hour)) // 搁置项目：全部排除

	flow, err := repo.GetFlowIssueStats(userID, now.Add(-7*24*time.Hour), now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("GetFlowIssueStats: %v", err)
	}
	if flow.TodoCount != 3 || flow.InProgressCount != 1 {
		t.Fatalf("buckets=%+v, want todo=3 in_progress=1（meta 缺行与空串归待办，done 与搁置排除）", flow)
	}
	if flow.Under7d != 2 || flow.D7To30d != 1 || flow.Over30d != 1 {
		t.Fatalf("age=%+v, want 2/1/1", flow)
	}

	openCounts, err := repo.GetOpenIssueCounts(userID)
	if err != nil {
		t.Fatalf("GetOpenIssueCounts: %v", err)
	}
	sum := 0
	for _, row := range openCounts {
		sum += row.OpenIssueCount
	}
	if sum != 4 {
		t.Fatalf("Σopen_issue_count=%d, want 4（搁置项目不进概览）", sum)
	}
	if flow.TodoCount+flow.InProgressCount != sum {
		t.Fatalf("恒等式破坏：todo+in_progress=%d, Σopen_issue_count=%d", flow.TodoCount+flow.InProgressCount, sum)
	}
	if flow.Under7d+flow.D7To30d+flow.Over30d != sum {
		t.Fatalf("恒等式破坏：三档之和=%d, Σopen_issue_count=%d", flow.Under7d+flow.D7To30d+flow.Over30d, sum)
	}
}

// TestDashboard_EQP_IndexHits 对每条 Dashboard 查询用生产方法真实执行的 SQL
// 跑 EXPLAIN QUERY PLAN，锁精准索引命中。
func TestDashboard_EQP_IndexHits(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	repo := NewDashboardRepository(db)

	// 夹具：两项目，open/closed 混合，internal meta 带 completed_at/started_at，
	// PR 关联混合 merged/open/closed。
	now := time.Now().UTC()
	p1 := dashboardTestProject(t, db, userID, "项目A", now, false)
	p2 := dashboardTestProject(t, db, userID, "项目B", now, false)
	today := now.Truncate(24 * time.Hour)
	for i := 0; i < 30; i++ {
		iid := dashboardTestIssue(t, db, p1, "i")
		state := model.IssueStateOpen
		if i%5 == 0 {
			state = model.IssueStateClosed
		}
		if err := db.Model(&model.Issue{}).Where("id = ?", iid).Updates(map[string]any{"state": state, "source": model.IssueSourceInternal, "created_at": today.AddDate(0, 0, -(i % 40))}).Error; err != nil {
			t.Fatalf("update issue: %v", err)
		}
		if i%3 == 0 {
			completed := today.AddDate(0, 0, -(i % 25))
			if err := db.Create(&model.IssueInternalMeta{
				IssueID: iid, WorkflowStatus: model.IssueWorkflowStatusDone,
				StartedAt:   ptrTime(completed.Add(-48 * time.Hour)),
				CompletedAt: &completed, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("create meta: %v", err)
			}
		}
		if i%4 == 0 {
			prState := model.IssuePullRequestStateMerged
			if i%8 == 0 {
				prState = model.IssuePullRequestStateOpen
			}
			if err := db.Create(&model.IssuePullRequest{ID: uuid.NewString(), IssueID: iid, ProjectID: p1, RepoFullName: "o/r", Number: i + 1, State: prState, SyncedAt: now, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
				t.Fatalf("create pr: %v", err)
			}
		}
	}
	dashboardTestIssue(t, db, p2, "i") // 零 meta 项目

	// 生产手工索引（createBootIndexes 对应条目；newDashboardTestDB 只有 AutoMigrate）。
	for _, idx := range []string{
		"CREATE INDEX IF NOT EXISTS idx_issues_project_state_created ON issues(project_id, state, created_at)",
		"CREATE INDEX IF NOT EXISTS idx_issues_project_source_created ON issues(project_id, source, created_at)",
		"CREATE INDEX IF NOT EXISTS idx_issue_internal_meta_completed ON issue_internal_meta(completed_at, issue_id, started_at) WHERE completed_at IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS idx_issue_pull_requests_issue_state ON issue_pull_requests(issue_id, state)",
	} {
		if err := db.Exec(idx).Error; err != nil {
			t.Fatalf("create index: %v", err)
		}
	}

	take := captureQueries(t, db)
	start := today.AddDate(0, 0, -29)
	end := today.AddDate(0, 0, 1)

	// 逐个执行生产方法（捕获真实 SQL）。
	if _, err := repo.GetOpenIssueCounts(userID); err != nil {
		t.Fatalf("GetOpenIssueCounts: %v", err)
	}
	if _, err := repo.GetFlowIssueStats(userID, today.AddDate(0, 0, -7), today.AddDate(0, 0, -30)); err != nil {
		t.Fatalf("GetFlowIssueStats: %v", err)
	}
	if _, err := repo.GetDailyResolvedCounts(userID, start, end); err != nil {
		t.Fatalf("GetDailyResolvedCounts: %v", err)
	}
	if _, err := repo.GetDailyCreatedCounts(userID, start, end); err != nil {
		t.Fatalf("GetDailyCreatedCounts: %v", err)
	}
	if _, err := repo.GetCycleTimeSamples(userID, start, end); err != nil {
		t.Fatalf("GetCycleTimeSamples: %v", err)
	}
	if _, err := repo.CountUnmergedPRIssues(userID); err != nil {
		t.Fatalf("CountUnmergedPRIssues: %v", err)
	}
	queries := take()

	assertPlan := func(name, substr string, want []string, notWant []string) {
		t.Helper()
		q := takeQuery(t, queries, substr)
		details := explainCaptured(t, db, q)
		joined := strings.Join(details, "\n")
		t.Logf("EQP[%s]\n%s", name, joined)
		for _, w := range want {
			if !strings.Contains(joined, w) {
				t.Fatalf("%s 计划必须包含 %q：\n%s", name, w, joined)
			}
		}
		for _, nw := range notWant {
			if strings.Contains(joined, nw) {
				t.Fatalf("%s 计划不得包含 %q：\n%s", name, nw, joined)
			}
		}
	}

	// state 下推后：issues 按索引点查（不是全表 SCAN），SQL 的 JOIN ON 携带 state。
	q := takeQuery(t, queries, "FROM projects AS p")
	if !strings.Contains(q.sql, "LEFT JOIN issues i ON i.project_id = p.id AND i.state = ?") {
		t.Fatalf("GetOpenIssueCounts 必须把 state 下推进 JOIN ON：\n%s", q.sql)
	}
	assertPlan("GetOpenIssueCounts", "FROM projects AS p",
		[]string{"SEARCH"}, // projects 按 user_id 索引，issues 按索引点查
		[]string{"SCAN issues", "SCAN issue_internal_meta"})

	// Flow 合并：单条 SQL 同算五项；issues 经 (project_id, state, ...) 索引访问。
	flowQ := takeQuery(t, queries, "todo_count")
	for _, must := range []string{"in_progress_count", "under_7d", "d7_to_30d", "over_30d"} {
		if !strings.Contains(flowQ.sql, must) {
			t.Fatalf("GetFlowIssueStats 必须单次扫描同算 %s：\n%s", must, flowQ.sql)
		}
	}
	assertPlan("GetFlowIssueStats", "todo_count",
		[]string{"SEARCH"}, // CROSS JOIN 锁定 p 驱动：issues 按 (project_id, state) 索引点查
		[]string{"SCAN issues", "idx_issues_state (state=?)"})

	// 已解决趋势：CROSS JOIN 锁定 meta 驱动，走 completed_at 部分索引范围扫描。
	assertPlan("GetDailyResolvedCounts", "issue_internal_meta AS m",
		[]string{"idx_issue_internal_meta_completed"}, []string{"SCAN issues"})

	// 新建趋势：source+created 复合索引。
	assertPlan("GetDailyCreatedCounts", "created_count",
		[]string{"idx_issues_project_source_created"}, nil)

	// 周期样本：与 resolved 同向，命中部分索引，禁止全表 SCAN meta/issues。
	assertPlan("GetCycleTimeSamples", "m.started_at, m.completed_at",
		[]string{"idx_issue_internal_meta_completed"}, []string{"SCAN issue_internal_meta", "SCAN issues"})

	// 未合并 PR：EXISTS 半连接按 (issue_id, state) 索引短路，无 JOIN 扇出。
	prQ := takeQuery(t, queries, "issue_pull_requests l")
	if strings.Contains(prQ.sql, "JOIN issue_pull_requests") {
		t.Fatalf("CountUnmergedPRIssues 必须用 EXISTS 半连接：\n%s", prQ.sql)
	}
	assertPlan("CountUnmergedPRIssues", "issue_pull_requests l",
		[]string{"idx_issue_pull_requests_issue_state"}, []string{"SCAN issue_pull_requests"})
}
