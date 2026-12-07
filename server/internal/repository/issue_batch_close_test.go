package repository

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// INT-185/INT-246：BatchCloseInternalTx 只命中 state=open 的内部行（不再要求
// meta.workflow_status=done），按条写入各自的 state_reason，RowsAffected 区分
// 命中与未命中；已非 open 的行（并发方提前关闭）必须留在未命中集合里，行本身
// 不能被二次改写。

func setupBatchCloseInternalTxTestDB(t *testing.T) (*IssueRepository, *gorm.DB, string) {
	t.Helper()

	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Project{}, &model.Issue{}, &model.IssueInternalMeta{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	now := time.Now().UTC()
	userID := uuid.NewString()
	if err := db.Create(&model.User{ID: userID, Username: "u-" + userID, Email: userID + "@x", PasswordHash: "x", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	projectID := uuid.NewString()
	if err := db.Create(&model.Project{ID: projectID, UserID: userID, Name: "p-" + projectID, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return &IssueRepository{db: db}, db, projectID
}

// seedInternalIssue workflow 为 nil 时不建 internal meta 行（meta 行缺失也是
// INT-246 关闭路径的合法输入）。
func seedInternalIssue(t *testing.T, db *gorm.DB, projectID string, seq int, state model.IssueState, workflow *model.IssueWorkflowStatus) model.Issue {
	t.Helper()
	now := time.Now().UTC()
	issue := model.Issue{
		ID:             uuid.NewString(),
		ProjectID:      projectID,
		Source:         model.IssueSourceInternal,
		SequenceNumber: seq,
		State:          state,
		Title:          "issue",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := db.Create(&issue).Error; err != nil {
		t.Fatalf("seed issue %d: %v", seq, err)
	}
	if workflow != nil {
		meta := model.IssueInternalMeta{IssueID: issue.ID, WorkflowStatus: *workflow}
		if err := db.Create(&meta).Error; err != nil {
			t.Fatalf("seed issue %d meta: %v", seq, err)
		}
	}
	return issue
}

func TestIssueRepositoryBatchCloseInternalTx_OnlyHitsOpenRowsWithPerItemReason(t *testing.T) {
	repo, db, projectID := setupBatchCloseInternalTxTestDB(t)
	done := model.IssueWorkflowStatusDone
	inProgress := model.IssueWorkflowStatusInProgress
	open1 := seedInternalIssue(t, db, projectID, 1, model.IssueStateOpen, &done)
	open2 := seedInternalIssue(t, db, projectID, 2, model.IssueStateOpen, &done)
	closedElsewhere := seedInternalIssue(t, db, projectID, 3, model.IssueStateClosed, &done)
	// INT-246：open 即可关——被拖回开发中的行同样命中（不再要求 done）。
	draggedBack := seedInternalIssue(t, db, projectID, 4, model.IssueStateOpen, &inProgress)
	noMeta := seedInternalIssue(t, db, projectID, 5, model.IssueStateOpen, nil)

	closedAt := time.Now().UTC().Truncate(time.Second)
	items := []IssueCloseItem{
		{ID: open1.ID, StateReason: "completed"},
		{ID: open2.ID, StateReason: "not_planned"},
		{ID: closedElsewhere.ID, StateReason: "completed"},
		{ID: draggedBack.ID, StateReason: "not_planned"},
		{ID: noMeta.ID, StateReason: "completed"},
	}
	closedIDs, err := repo.BatchCloseInternalTx(db, items, closedAt)
	if err != nil {
		t.Fatalf("batch close internal tx: %v", err)
	}
	if len(closedIDs) != 4 {
		t.Fatalf("expected 4 closed ids, got %v", closedIDs)
	}
	hit := map[string]bool{}
	for _, id := range closedIDs {
		hit[id] = true
	}
	if !hit[open1.ID] || !hit[open2.ID] || !hit[draggedBack.ID] || !hit[noMeta.ID] {
		t.Fatalf("open rows must be closed, got %v", closedIDs)
	}
	if hit[closedElsewhere.ID] {
		t.Fatalf("non-open row must miss, got %v", closedIDs)
	}

	// state_reason 按条写入。
	wantReason := map[string]string{open1.ID: "completed", open2.ID: "not_planned", draggedBack.ID: "not_planned", noMeta.ID: "completed"}
	for id, reason := range wantReason {
		var got model.Issue
		if err := db.Where("id = ?", id).First(&got).Error; err != nil {
			t.Fatalf("reload %s: %v", id, err)
		}
		if got.State != model.IssueStateClosed || got.StateReason != reason || got.ClosedAt == nil || !got.ClosedAt.Equal(closedAt) {
			t.Fatalf("expected %s closed/%s at %v, got %+v", id, reason, closedAt, got)
		}
	}
	var untouched model.Issue
	if err := db.Where("id = ?", closedElsewhere.ID).First(&untouched).Error; err != nil {
		t.Fatalf("reload closedElsewhere: %v", err)
	}
	if untouched.ClosedAt != nil || untouched.State != model.IssueStateClosed {
		// 该行本来就是 closed：只断言未被二次改写（closed_at 保持空）。
		if untouched.ClosedAt != nil {
			t.Fatalf("non-open row must stay untouched, got %+v", untouched)
		}
	}

	// 全部已 closed：再跑一遍必须全部未命中，且不发成功写入。
	again, err := repo.BatchCloseInternalTx(db, items, closedAt)
	if err != nil {
		t.Fatalf("second batch close: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("expected no hits on already-closed rows, got %v", again)
	}
}

func TestIssueRepositoryBatchCloseInternalTx_EmptyItems(t *testing.T) {
	repo, _, _ := setupBatchCloseInternalTxTestDB(t)
	closedIDs, err := repo.BatchCloseInternalTx(repo.db, nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("empty items: %v", err)
	}
	if len(closedIDs) != 0 {
		t.Fatalf("expected no ids, got %v", closedIDs)
	}
}

// INT-185（复审 R15 Note）：IsOpen 真库回归——守卫 WHERE（issues.state=open）
// 是 GitHub 来源唯一的误关保护，条件日后被改错（写成 closed 或漏 state）时
// 服务层注入假 guard 的用例全绿、线上却表现为「已关行仍被远端重复关」。
// INT-246 起不再要求 workflow_status=done：拖回开发中的行同样守卫通过。
func TestIssueRepositoryIsOpen(t *testing.T) {
	repo, db, projectID := setupBatchCloseInternalTxTestDB(t)
	done := model.IssueWorkflowStatusDone
	inProgress := model.IssueWorkflowStatusInProgress
	openDone := seedInternalIssue(t, db, projectID, 1, model.IssueStateOpen, &done)
	openInProgress := seedInternalIssue(t, db, projectID, 2, model.IssueStateOpen, &inProgress)
	openNoMeta := seedInternalIssue(t, db, projectID, 3, model.IssueStateOpen, nil)
	closedDone := seedInternalIssue(t, db, projectID, 4, model.IssueStateClosed, &done)

	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"open+done", openDone.ID, true},
		{"open+in_progress(仍 open 即可关)", openInProgress.ID, true},
		{"open+无 meta 行", openNoMeta.ID, true},
		{"closed+done", closedDone.ID, false},
		{"missing id", "nonexistent-id", false},
	}
	for _, tc := range cases {
		got, err := repo.IsOpen(context.Background(), tc.id)
		if err != nil {
			t.Fatalf("%s: IsOpen err: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: IsOpen=%v, want %v", tc.name, got, tc.want)
		}
	}
}
