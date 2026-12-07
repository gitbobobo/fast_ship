package repository

// 排序派生列 sort_number 的触发器维护、幂等回填与定义收敛测试。
// sort_number 必须与旧跨表排序表达式逐位等价（CASE WHEN source='github' AND
// gh.number IS NOT NULL THEN gh.number ELSE sequence_number END），否则列表
// 排序语义漂移；这里逐条写路径锁定等价性。

import (
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func setupSortNumberTestDB(t *testing.T) (*gorm.DB, string, string) {
	t.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Project{}, &model.Issue{}, &model.IssueGitHubMeta{}, &model.IssueInternalMeta{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure issue sort number: %v", err)
	}
	// Upsert 冲突目标（生产由 createBootIndexes 建，这里单测路径手工补齐）。
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_github_meta_project_github_issue ON issue_github_meta(project_id, github_issue_id)").Error; err != nil {
		t.Fatalf("create upsert unique index: %v", err)
	}
	now := time.Now().UTC()
	userID := uuid.NewString()
	if err := db.Create(&model.User{ID: userID, Username: "u", Email: "u@x", PasswordHash: "x", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	projectID := uuid.NewString()
	if err := db.Create(&model.Project{ID: projectID, UserID: userID, Name: "p", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return db, userID, projectID
}

func sortNumberTestIssue(t *testing.T, db *gorm.DB, projectID string, seq int, source model.IssueSource) *model.Issue {
	t.Helper()
	issue := &model.Issue{
		ID:             uuid.NewString(),
		ProjectID:      projectID,
		Source:         source,
		SequenceNumber: seq,
		State:          model.IssueStateOpen,
		Title:          fmt.Sprintf("issue #%d", seq),
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
		SortNumber:     987654321, // 只读字段：即使带了脏值，Create 也不得写库
	}
	if err := db.Create(issue).Error; err != nil {
		t.Fatalf("create issue: %v", err)
	}
	return issue
}

func mustSortNumber(t *testing.T, db *gorm.DB, id string) int {
	t.Helper()
	var got int
	if err := db.Raw(`SELECT sort_number FROM issues WHERE id = ?`, id).Scan(&got).Error; err != nil {
		t.Fatalf("read sort_number: %v", err)
	}
	return got
}

// 旧跨表表达式的 Go 参考：等价性测试的期望值统一从这里算。
func legacySortNumber(source model.IssueSource, ghNumber *int, seq int) int {
	if source == model.IssueSourceGitHub && ghNumber != nil {
		return *ghNumber
	}
	return seq
}

// TestIssueSortNumber_InsertAndMetaLifecycle 锁全部写路径上的等价性：
// issues INSERT（含只读字段防脏写）、meta 增/改号/重绑/删、source 与
// sequence_number 变更、internal issue 对 meta 免疫、触发器回写不碰
// updated_at。
func TestIssueSortNumber_InsertAndMetaLifecycle(t *testing.T) {
	db, _, projectID := setupSortNumberTestDB(t)

	// internal issue：派生值 = sequence_number。
	internal := sortNumberTestIssue(t, db, projectID, 1, model.IssueSourceInternal)
	if got := mustSortNumber(t, db, internal.ID); got != legacySortNumber(model.IssueSourceInternal, nil, 1) {
		t.Fatalf("internal sort_number=%d, want %d", got, 1)
	}

	// github issue 无 meta：派生值 = sequence_number（与旧 CASE 的 ELSE 分支一致）。
	ghNoMeta := sortNumberTestIssue(t, db, projectID, 2, model.IssueSourceGitHub)
	if got := mustSortNumber(t, db, ghNoMeta.ID); got != 2 {
		t.Fatalf("github-no-meta sort_number=%d, want 2", got)
	}

	// github issue 挂 meta：派生值 = gh.number（可与项目内序号不相等）。
	gh := sortNumberTestIssue(t, db, projectID, 3, model.IssueSourceGitHub)
	if err := db.Create(&model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 1001, Number: 777, SyncedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("create meta: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != legacySortNumber(model.IssueSourceGitHub, ptrInt(777), 3) {
		t.Fatalf("github sort_number=%d, want 777", got)
	}
	updatedAtBefore := gh.UpdatedAt

	// number 回写（Upsert 冲突路径 UPDATE OF number）：派生值跟随。
	metaRepo := NewIssueGitHubMetaRepository(db)
	updated := &model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 1001, Number: 888, SyncedAt: time.Now().UTC()}
	if err := metaRepo.UpsertTx(db, updated); err != nil {
		t.Fatalf("upsert meta: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 888 {
		t.Fatalf("after number rewrite sort_number=%d, want 888", got)
	}

	// number=0：旧 CASE 中 0 IS NOT NULL 为真 → 0；派生列必须同样落 0 而不是
	// 回落 sequence_number。
	if err := metaRepo.UpsertTx(db, &model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 1001, Number: 0, SyncedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("upsert meta zero: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 0 {
		t.Fatalf("number=0 sort_number=%d, want 0", got)
	}
	if err := metaRepo.UpsertTx(db, &model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 1001, Number: 999, SyncedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("upsert meta restore: %v", err)
	}

	// 触发器回写不得改 updated_at（写派生列不是业务更新）。
	var updatedAtAfter time.Time
	if err := db.Raw(`SELECT updated_at FROM issues WHERE id = ?`, gh.ID).Scan(&updatedAtAfter).Error; err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	if !updatedAtAfter.Equal(updatedAtBefore) {
		t.Fatalf("触发器回写改了 updated_at：%v -> %v", updatedAtBefore, updatedAtAfter)
	}

	// issue_id 重绑（Upsert 冲突路径 UPDATE OF issue_id）：旧 issue 失去 number
	// 回落序号，新 issue 获得之。
	other := sortNumberTestIssue(t, db, projectID, 4, model.IssueSourceGitHub)
	if err := metaRepo.UpsertTx(db, &model.IssueGitHubMeta{IssueID: other.ID, ProjectID: projectID, GitHubIssueID: 1001, Number: 999, SyncedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("rebind meta: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 3 {
		t.Fatalf("rebind-away sort_number=%d, want 3（回落后序号）", got)
	}
	if got := mustSortNumber(t, db, other.ID); got != 999 {
		t.Fatalf("rebind-to sort_number=%d, want 999", got)
	}

	// meta 行删除：回落 sequence_number。
	if err := db.Where("issue_id = ?", other.ID).Delete(&model.IssueGitHubMeta{}).Error; err != nil {
		t.Fatalf("delete meta: %v", err)
	}
	if got := mustSortNumber(t, db, other.ID); got != 4 {
		t.Fatalf("after meta delete sort_number=%d, want 4", got)
	}

	// source 变更：github→internal 派生值回落序号（meta 残留也不读它）。
	if err := db.Model(&model.Issue{}).Where("id = ?", gh.ID).Update("source", model.IssueSourceInternal).Error; err != nil {
		t.Fatalf("update source: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 3 {
		t.Fatalf("source flipped sort_number=%d, want 3", got)
	}

	// sequence_number 变更：internal issue 派生值跟随。
	if err := db.Model(&model.Issue{}).Where("id = ?", internal.ID).Update("sequence_number", 42).Error; err != nil {
		t.Fatalf("update sequence_number: %v", err)
	}
	if got := mustSortNumber(t, db, internal.ID); got != 42 {
		t.Fatalf("seq changed sort_number=%d, want 42", got)
	}

	// internal issue 上的残留 meta 行不参与派生（旧 CASE 的 ELSE 分支语义）。
	if err := db.Create(&model.IssueGitHubMeta{IssueID: internal.ID, ProjectID: projectID, GitHubIssueID: 2002, Number: 555, SyncedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("create stray meta: %v", err)
	}
	if got := mustSortNumber(t, db, internal.ID); got != 42 {
		t.Fatalf("internal with stray meta sort_number=%d, want 42", got)
	}

	// source 反向变更：internal→github 且已有 meta，派生值立即切换为 meta.number。
	if err := db.Model(&model.Issue{}).Where("id = ?", internal.ID).Update("source", model.IssueSourceGitHub).Error; err != nil {
		t.Fatalf("flip source to github: %v", err)
	}
	if got := mustSortNumber(t, db, internal.ID); got != 555 {
		t.Fatalf("internal->github with existing meta sort_number=%d, want 555", got)
	}

	// 过期内存结构 Save（列表投影不含 sort_number）：只读字段不得把脏值写回。
	stale := &model.Issue{ID: gh.ID, ProjectID: projectID, Source: model.IssueSourceInternal, SequenceNumber: 3, Title: "retitled", UpdatedAt: time.Now().UTC()}
	if err := db.Save(stale).Error; err != nil {
		t.Fatalf("save stale: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 3 {
		t.Fatalf("stale save sort_number=%d, want 3（只读字段防脏写）", got)
	}

	// issue 删除（外键 CASCADE 连带 meta）：先确认删除前确有 meta，再删父行验证级联清空。
	if err := db.Create(&model.IssueGitHubMeta{IssueID: other.ID, ProjectID: projectID, GitHubIssueID: 2099, Number: 666, SyncedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("attach meta before cascade delete: %v", err)
	}
	var cnt int64
	if err := db.Model(&model.IssueGitHubMeta{}).Where("issue_id = ?", other.ID).Count(&cnt).Error; err != nil || cnt != 1 {
		t.Fatalf("pre-cascade meta cnt=%d err=%v, want 1", cnt, err)
	}
	if err := db.Delete(other).Error; err != nil {
		t.Fatalf("delete issue: %v", err)
	}
	if err := db.Model(&model.IssueGitHubMeta{}).Where("issue_id = ?", other.ID).Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("cascade meta residue cnt=%d err=%v", cnt, err)
	}
}

// TestIssueSortNumber_TableRebuildRecovery 锁定跨表触发器在整表重建迁移下的
// 卸载与恢复路径：已装 5 条触发器后先 DropIssueSortNumberTriggers，再对
// issues 与 issue_github_meta 分别执行 DROP+RENAME 整表重建（复刻 GORM
// AutoMigrate/外键修复重建动作），最后 EnsureIssueSortNumberSchema 恢复触发器与数据。
func TestIssueSortNumber_TableRebuildRecovery(t *testing.T) {
	db, _, projectID := setupSortNumberTestDB(t)
	gh := sortNumberTestIssue(t, db, projectID, 1, model.IssueSourceGitHub)
	if err := db.Create(&model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 5005, Number: 808, SyncedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("create meta: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 808 {
		t.Fatalf("before rebuild sort_number=%d, want 808", got)
	}

	if err := DropIssueSortNumberTriggers(db); err != nil {
		t.Fatalf("drop triggers before rebuild: %v", err)
	}

	// 模拟整表重建 issue_github_meta（DROP 原表 + RENAME 临时表）：若跨表触发器未卸载，
	// SQLite 在 RENAME 时会因 issues 上的触发器引用 issue_github_meta 而报错。
	if err := db.Exec(`CREATE TABLE issue_github_meta_tmp AS SELECT * FROM issue_github_meta`).Error; err != nil {
		t.Fatalf("create meta tmp: %v", err)
	}
	if err := db.Exec(`DROP TABLE issue_github_meta`).Error; err != nil {
		t.Fatalf("drop meta: %v", err)
	}
	if err := db.Exec(`ALTER TABLE issue_github_meta_tmp RENAME TO issue_github_meta`).Error; err != nil {
		t.Fatalf("rename meta tmp: %v", err)
	}

	// 重装触发器并回填后，存量与新写入均恢复正常。
	if err := EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure after rebuild: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 808 {
		t.Fatalf("after rebuild sort_number=%d, want 808", got)
	}
	if err := db.Exec(`UPDATE issue_github_meta SET number = 909 WHERE issue_id = ?`, gh.ID).Error; err != nil {
		t.Fatalf("update meta after rebuild: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 909 {
		t.Fatalf("after post-rebuild update sort_number=%d, want 909", got)
	}
}

// TestIssueSortNumber_IgnoreDupUpsertRebind 不冲突的纯 INSERT 路径（新 meta 行）
// 也要触发；用 clause.OnConflict DoNothing 形态覆盖 Insert 触发器的独立行为。
func TestIssueSortNumber_IgnoreDupUpsertRebind(t *testing.T) {
	db, _, projectID := setupSortNumberTestDB(t)
	gh := sortNumberTestIssue(t, db, projectID, 1, model.IssueSourceGitHub)
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 3003, Number: 123, SyncedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("insert meta: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 123 {
		t.Fatalf("sort_number=%d, want 123", got)
	}
}

// TestIssueSortNumber_IdempotentBackfill 手工破坏派生值后重跑 ensure：全部收敛
// 回等价值；连续重跑无副作用（幂等）。
func TestIssueSortNumber_IdempotentBackfill(t *testing.T) {
	db, _, projectID := setupSortNumberTestDB(t)
	gh := sortNumberTestIssue(t, db, projectID, 1, model.IssueSourceGitHub)
	internal := sortNumberTestIssue(t, db, projectID, 2, model.IssueSourceInternal)
	if err := db.Create(&model.IssueGitHubMeta{IssueID: gh.ID, ProjectID: projectID, GitHubIssueID: 4004, Number: 321, SyncedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("create meta: %v", err)
	}

	// 破坏：全表置脏。
	if err := db.Exec(`UPDATE issues SET sort_number = -1`).Error; err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if err := EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure after corrupt: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 321 {
		t.Fatalf("gh sort_number=%d, want 321", got)
	}
	if got := mustSortNumber(t, db, internal.ID); got != 2 {
		t.Fatalf("internal sort_number=%d, want 2", got)
	}

	// 幂等：再跑一次，值不变。
	if err := EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure twice: %v", err)
	}
	if got := mustSortNumber(t, db, gh.ID); got != 321 {
		t.Fatalf("after second ensure gh sort_number=%d, want 321", got)
	}
}

// TestIssueSortNumber_DefinitionConvergence 触发器定义按原文比对收敛：库存定义
// 与代码期望不一致（人工改过/历史版本）时，重跑 ensure 恢复为期望串。
func TestIssueSortNumber_DefinitionConvergence(t *testing.T) {
	db, _, _ := setupSortNumberTestDB(t)

	// 漂移：DROP 后建一个内容不同的同名触发器。
	if err := db.Exec(`DROP TRIGGER trg_issues_sort_number_insert`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := db.Exec(`CREATE TRIGGER trg_issues_sort_number_insert
AFTER INSERT ON issues
BEGIN
    UPDATE issues SET sort_number = 0 WHERE id = NEW.id;
END`).Error; err != nil {
		t.Fatalf("create drifted trigger: %v", err)
	}

	if err := EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure after drift: %v", err)
	}
	for _, trg := range issueSortNumberTriggers {
		var current string
		if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trg.name).Scan(&current).Error; err != nil {
			t.Fatalf("read trigger %s: %v", trg.name, err)
		}
		if current != trg.create {
			t.Fatalf("trigger %s 定义未收敛：\n got %q\nwant %q", trg.name, current, trg.create)
		}
	}

	// 收敛后的行为恢复正确。
	var projectID string
	if err := db.Raw(`SELECT id FROM projects LIMIT 1`).Scan(&projectID).Error; err != nil {
		t.Fatalf("read project: %v", err)
	}
	issue := sortNumberTestIssue(t, db, projectID, 9, model.IssueSourceInternal)
	if got := mustSortNumber(t, db, issue.ID); got != 9 {
		t.Fatalf("sort_number=%d, want 9", got)
	}
}

func ptrInt(v int) *int { return &v }
