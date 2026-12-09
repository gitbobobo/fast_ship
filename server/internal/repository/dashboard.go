package repository

import (
	"fmt"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"gorm.io/gorm"
)

type DashboardRepository struct {
	db *gorm.DB
}

type DashboardProjectOpenIssueCount struct {
	ProjectID      string `gorm:"column:project_id"`
	ProjectName    string `gorm:"column:project_name"`
	OpenIssueCount int    `gorm:"column:open_issue_count"`
}

type DashboardDailyResolvedCount struct {
	Date          string `gorm:"column:date"`
	ResolvedCount int    `gorm:"column:resolved_count"`
}

func NewDashboardRepository(db *gorm.DB) *DashboardRepository {
	return &DashboardRepository{db: db}
}

func (r *DashboardRepository) GetOpenIssueCounts(userID string) ([]DashboardProjectOpenIssueCount, error) {
	var rows []DashboardProjectOpenIssueCount
	// 分母口径唯一出处见 workflow_census.go（INT-239）：开启且未完成。
	// state=open 下推进 JOIN ON：先按 state 过滤再联 meta，关闭 issue
	// 不再逐行联 meta 点查；零 issue 与只有关闭 issue 的项目仍靠 LEFT JOIN 保行，
	// 计数 0 不丢行。CASE 里的未完成判定取 WorkflowNotDone（WorkflowOpenNotDone
	// 的第二半，两处同步），i.id IS NOT NULL 兼当「行在 JOIN 后存活」的守卫。
	notDoneSQL, notDoneArgs := WorkflowNotDone("m")
	err := r.db.
		Table("projects AS p").
		Select(fmt.Sprintf(`
			p.id AS project_id,
			p.name AS project_name,
			COALESCE(SUM(CASE
				WHEN i.id IS NOT NULL
				 AND %s
				THEN 1
				ELSE 0
			END), 0) AS open_issue_count
		`, notDoneSQL), notDoneArgs...).
		Joins("LEFT JOIN issues i ON i.project_id = p.id AND i.state = ?", model.IssueStateOpen).
		Joins("LEFT JOIN issue_internal_meta m ON m.issue_id = i.id").
		Where("p.user_id = ?", userID).
		// 搁置中的项目不进概览（INT-165）：整行消失，而不是计数归零。
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Group("p.id, p.name, p.created_at").
		Order("open_issue_count DESC, p.created_at DESC").
		Scan(&rows).Error
	return rows, err
}

func (r *DashboardRepository) GetDailyResolvedCounts(
	userID string,
	startInclusive time.Time,
	endExclusive time.Time,
) ([]DashboardDailyResolvedCount, error) {
	var rows []DashboardDailyResolvedCount
	// 扫描方向从 meta 出发并用 CROSS JOIN 锁定：resolved 窗口只有 30
	// 天，idx_issue_internal_meta_completed 部分索引按 completed_at 范围扫描只
	// 触窗口内的完成行，再回主键联 issues/projects 做 user 过滤；从项目出发则
	// 要扫用户全部 issue 并逐行点查 meta，与窗口大小脱钩。
	err := r.db.
		Table("issue_internal_meta AS m").
		Select("DATE(m.completed_at) AS date, COUNT(*) AS resolved_count").
		Joins("CROSS JOIN issues i ON i.id = m.issue_id").
		Joins("CROSS JOIN projects p ON p.id = i.project_id").
		Where("p.user_id = ?", userID).
		// 搁置中的项目不进每日完成趋势（INT-165）；看历史仍以项目列表页为准。
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Where("m.completed_at IS NOT NULL").
		Where("m.completed_at >= ? AND m.completed_at < ?", startInclusive, endExclusive).
		Group("DATE(m.completed_at)").
		Order("DATE(m.completed_at) ASC").
		Scan(&rows).Error
	return rows, err
}

// DashboardDailyCreatedCount 一天的新建 issue 数。
type DashboardDailyCreatedCount struct {
	Date         string `gorm:"column:date"`
	CreatedCount int    `gorm:"column:created_count"`
}

// GetDailyCreatedCounts 与 GetDailyResolvedCounts 同一 UTC 窗口（同一
// startInclusive/endExclusive 参数）。只统计 source='internal'：GitHub 同步
// issue 关闭时不写 completed_at，混算会把积压趋势系统性画成增长（INT-235
// 裁决）。连接从 projects(user_id 索引) 出发，CROSS JOIN 锁定扫描方向
// （同 GetFlowIssueStats 的理由），不随规划器翻面。
func (r *DashboardRepository) GetDailyCreatedCounts(
	userID string,
	startInclusive time.Time,
	endExclusive time.Time,
) ([]DashboardDailyCreatedCount, error) {
	var rows []DashboardDailyCreatedCount
	err := r.db.
		Table("projects AS p").
		Select("DATE(i.created_at) AS date, COUNT(*) AS created_count").
		Joins("CROSS JOIN issues i ON i.project_id = p.id").
		Where("p.user_id = ?", userID).
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Where("i.source = ?", model.IssueSourceInternal).
		Where("i.created_at >= ? AND i.created_at < ?", startInclusive, endExclusive).
		Group("DATE(i.created_at)").
		Order("DATE(i.created_at) ASC").
		Scan(&rows).Error
	return rows, err
}

// DashboardCycleTimeSample 一条周期样本（started→completed）。
type DashboardCycleTimeSample struct {
	ProjectID   string    `gorm:"column:project_id"`
	ProjectName string    `gorm:"column:project_name"`
	StartedAt   time.Time `gorm:"column:started_at"`
	CompletedAt time.Time `gorm:"column:completed_at"`
}

// GetCycleTimeSamples 近 30 天 resolved 窗口内 completed 且有 started_at 的
// issue 样本（零时长行由服务层剔除，中位数也在服务层 Go 内算）。扫描方向与
// GetDailyResolvedCounts 同向：从 meta 的 completed_at 部分索引发
// 车，CROSS JOIN 锁定，只触窗口内完成行。
func (r *DashboardRepository) GetCycleTimeSamples(
	userID string,
	startInclusive time.Time,
	endExclusive time.Time,
) ([]DashboardCycleTimeSample, error) {
	var rows []DashboardCycleTimeSample
	err := r.db.
		Table("issue_internal_meta AS m").
		Select("p.id AS project_id, p.name AS project_name, m.started_at, m.completed_at").
		Joins("CROSS JOIN issues i ON i.id = m.issue_id").
		Joins("CROSS JOIN projects p ON p.id = i.project_id").
		Where("p.user_id = ?", userID).
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Where("m.completed_at >= ? AND m.completed_at < ?", startInclusive, endExclusive).
		Where("m.started_at IS NOT NULL").
		Scan(&rows).Error
	return rows, err
}

// DashboardFlowIssueStats 是 Flow 区块的合并扫描结果（拆分前的
// GetWorkflowBuckets + GetBacklogAge 两条查询合并为一次扫描）：两桶计数与三档
// 积压年龄一次算出。对照实现与基准基线在 dashboard_flow_legacy_test.go。
type DashboardFlowIssueStats struct {
	TodoCount       int `gorm:"column:todo_count"`
	InProgressCount int `gorm:"column:in_progress_count"`
	Under7d         int `gorm:"column:under_7d"`
	D7To30d         int `gorm:"column:d7_to_30d"`
	Over30d         int `gorm:"column:over_30d"`
}

// GetFlowIssueStats 流转效率块的合并扫描：待办/进行中分桶与积压
// 年龄三档同属 Flow 区块（服务层任一失败整块降级），扫描完全相同（projects →
// issues LEFT JOIN issue_internal_meta，同带 user_id + 搁置排除 +
// WorkflowOpenNotDone 分母），拆分实现要扫两遍；这里一次扫描同时算五个聚合，
// 口径逐谓词不变。恒等式不变：todo+in_progress == 三档之和 == Σopen_issue_count
// （测试锁定，见 dashboard_perf_test.go）。
// issues 用 CROSS JOIN 锁定从项目出发的扫描方向（SQLite 语义：CROSS JOIN 即
// INNER JOIN 且禁止规划器重排——无 ANALYZE 时内连接可能被翻到 issues 全局
// 驱动，扫描量随全体用户膨胀；行集与 JOIN 完全一致）；meta 保持 LEFT，缺行
// 归待办桶。分档边界由服务层 Go 算好 time 参数传入：时间是文本存储，比较走
// 字符串序，不用 julianday。
func (r *DashboardRepository) GetFlowIssueStats(userID string, under7, under30 time.Time) (DashboardFlowIssueStats, error) {
	var stats DashboardFlowIssueStats
	todoBucketSQL, todoBucketArgs := WorkflowTodoBucket("m")
	inProgressSQL, inProgressArgs := WorkflowInProgressBucket("m")
	openNotDoneSQL, openNotDoneArgs := WorkflowOpenNotDone("i", "m")
	err := r.db.
		Table("projects AS p").
		Select(fmt.Sprintf(`
			COALESCE(SUM(CASE WHEN %s THEN 1 ELSE 0 END), 0) AS todo_count,
			COALESCE(SUM(CASE WHEN %s THEN 1 ELSE 0 END), 0) AS in_progress_count,
			COALESCE(SUM(CASE WHEN i.created_at >= ? THEN 1 ELSE 0 END), 0) AS under_7d,
			COALESCE(SUM(CASE WHEN i.created_at >= ? AND i.created_at < ? THEN 1 ELSE 0 END), 0) AS d7_to_30d,
			COALESCE(SUM(CASE WHEN i.created_at < ? THEN 1 ELSE 0 END), 0) AS over_30d
		`, todoBucketSQL, inProgressSQL),
			append(todoBucketArgs, append(inProgressArgs, []any{under7, under30, under7, under30}...)...)...).
		Joins("CROSS JOIN issues i ON i.project_id = p.id").
		Joins("LEFT JOIN issue_internal_meta m ON m.issue_id = i.id").
		Where("p.user_id = ?", userID).
		// 搁置中的项目不进概览（INT-165），与 GetOpenIssueCounts 同排除。
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Where(openNotDoneSQL, openNotDoneArgs...).
		Scan(&stats).Error
	return stats, err
}
