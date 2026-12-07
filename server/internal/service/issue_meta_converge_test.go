package service

import (
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
)

// INT-247 列收敛回归：UpdateInternalMeta 与 ReplaceChecklist 各自只写自己的
// 列，不互相覆盖。机制证明用「手工脏值 + 收敛 upsert」的确定性断言：直接调
// 仓库的收敛 upsert，读回验证未列入 DoUpdates 的列不被改动（脏值写不进库）。
// MaxOpenConns(1) 下无法在测试里开两条并发事务做真交错，顺序用例只保证常规
// 路径不互相清空，并发/交错场景由 ConvergentUpsertsIgnoreForeignColumns 的
// 脏值直证覆盖。

// seedChecklist 用 ReplaceChecklist 写入指定清单（返回响应供断言）。
func seedChecklist(t *testing.T, svc *testServices, issueID, userID string, items []IssueChecklistItemInput) *IssueInternalMetaResponse {
	t.Helper()
	meta, err := svc.issueService.ReplaceChecklist(issueID, userID, ReplaceIssueChecklistRequest{Items: items}, "test")
	if err != nil {
		t.Fatalf("replace checklist: %v", err)
	}
	return meta
}

// 顺序写入：checklist → workflow → checklist → workflow，写入后两组列共存；
// 并发/交错场景由 ConvergentUpsertsIgnoreForeignColumns 的脏值直证覆盖
// （顺序用例在修复前的旧实现上也能通过，不作为交错证明）。
func TestIssueInternalMetaSequentialWritesKeepBothColumns(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	issue := createTestIssue(t, svc.db, project.ID)

	// 第一轮：清单 2 项 1 完成（50%）→ 推进 in_progress。
	seedChecklist(t, svc, issue.ID, user.ID, []IssueChecklistItemInput{
		{Title: "定位问题", IsCompleted: api.Ptr(true)},
		{Title: "修复问题", IsCompleted: api.Ptr(false)},
	})
	if _, err := svc.issueService.UpdateInternalMeta(issue.ID, user.ID, model.IssueWorkflowStatusInProgress, "test"); err != nil {
		t.Fatalf("update internal meta: %v", err)
	}

	// 第二轮：清单改 3 项 2 完成（67%）→ 回退 todo。两轮交错后读回。
	seedChecklist(t, svc, issue.ID, user.ID, []IssueChecklistItemInput{
		{Title: "定位问题", IsCompleted: api.Ptr(true)},
		{Title: "修复问题", IsCompleted: api.Ptr(true)},
		{Title: "回归验证", IsCompleted: api.Ptr(false)},
	})
	if _, err := svc.issueService.UpdateInternalMeta(issue.ID, user.ID, model.IssueWorkflowStatusTodo, "test"); err != nil {
		t.Fatalf("update internal meta: %v", err)
	}

	meta, err := svc.internalMetaRepo.Get(issue.ID)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	if meta.WorkflowStatus != model.IssueWorkflowStatusTodo {
		t.Fatalf("workflow 列应保留最后一次写入的 todo，得到 %q", meta.WorkflowStatus)
	}
	if meta.ChecklistTotal != 3 || meta.ChecklistDone != 2 || meta.ProgressPercent == nil || *meta.ProgressPercent != 67 {
		t.Fatalf("checklist 列应保留最后一次 ReplaceChecklist 的进度，得到 total=%d done=%d progress=%v",
			meta.ChecklistTotal, meta.ChecklistDone, meta.ProgressPercent)
	}
	if meta.ChecklistUpdatedAt == nil {
		t.Fatalf("checklist_updated_at 不应被 workflow 写清空")
	}
}

// 列收敛的直接证明：把 meta 结构体里对方的字段手工设为脏值后调各收敛 upsert，
// 读回库内对应列仍是旧值——DoUpdates 白名单之外的字段写不进库。
func TestIssueInternalMetaConvergentUpsertsIgnoreForeignColumns(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	issue := createTestIssue(t, svc.db, project.ID)

	// 种子行：清单 2 项 1 完成（50%）+ workflow in_progress。
	seedChecklist(t, svc, issue.ID, user.ID, []IssueChecklistItemInput{
		{Title: "定位问题", IsCompleted: api.Ptr(true)},
		{Title: "修复问题", IsCompleted: api.Ptr(false)},
	})
	if _, err := svc.issueService.UpdateInternalMeta(issue.ID, user.ID, model.IssueWorkflowStatusInProgress, "test"); err != nil {
		t.Fatalf("update internal meta: %v", err)
	}
	seeded, err := svc.internalMetaRepo.Get(issue.ID)
	if err != nil {
		t.Fatalf("load seeded meta: %v", err)
	}

	// UpsertWorkflowTx：带脏 checklist/标签值也不该写进库。
	dirtyDone := time.Now().UTC()
	workflow := *seeded
	workflow.WorkflowStatus = model.IssueWorkflowStatusDone
	workflow.CompletedAt = &dirtyDone
	workflow.UpdatedByUserID = user.ID
	workflow.UpdatedAt = dirtyDone
	workflow.ProgressPercent = intPtr(999)
	workflow.ChecklistTotal = 999
	workflow.ChecklistDone = 999
	workflow.ChecklistUpdatedAt = &dirtyDone
	workflow.LabelsJSON = `["dirty-label"]`
	if err := svc.internalMetaRepo.UpsertWorkflowTx(svc.db, &workflow); err != nil {
		t.Fatalf("upsert workflow: %v", err)
	}
	got, err := svc.internalMetaRepo.Get(issue.ID)
	if err != nil {
		t.Fatalf("reload meta: %v", err)
	}
	if got.WorkflowStatus != model.IssueWorkflowStatusDone || got.CompletedAt == nil {
		t.Fatalf("workflow 列应被更新，得到 status=%q completed_at=%v", got.WorkflowStatus, got.CompletedAt)
	}
	if got.ChecklistTotal != 2 || got.ChecklistDone != 1 || got.ProgressPercent == nil || *got.ProgressPercent != 50 {
		t.Fatalf("UpsertWorkflowTx 不应写 checklist 列，得到 total=%d done=%d progress=%v",
			got.ChecklistTotal, got.ChecklistDone, got.ProgressPercent)
	}
	if got.ChecklistUpdatedAt == nil || !got.ChecklistUpdatedAt.Equal(*seeded.ChecklistUpdatedAt) {
		t.Fatalf("UpsertWorkflowTx 不应改 checklist_updated_at，得到 %v（种子 %v）", got.ChecklistUpdatedAt, seeded.ChecklistUpdatedAt)
	}
	if got.LabelsJSON != seeded.LabelsJSON {
		t.Fatalf("UpsertWorkflowTx 不应改 labels_json，得到 %q（种子 %q）", got.LabelsJSON, seeded.LabelsJSON)
	}

	// UpsertChecklistTx：带脏 workflow 值也不该写进库。
	dirtyNow := time.Now().UTC()
	checklist := *got
	checklist.ProgressPercent = intPtr(100)
	checklist.ChecklistTotal = 4
	checklist.ChecklistDone = 4
	checklist.ChecklistUpdatedAt = &dirtyNow
	checklist.UpdatedByUserID = user.ID
	checklist.UpdatedAt = dirtyNow
	checklist.WorkflowStatus = model.IssueWorkflowStatusTodo
	checklist.StartedAt = nil
	checklist.CompletedAt = nil
	checklist.LabelsJSON = `["dirty-label-2"]`
	if err := svc.internalMetaRepo.UpsertChecklistTx(svc.db, &checklist); err != nil {
		t.Fatalf("upsert checklist: %v", err)
	}
	got, err = svc.internalMetaRepo.Get(issue.ID)
	if err != nil {
		t.Fatalf("reload meta: %v", err)
	}
	if got.ChecklistTotal != 4 || got.ChecklistDone != 4 || got.ProgressPercent == nil || *got.ProgressPercent != 100 {
		t.Fatalf("checklist 列应被更新，得到 total=%d done=%d progress=%v",
			got.ChecklistTotal, got.ChecklistDone, got.ProgressPercent)
	}
	if got.WorkflowStatus != model.IssueWorkflowStatusDone || got.CompletedAt == nil || got.StartedAt == nil {
		t.Fatalf("UpsertChecklistTx 不应改 workflow 列，得到 status=%q started_at=%v completed_at=%v",
			got.WorkflowStatus, got.StartedAt, got.CompletedAt)
	}
	if got.LabelsJSON != seeded.LabelsJSON {
		t.Fatalf("UpsertChecklistTx 不应改 labels_json，得到 %q（种子 %q）", got.LabelsJSON, seeded.LabelsJSON)
	}

	// UpsertLabelsTx：带脏 workflow/checklist 值也不该写进库。
	labelsNow := time.Now().UTC()
	labels := *got
	labels.LabelsJSON = `["bug","review"]`
	labels.UpdatedByUserID = user.ID
	labels.UpdatedAt = labelsNow
	labels.WorkflowStatus = model.IssueWorkflowStatusTodo
	labels.StartedAt = nil
	labels.CompletedAt = nil
	labels.ProgressPercent = intPtr(0)
	labels.ChecklistTotal = 0
	labels.ChecklistDone = 0
	labels.ChecklistUpdatedAt = nil
	if err := svc.internalMetaRepo.UpsertLabelsTx(svc.db, &labels); err != nil {
		t.Fatalf("upsert labels: %v", err)
	}
	got, err = svc.internalMetaRepo.Get(issue.ID)
	if err != nil {
		t.Fatalf("reload meta: %v", err)
	}
	if got.LabelsJSON != `["bug","review"]` {
		t.Fatalf("labels_json 应被更新，得到 %q", got.LabelsJSON)
	}
	if got.WorkflowStatus != model.IssueWorkflowStatusDone || got.CompletedAt == nil || got.StartedAt == nil {
		t.Fatalf("UpsertLabelsTx 不应改 workflow 列，得到 status=%q started_at=%v completed_at=%v",
			got.WorkflowStatus, got.StartedAt, got.CompletedAt)
	}
	if got.ChecklistTotal != 4 || got.ChecklistDone != 4 || got.ProgressPercent == nil || *got.ProgressPercent != 100 {
		t.Fatalf("UpsertLabelsTx 不应改 checklist 列，得到 total=%d done=%d progress=%v",
			got.ChecklistTotal, got.ChecklistDone, got.ProgressPercent)
	}
	if got.ChecklistUpdatedAt == nil {
		t.Fatalf("UpsertLabelsTx 不应清空 checklist_updated_at")
	}
}
