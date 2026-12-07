package repository

// 拆分前的 Flow 两条查询（GetWorkflowBuckets + GetBacklogAge）只作对照存在：
// 一是 GetFlowIssueStats 的等价性 oracle，二是基准里「拆分前」的耗时基线。
// 生产侧已无调用方（服务层只调 GetFlowIssueStats），若留在 dashboard.go 会让
// 同一 Dashboard 口径出现第二份完整 SQL 实现——改口径时容易只改一处而对照实现
// 漂移，且死查询会长期占用生产文件的注意力。因此整段下沉到这里，名字加
// legacy 前缀，与 issue_list_perf_test.go 的「旧形态 oracle」同一处置。

import (
	"fmt"
	"time"
)

// legacyWorkflowBuckets 是拆分前 GetWorkflowBuckets 的结果形状。
type legacyWorkflowBuckets struct {
	TodoCount       int `gorm:"column:todo_count"`
	InProgressCount int `gorm:"column:in_progress_count"`
}

// legacyBacklogAge 是拆分前 GetBacklogAge 的结果形状。
type legacyBacklogAge struct {
	Under7d int `gorm:"column:under_7d"`
	D7To30d int `gorm:"column:d7_to_30d"`
	Over30d int `gorm:"column:over_30d"`
}

// legacyWorkflowBuckets 开启 issue 按 workflow_status 的两档分桶（拆分前实现，
// 逐谓词保持原样）：未设置（meta 缺失/空串）与显式 'todo' 归待办，其余非 done
// 归进行中；分母与 GetOpenIssueCounts 同走 WorkflowOpenNotDone。issues 用内连接
// （谓词含 i.state），meta 保持 LEFT——缺失即待办桶，不能丢行。
func (r *DashboardRepository) legacyWorkflowBuckets(userID string) (legacyWorkflowBuckets, error) {
	var buckets legacyWorkflowBuckets
	todoBucketSQL, todoBucketArgs := WorkflowTodoBucket("m")
	inProgressSQL, inProgressArgs := WorkflowInProgressBucket("m")
	openNotDoneSQL, openNotDoneArgs := WorkflowOpenNotDone("i", "m")
	err := r.db.
		Table("projects AS p").
		Select(fmt.Sprintf(`
			COALESCE(SUM(CASE WHEN %s THEN 1 ELSE 0 END), 0) AS todo_count,
			COALESCE(SUM(CASE WHEN %s THEN 1 ELSE 0 END), 0) AS in_progress_count
		`, todoBucketSQL, inProgressSQL), append(todoBucketArgs, inProgressArgs...)...).
		Joins("JOIN issues i ON i.project_id = p.id").
		Joins("LEFT JOIN issue_internal_meta m ON m.issue_id = i.id").
		Where("p.user_id = ?", userID).
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Where(openNotDoneSQL, openNotDoneArgs...).
		Scan(&buckets).Error
	return buckets, err
}

// legacyBacklogAge 积压年龄三档（拆分前实现，逐谓词保持原样）：范围与待办分桶
// 同口径，恒等式三档之和 == todo+in_progress == Σopen_issue_count。
func (r *DashboardRepository) legacyBacklogAge(userID string, under7, under30 time.Time) (legacyBacklogAge, error) {
	var age legacyBacklogAge
	openNotDoneSQL, openNotDoneArgs := WorkflowOpenNotDone("i", "m")
	err := r.db.
		Table("projects AS p").
		Select(`
			COALESCE(SUM(CASE WHEN i.created_at >= ? THEN 1 ELSE 0 END), 0) AS under_7d,
			COALESCE(SUM(CASE WHEN i.created_at >= ? AND i.created_at < ? THEN 1 ELSE 0 END), 0) AS d7_to_30d,
			COALESCE(SUM(CASE WHEN i.created_at < ? THEN 1 ELSE 0 END), 0) AS over_30d
		`, under7, under30, under7, under30).
		Joins("JOIN issues i ON i.project_id = p.id").
		Joins("LEFT JOIN issue_internal_meta m ON m.issue_id = i.id").
		Where("p.user_id = ?", userID).
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Where(openNotDoneSQL, openNotDoneArgs...).
		Scan(&age).Error
	return age, err
}
