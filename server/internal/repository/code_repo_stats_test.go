package repository

import (
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"gorm.io/gorm"
)

func newCodeStatsTestDB(t *testing.T) (*CodeRepoStatsRepository, *gorm.DB) {
	t.Helper()
	db := newDashboardTestDB(t)
	if err := db.AutoMigrate(&model.CodeRepoSync{}, &model.CodeRepoDailyChange{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return NewCodeRepoStatsRepository(db), db
}

// EnsureSyncRow 只在行缺失时建 cloning 行；已有行（含 failed）保持原样，
// 不被采集轮的开工认领覆盖。
func TestEnsureSyncRowCreatesOnce(t *testing.T) {
	repo, _ := newCodeStatsTestDB(t)
	now := time.Now().UTC()

	if err := repo.EnsureSyncRow("fj-1/o/r", "fj-1", "o", "r", now); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	rows, err := repo.ListByRepoKeys([]string{"fj-1/o/r"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if rows[0].Status != model.CodeRepoSyncStatusCloning || rows[0].IntegrationID != "fj-1" {
		t.Fatalf("row: %+v", rows[0])
	}

	// 已有行再 Ensure：不动状态。
	if err := repo.MarkSyncStatus("fj-1/o/r", model.CodeRepoSyncStatusFailed, "炸了", now); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if err := repo.EnsureSyncRow("fj-1/o/r", "fj-1", "o", "r", now.Add(time.Minute)); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	rows, _ = repo.ListByRepoKeys([]string{"fj-1/o/r"})
	if rows[0].Status != model.CodeRepoSyncStatusFailed || rows[0].ErrorMessage != "炸了" {
		t.Fatalf("ensure must not overwrite existing row: %+v", rows[0])
	}
}

// SaveSyncResult 落统计；MarkSyncStatus 只翻状态不清统计；MarkSyncedAt 只
// 推进时间戳。
func TestSaveResultAndStatusTransitions(t *testing.T) {
	repo, _ := newCodeStatsTestDB(t)
	now := time.Now().UTC()
	if err := repo.EnsureSyncRow("github-default/o/r", "", "o", "r", now); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSyncResult("github-default/o/r", "main", "sha-1",
		`[{"name":"Go","code":10,"comment":2,"blank":3,"files":1}]`, 10, 2048, nil, now); err != nil {
		t.Fatalf("save: %v", err)
	}
	rows, _ := repo.ListByRepoKeys([]string{"github-default/o/r"})
	row := rows[0]
	if row.Status != model.CodeRepoSyncStatusReady || row.CodeLines != 10 ||
		row.HeadSHA != "sha-1" || row.StatsSHA != "sha-1" || row.DefaultBranch != "main" ||
		row.SizeBytes != 2048 || row.LanguagesJSON == "" {
		t.Fatalf("saved row: %+v", row)
	}
	if row.LastSyncedAt == nil || row.StatsUpdatedAt == nil {
		t.Fatalf("timestamps missing: %+v", row)
	}

	// 失败：状态翻 failed + 原因，统计字段保留（读侧仍可展示旧统计状态外
	// 的字段；code_lines 只在 ready 才被读侧消费）。
	later := now.Add(time.Hour)
	if err := repo.MarkSyncStatus("github-default/o/r", model.CodeRepoSyncStatusFailed, "网络中断", later); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	rows, _ = repo.ListByRepoKeys([]string{"github-default/o/r"})
	row = rows[0]
	if row.Status != model.CodeRepoSyncStatusFailed || row.ErrorMessage != "网络中断" {
		t.Fatalf("failed row: %+v", row)
	}
	if row.CodeLines != 10 || row.LanguagesJSON == "" {
		t.Fatalf("统计字段必须保留: %+v", row)
	}
	if !row.LastSyncedAt.Equal(later) {
		t.Fatalf("last_synced_at 必须推进: %+v", row.LastSyncedAt)
	}

	// 空轮：只推进 last_synced_at，stats_updated_at 不动。
	if err := repo.MarkSyncedAt("github-default/o/r", later.Add(time.Hour)); err != nil {
		t.Fatalf("mark synced: %v", err)
	}
	rows, _ = repo.ListByRepoKeys([]string{"github-default/o/r"})
	if !rows[0].StatsUpdatedAt.Equal(now) {
		t.Fatalf("stats_updated_at 必须保持首次统计时刻: %+v", rows[0].StatsUpdatedAt)
	}
	if !rows[0].LastSyncedAt.Equal(later.Add(time.Hour)) {
		t.Fatalf("last_synced_at 必须推进到空轮时刻: %+v", rows[0].LastSyncedAt)
	}
}

// SaveSyncResult 一并覆盖逐日行：先删旧段再插新段，空日期行跳过；且两者
// 同事务（半途失败不能留下「新 HEAD 配旧日序列」）。
func TestSaveSyncResultReplacesDaily(t *testing.T) {
	repo, _ := newCodeStatsTestDB(t)
	now := time.Now().UTC()
	if err := repo.EnsureSyncRow("fj-1/o/r", "fj-1", "o", "r", now); err != nil {
		t.Fatal(err)
	}
	old := []model.CodeRepoDailyChange{
		{RepoKey: "fj-1/o/r", Date: "2026-01-01", Additions: 99, Deletions: 99},
		{RepoKey: "fj-1/o/r", Date: "2026-01-02", Additions: 1},
	}
	if err := repo.SaveSyncResult("fj-1/o/r", "main", "sha-old", "[]", 1, 1, old, now); err != nil {
		t.Fatalf("first save: %v", err)
	}
	fresh := []model.CodeRepoDailyChange{
		{RepoKey: "fj-1/o/r", Date: "2026-02-01", Additions: 5, Deletions: 6},
		{RepoKey: "", Date: "2026-02-02", Additions: 7}, // RepoKey 由仓库补齐
		{Date: "", Additions: 8},                        // 空日期行跳过
	}
	if err := repo.SaveSyncResult("fj-1/o/r", "main", "sha-new", "[]", 2, 2, fresh, now); err != nil {
		t.Fatalf("second save: %v", err)
	}
	rows, err := repo.ListDailyByRepoKeys([]string{"fj-1/o/r"})
	if err != nil {
		t.Fatalf("list daily: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2（旧段被覆盖、空日期被跳过）: %+v", len(rows), rows)
	}
	if rows[0].Date != "2026-02-01" || rows[0].Additions != 5 || rows[0].Deletions != 6 ||
		rows[1].Date != "2026-02-02" || rows[1].RepoKey != "fj-1/o/r" {
		t.Fatalf("rows: %+v", rows)
	}
}

// DeleteByRepoKeys 连带删采集行与逐日行；空键集是 no-op。
func TestDeleteByRepoKeys(t *testing.T) {
	repo, _ := newCodeStatsTestDB(t)
	now := time.Now().UTC()
	for _, key := range []string{"a/o/x", "b/o/y"} {
		if err := repo.EnsureSyncRow(key, "", "o", "x", now); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveSyncResult(key, "main", "sha", "[]", 1, 1,
			[]model.CodeRepoDailyChange{{RepoKey: key, Date: "2026-03-01"}}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.DeleteByRepoKeys([]string{"a/o/x"}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rows, _ := repo.ListByRepoKeys([]string{"a/o/x", "b/o/y"})
	if len(rows) != 1 || rows[0].RepoKey != "b/o/y" {
		t.Fatalf("rows after delete: %+v", rows)
	}
	daily, _ := repo.ListDailyByRepoKeys([]string{"a/o/x"})
	if len(daily) != 0 {
		t.Fatalf("orphan daily rows must go: %+v", daily)
	}
	if err := repo.DeleteByRepoKeys(nil); err != nil {
		t.Fatalf("empty delete must be no-op: %v", err)
	}
}

// ListBoundProjects 只取显式绑定代码仓的项目；不看搁置状态。
func TestListBoundProjects(t *testing.T) {
	repo, db := newCodeStatsTestDB(t)
	userID := dashboardTestUser(t, db)
	bound := dashboardTestProject(t, db, userID, "绑定", time.Now(), false)
	shelved := dashboardTestProject(t, db, userID, "搁置绑定", time.Now(), true)
	unbound := dashboardTestProject(t, db, userID, "未绑定", time.Now(), false)
	if err := db.Model(&model.Project{}).Where("id = ?", bound).
		Updates(map[string]any{"code_github_owner": "Org", "code_github_repo": "R"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Project{}).Where("id = ?", shelved).
		Updates(map[string]any{"code_github_owner": "o", "code_github_repo": "s", "code_integration_id": "fj-9"}).Error; err != nil {
		t.Fatal(err)
	}
	_ = unbound

	rows, err := repo.ListBoundProjects()
	if err != nil {
		t.Fatalf("list bound: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2（未绑定排除，搁置保留）: %+v", len(rows), rows)
	}
	seen := map[string]CodeProjectRef{}
	for _, row := range rows {
		seen[row.ProjectID] = row
	}
	if r := seen[bound]; r.CodeOwner != "Org" || r.CodeRepo != "R" || r.CodeIntegrationID != "" {
		t.Fatalf("bound row: %+v", r)
	}
	if r := seen[shelved]; r.CodeIntegrationID != "fj-9" {
		t.Fatalf("shelved row: %+v", r)
	}
}

// ListUserProjects 当前用户全部未搁置项目（含未绑定），别人的项目不出现。
func TestListUserProjects(t *testing.T) {
	repo, db := newCodeStatsTestDB(t)
	userID := dashboardTestUser(t, db)
	other := dashboardTestUser(t, db)
	p1 := dashboardTestProject(t, db, userID, "甲", time.Now(), false)
	p2 := dashboardTestProject(t, db, userID, "乙（搁置）", time.Now(), true)
	p3 := dashboardTestProject(t, db, userID, "丙未绑定", time.Now(), false)
	foreign := dashboardTestProject(t, db, other, "别人的", time.Now(), false)
	_ = foreign
	_ = p2
	if err := db.Model(&model.Project{}).Where("id = ?", p3).
		Updates(map[string]any{"code_github_owner": "o", "code_github_repo": "r"}).Error; err != nil {
		t.Fatal(err)
	}

	rows, err := repo.ListUserProjects(userID)
	if err != nil {
		t.Fatalf("list user projects: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2（搁置排除、他人排除）: %+v", len(rows), rows)
	}
	if rows[0].ProjectID != p3 || rows[1].ProjectID != p1 {
		// 绑定的丙在前（name 升序），未绑定甲在后——排序按项目名。
		t.Fatalf("order broken: %+v", rows)
	}
	if rows[0].CodeOwner != "o" || rows[0].CodeRepo != "r" {
		t.Fatalf("binding fields: %+v", rows[0])
	}
	if rows[1].ProjectID != p1 || rows[1].CodeOwner != "" {
		t.Fatalf("unbound project must appear with empty binding: %+v", rows[1])
	}
	_ = p2
}

// CodeRepoKey 归一：空集成回落内置 github-default，全段小写。
func TestCodeRepoKeyNormalization(t *testing.T) {
	cases := [][4]string{
		{"", "Org", "Repo", "github-default/org/repo"},
		{"fj-1", "Alice", "App", "fj-1/alice/app"},
		{"GITHUB-DEFAULT", "o", "r", "github-default/o/r"},
	}
	for _, tc := range cases {
		if got := CodeRepoKey(tc[0], tc[1], tc[2]); got != tc[3] {
			t.Fatalf("CodeRepoKey(%q,%q,%q)=%q, want %q", tc[0], tc[1], tc[2], got, tc[3])
		}
	}
}
