package repository

// 数据库提速基准：列表全场景（无 q 首屏/深页、state 首屏、带 q FTS 与
// LIKE、筛选下拉）与 Dashboard 全部冷查询聚合，在万级夹具上测 p50/p95。常规
// `go test ./...` 不跑基准，复测命令：
//
//	go test ./internal/repository -run '^$' -bench 'BenchmarkListScenariosLatency|BenchmarkDashboardAggregatesLatency' -benchtime 1x -v
//
// 夹具与连接形状同 issue_search_bench_test.go（10k issue + WAL + 生产 PRAGMA +
// 生产手工索引），另补 Dashboard 维度：state 混合、internal meta（workflow 分桶
// + completed_at/started_at 60 天散布）、PR 关联混合、零 issue / 全关闭项目。

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/model"
	"gorm.io/gorm"
)

// setupDashboardPerfDB 在列表基准夹具之上补 Dashboard 维度，返回全部仓库句柄。
func setupDashboardPerfDB(tb testing.TB) (*gorm.DB, *IssueRepository, *DashboardRepository, string) {
	tb.Helper()
	dsn := "file:" + filepath.Join(tb.TempDir(), "bench.db") + benchProductionDSNQuery
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		tb.Fatalf("open bench db: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Project{}, &model.Issue{}, &model.IssueGitHubMeta{}, &model.IssueInternalMeta{}, &model.IssuePullRequest{}); err != nil {
		tb.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&model.User{ID: "bench-user-0001", Username: "bench-user", Email: "bench@example.com", PasswordHash: "x", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		tb.Fatalf("seed user: %v", err)
	}
	projectID := "bench-project-0001"
	if err := db.Create(&model.Project{ID: projectID, UserID: "bench-user-0001", Name: "bench", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		tb.Fatalf("seed project: %v", err)
	}
	closedOnlyID := "bench-project-closed"
	if err := db.Create(&model.Project{ID: closedOnlyID, UserID: "bench-user-0001", Name: "closed-only", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		tb.Fatalf("seed closed-only project: %v", err)
	}
	zeroID := "bench-project-zero"
	if err := db.Create(&model.Project{ID: zeroID, UserID: "bench-user-0001", Name: "zero", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		tb.Fatalf("seed zero project: %v", err)
	}

	benchSeedIssues(tb, db, projectID, 10000)

	// Dashboard 维度：主项目 20% 关闭、全关闭项目 500 条、internal meta
	// workflow 三档 + completed_at 60 天散布（75% 落 30 天窗口）、PR 关联混合。
	today := now.Truncate(24 * time.Hour)
	if err := db.Exec(`UPDATE issues SET state = 'closed', closed_at = ?, updated_at = updated_at WHERE project_id = ? AND sequence_number % 5 = 0`, now, projectID).Error; err != nil {
		tb.Fatalf("close issues: %v", err)
	}
	closedBatch := make([]model.Issue, 0, 500)
	for i := 1; i <= 500; i++ {
		closedBatch = append(closedBatch, model.Issue{
			ID: fmt.Sprintf("bench-closed-%04d", i), ProjectID: closedOnlyID, Source: model.IssueSourceInternal,
			SequenceNumber: i, State: model.IssueStateClosed, Title: fmt.Sprintf("closed issue #%d", i),
			CreatedAt: now, UpdatedAt: now, ClosedAt: &now,
		})
	}
	if err := db.CreateInBatches(closedBatch, 500).Error; err != nil {
		tb.Fatalf("seed closed issues: %v", err)
	}

	metas := make([]model.IssueInternalMeta, 0, 3400)
	for i := 1; i <= 10000; i++ {
		var status model.IssueWorkflowStatus
		switch {
		case i%12 == 0:
			status = model.IssueWorkflowStatusDone
		case i%6 == 0:
			status = model.IssueWorkflowStatusInProgress
		case i%3 == 0:
			status = model.IssueWorkflowStatusTodo
		default:
			continue
		}
		meta := model.IssueInternalMeta{IssueID: fmt.Sprintf("bench-%06d", i), WorkflowStatus: status, CreatedAt: now, UpdatedAt: now}
		if status == model.IssueWorkflowStatusDone {
			completed := today.AddDate(0, 0, -(i % 40))
			meta.CompletedAt = &completed
			started := completed.Add(-48 * time.Hour)
			meta.StartedAt = &started
		}
		metas = append(metas, meta)
	}
	if err := db.CreateInBatches(metas, 500).Error; err != nil {
		tb.Fatalf("seed internal meta: %v", err)
	}

	prs := make([]model.IssuePullRequest, 0, 1000)
	for i := 10; i <= 10000; i += 10 {
		state := model.IssuePullRequestStateMerged
		if i%20 == 0 {
			state = model.IssuePullRequestStateOpen
		}
		prs = append(prs, model.IssuePullRequest{
			ID: fmt.Sprintf("bench-pr-%06d", i), IssueID: fmt.Sprintf("bench-%06d", i), ProjectID: projectID,
			RepoFullName: "bench/repo", Number: i, State: state, SyncedAt: now, CreatedAt: now, UpdatedAt: now,
		})
	}
	if err := db.CreateInBatches(prs, 500).Error; err != nil {
		tb.Fatalf("seed pr links: %v", err)
	}

	ensureBenchProductionShape(tb, db)
	repo := &IssueRepository{db: db}
	dash := &DashboardRepository{db: db}
	return db, repo, dash, projectID
}

// benchScenarioLatency 跑固定迭代次数并报 p50/p95（毫秒）。
func benchScenarioLatency(b *testing.B, name string, iters int, run func()) {
	latencies := make([]float64, 0, iters)
	for i := 0; i < iters; i++ {
		start := time.Now()
		run()
		latencies = append(latencies, float64(time.Since(start).Microseconds())/1000.0)
	}
	sort.Float64s(latencies)
	b.Logf("%-34s p50=%8.2fms p95=%8.2fms", name, percentile(latencies, 0.50), percentile(latencies, 0.95))
}

// BenchmarkListScenariosLatency 列表全场景：无 q 首屏/深页、state 首屏、
// FTS 高命中、短词 LIKE、筛选项下拉。
func BenchmarkListScenariosLatency(b *testing.B) {
	_, repo, _, projectID := setupDashboardPerfDB(b)
	const iters = 40

	benchScenarioLatency(b, "list 无q 首屏(offset=0)", iters, func() {
		if _, _, err := repo.ListFilteredWithTotal(IssueListQuery{ProjectID: projectID}, "updated_desc", 0, 20); err != nil {
			b.Fatalf("list: %v", err)
		}
	})
	benchScenarioLatency(b, "list 无q 深页(offset=2000)", iters, func() {
		if _, _, err := repo.ListFilteredWithTotal(IssueListQuery{ProjectID: projectID}, "updated_desc", 2000, 20); err != nil {
			b.Fatalf("list deep: %v", err)
		}
	})
	benchScenarioLatency(b, "list state=open 首屏", iters, func() {
		if _, _, err := repo.ListFilteredWithTotal(IssueListQuery{ProjectID: projectID, State: "open"}, "updated_desc", 0, 20); err != nil {
			b.Fatalf("list state: %v", err)
		}
	})
	benchScenarioLatency(b, "list q=webhook(FTS 高命中)", iters, func() {
		if _, _, err := repo.ListFilteredWithTotal(IssueListQuery{ProjectID: projectID, Query: "webhook"}, "updated_desc", 0, 20); err != nil {
			b.Fatalf("list fts: %v", err)
		}
	})
	benchScenarioLatency(b, "list q=ab(短词 LIKE)", iters, func() {
		if _, _, err := repo.ListFilteredWithTotal(IssueListQuery{ProjectID: projectID, Query: "ab"}, "updated_desc", 0, 20); err != nil {
			b.Fatalf("list like: %v", err)
		}
	})
	benchScenarioLatency(b, "filter options 筛选下拉", iters, func() {
		if _, err := repo.ListFilterOptionSources(projectID); err != nil {
			b.Fatalf("filter options: %v", err)
		}
	})
}

// BenchmarkDashboardAggregatesLatency Dashboard 全套聚合（改造后 6 条，其中
// GetFlowIssueStats 为 GetWorkflowBuckets+GetBacklogAge 的合并单扫描，后者
// 仍单测在列，一并基准对照合并收益）。
func BenchmarkDashboardAggregatesLatency(b *testing.B) {
	db, _, dash, projectID := setupDashboardPerfDB(b)
	const iters = 40
	userID := "bench-user-0001"

	var userCount int64
	if err := db.Model(&model.Project{}).Where("id = ?", projectID).Count(&userCount).Error; err != nil {
		b.Fatalf("count: %v", err)
	}
	if userCount == 0 {
		b.Fatalf("fixture missing")
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -29)
	end := today.AddDate(0, 0, 1)

	benchScenarioLatency(b, "dash GetOpenIssueCounts", iters, func() {
		if _, err := dash.GetOpenIssueCounts(userID); err != nil {
			b.Fatalf("open counts: %v", err)
		}
	})
	benchScenarioLatency(b, "dash GetFlowIssueStats(合并)", iters, func() {
		if _, err := dash.GetFlowIssueStats(userID, today.AddDate(0, 0, -7), today.AddDate(0, 0, -30)); err != nil {
			b.Fatalf("flow stats: %v", err)
		}
	})
	benchScenarioLatency(b, "dash GetWorkflowBuckets(拆分前)", iters, func() {
		if _, err := dash.legacyWorkflowBuckets(userID); err != nil {
			b.Fatalf("buckets: %v", err)
		}
	})
	benchScenarioLatency(b, "dash GetBacklogAge(拆分前)", iters, func() {
		if _, err := dash.legacyBacklogAge(userID, today.AddDate(0, 0, -7), today.AddDate(0, 0, -30)); err != nil {
			b.Fatalf("backlog: %v", err)
		}
	})
	benchScenarioLatency(b, "dash GetDailyResolvedCounts", iters, func() {
		if _, err := dash.GetDailyResolvedCounts(userID, start, end); err != nil {
			b.Fatalf("resolved: %v", err)
		}
	})
	benchScenarioLatency(b, "dash GetDailyCreatedCounts", iters, func() {
		if _, err := dash.GetDailyCreatedCounts(userID, start, end); err != nil {
			b.Fatalf("created: %v", err)
		}
	})
	benchScenarioLatency(b, "dash GetCycleTimeSamples", iters, func() {
		if _, err := dash.GetCycleTimeSamples(userID, start, end); err != nil {
			b.Fatalf("cycle: %v", err)
		}
	})
	benchScenarioLatency(b, "dash CountUnmergedPRIssues", iters, func() {
		if _, err := dash.CountUnmergedPRIssues(userID); err != nil {
			b.Fatalf("unmerged: %v", err)
		}
	})
}
