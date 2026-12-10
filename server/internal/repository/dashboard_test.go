package repository

import (
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/godbobo/fast_ship/server/internal/model"
)

func newDashboardTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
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

func dashboardTestUser(t *testing.T, db *gorm.DB) string {
	t.Helper()
	id := uuid.NewString()
	if err := db.Create(&model.User{ID: id, Username: "u" + id[:8], Email: id[:8] + "@example.com", PasswordHash: "x", CreatedAt: time.Now(), UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	return id
}

func dashboardTestProject(t *testing.T, db *gorm.DB, userID, name string, createdAt time.Time, shelved bool) string {
	t.Helper()
	p := &model.Project{ID: uuid.NewString(), UserID: userID, Name: name, CreatedAt: createdAt, UpdatedAt: createdAt}
	if shelved {
		now := time.Now().UTC()
		until := now.Add(24 * time.Hour)
		p.ShelvedAt = &now
		p.ShelvedUntil = &until
	}
	if err := db.Create(p).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	return p.ID
}

func dashboardTestIssue(t *testing.T, db *gorm.DB, projectID, title string) string {
	t.Helper()
	i := &model.Issue{ID: uuid.NewString(), ProjectID: projectID, Title: title, State: model.IssueStateOpen, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := db.Create(i).Error; err != nil {
		t.Fatalf("create issue: %v", err)
	}
	return i.ID
}

// GetOpenIssueCounts：按 open 数降序、同数按项目创建时间倒序（INT-235）。
func TestDashboardOpenIssueCountsOrdering(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	repo := NewDashboardRepository(db)

	old := time.Now().Add(-72 * time.Hour)
	p1 := dashboardTestProject(t, db, userID, "新项目", old.Add(48*time.Hour), false) // 0 open
	p2 := dashboardTestProject(t, db, userID, "老项目", old, false)                   // 2 open
	p3 := dashboardTestProject(t, db, userID, "中项目", old.Add(24*time.Hour), false) // 1 open

	for i := 0; i < 2; i++ {
		iid := dashboardTestIssue(t, db, p2, "issue")
		_ = iid
	}
	dashboardTestIssue(t, db, p3, "issue")

	rows, err := repo.GetOpenIssueCounts(userID)
	if err != nil {
		t.Fatalf("GetOpenIssueCounts: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(rows))
	}
	if rows[0].ProjectID != p2 || rows[0].OpenIssueCount != 2 {
		t.Fatalf("expected p2 first with 2 open, got %+v", rows[0])
	}
	if rows[1].ProjectID != p3 || rows[1].OpenIssueCount != 1 {
		t.Fatalf("expected p3 second, got %+v", rows[1])
	}
	if rows[2].ProjectID != p1 || rows[2].OpenIssueCount != 0 {
		t.Fatalf("expected p1 last (0 open), got %+v", rows[2])
	}
}

// GetDailyCreatedCounts：只算 source=internal；窗口与 daily_resolved 同参。
func TestDashboardDailyCreatedCountsInternalOnly(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	now := time.Now().UTC()
	pid := dashboardTestProject(t, db, userID, "项目A", now, false)

	today := now.Truncate(24 * time.Hour)
	mkIssue := func(source model.IssueSource, created time.Time) {
		if err := db.Create(&model.Issue{ID: uuid.NewString(), ProjectID: pid, Title: "i", State: model.IssueStateOpen, Source: source, CreatedAt: created, UpdatedAt: created}).Error; err != nil {
			t.Fatalf("create issue: %v", err)
		}
	}
	mkIssue(model.IssueSourceInternal, today)
	mkIssue(model.IssueSourceInternal, today.Add(-24*time.Hour))
	mkIssue(model.IssueSourceGitHub, today)                         // 排除
	mkIssue(model.IssueSourceInternal, today.Add(-31*24*time.Hour)) // 窗口外

	repo := NewDashboardRepository(db)
	start := today.AddDate(0, 0, -29)
	end := today.AddDate(0, 0, 1)
	rows, err := repo.GetDailyCreatedCounts(userID, start, end)
	if err != nil {
		t.Fatalf("GetDailyCreatedCounts: %v", err)
	}
	total := 0
	for _, row := range rows {
		total += row.CreatedCount
	}
	if total != 2 {
		t.Fatalf("created total=%d, want 2（github 与窗口外排除）", total)
	}
}

// GetCycleTimeSamples：窗口内 completed 且有 started_at；无 started_at 排除。
func TestDashboardCycleTimeSamples(t *testing.T) {
	db := newDashboardTestDB(t)
	userID := dashboardTestUser(t, db)
	now := time.Now().UTC()
	pid := dashboardTestProject(t, db, userID, "项目A", now, false)

	today := now.Truncate(24 * time.Hour)
	mkCompleted := func(started *time.Time, completed *time.Time) {
		iid := dashboardTestIssue(t, db, pid, "i")
		meta := &model.IssueInternalMeta{IssueID: iid, WorkflowStatus: model.IssueWorkflowStatusDone, CreatedAt: now, UpdatedAt: now, StartedAt: started, CompletedAt: completed}
		if err := db.Create(meta).Error; err != nil {
			t.Fatalf("create meta: %v", err)
		}
	}
	mkCompleted(ptrTime(today.Add(-48*time.Hour)), ptrTime(today.Add(-24*time.Hour)))
	mkCompleted(nil, ptrTime(today.Add(-time.Hour)))                                        // 无 started_at 排除
	mkCompleted(ptrTime(today.Add(-40*24*time.Hour)), ptrTime(today.Add(-39*24*time.Hour))) // 窗口外

	repo := NewDashboardRepository(db)
	rows, err := repo.GetCycleTimeSamples(userID, today.AddDate(0, 0, -29), today.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("GetCycleTimeSamples: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("samples=%d, want 1", len(rows))
	}
	if rows[0].ProjectID != pid || !rows[0].CompletedAt.After(rows[0].StartedAt) {
		t.Fatalf("bad sample: %+v", rows[0])
	}
}
