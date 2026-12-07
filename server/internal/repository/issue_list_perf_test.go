package repository

// 按需 JOIN 与索引排序的行为锁定。等价性 oracle 是「永远左联两张
// meta 表」的旧形态查询（改造前的实现形状），JOIN 省略后的结果必须逐位一致。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type joinFixtureGHMeta struct {
	number    int
	labels    string
	assignees string
	milestone string
	comments  int
}

// setupIssueJoinTestDB 建内存库 + 触发器 + 生产手工索引，灌入覆盖全部筛选维度
// 的夹具（github/internal 混合、meta 有无、坏 JSON、多标签/指派人/里程碑）。
func setupIssueJoinTestDB(t *testing.T) (*IssueRepository, string) {
	t.Helper()
	recorder := &sqlRecorder{}
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: recorder})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Project{}, &model.Issue{}, &model.IssueGitHubMeta{}, &model.IssueInternalMeta{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := EnsureIssueSortNumberSchema(db); err != nil {
		t.Fatalf("ensure issue sort number: %v", err)
	}
	if err := EnsureIssueFTSSchema(db); err != nil {
		t.Fatalf("ensure issue fts: %v", err)
	}
	// 生产手工索引（EQP 断言的前提），与 createBootIndexes 对应条目一致。
	for _, idx := range []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_issues_project_sequence ON issues(project_id, sequence_number)",
		"CREATE INDEX IF NOT EXISTS idx_issues_project_updated ON issues(project_id, updated_at DESC, sort_number DESC, sequence_number DESC)",
		"CREATE INDEX IF NOT EXISTS idx_issues_project_state_updated ON issues(project_id, state, updated_at DESC, sort_number DESC, sequence_number DESC)",
		"CREATE INDEX IF NOT EXISTS idx_issues_project_state_created ON issues(project_id, state, created_at)",
		"CREATE INDEX IF NOT EXISTS idx_issues_project_source_created ON issues(project_id, source, created_at)",
	} {
		if err := db.Exec(idx).Error; err != nil {
			t.Fatalf("create index: %v", err)
		}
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

	seed := func(seq int, source model.IssueSource, state model.IssueState, title, author string, gh *joinFixtureGHMeta, status *model.IssueWorkflowStatus, imLabels string) {
		at := listJoinTime(seq)
		issue := &model.Issue{
			ID:             fmt.Sprintf("join-%04d", seq),
			ProjectID:      projectID,
			Source:         source,
			SequenceNumber: seq,
			State:          state,
			Title:          title,
			Body:           "join fixture body " + title,
			AuthorLogin:    author,
			CreatedAt:      at,
			UpdatedAt:      at,
		}
		if err := db.Create(issue).Error; err != nil {
			t.Fatalf("seed issue %d: %v", seq, err)
		}
		if gh != nil {
			meta := &model.IssueGitHubMeta{
				IssueID:       issue.ID,
				ProjectID:     projectID,
				GitHubIssueID: int64(9000 + seq),
				Number:        gh.number,
				LabelsJSON:    gh.labels,
				AssigneesJSON: gh.assignees,
				MilestoneJSON: gh.milestone,
				CommentsCount: gh.comments,
				SyncedAt:      at,
			}
			if err := db.Create(meta).Error; err != nil {
				t.Fatalf("seed gh meta %d: %v", seq, err)
			}
		}
		if status != nil {
			if err := db.Create(&model.IssueInternalMeta{IssueID: issue.ID, WorkflowStatus: *status, LabelsJSON: imLabels, CreatedAt: at, UpdatedAt: at}).Error; err != nil {
				t.Fatalf("seed im %d: %v", seq, err)
			}
		}
	}

	todo := model.IssueWorkflowStatusTodo
	inProgress := model.IssueWorkflowStatusInProgress
	done := model.IssueWorkflowStatusDone
	// 12 条夹具：时间递增（seq 小时差），updated_desc 期望顺序 = seq 降序。
	seed(1, model.IssueSourceInternal, model.IssueStateOpen, "webhook 重试失败", "alice", nil, &todo, `["infra"]`)
	seed(2, model.IssueSourceGitHub, model.IssueStateOpen, "login page 404", "bob", &joinFixtureGHMeta{number: 501, labels: `["bug","ui"]`, assignees: `[{"login":"carol"}]`, milestone: `{"title":"v1.2"}`, comments: 3}, &inProgress, `["bug"]`)
	seed(3, model.IssueSourceInternal, model.IssueStateClosed, "release checklist", "alice", nil, &done, ``)
	seed(4, model.IssueSourceGitHub, model.IssueStateOpen, "search 导出超时", "carol", &joinFixtureGHMeta{number: 502, labels: `["bug"]`, comments: 0}, nil, ``)
	// 坏 JSON 与非数组形态：按契约当空处理。
	seed(5, model.IssueSourceGitHub, model.IssueStateOpen, "deploy 卡顿", "alice", &joinFixtureGHMeta{number: 503, labels: `{oops`, assignees: `["urgent"]`, milestone: `5`}, nil, ``)
	seed(6, model.IssueSourceGitHub, model.IssueStateOpen, "sync 重复", "bob", &joinFixtureGHMeta{number: 0, labels: `["urgent","bug"]`, comments: 7}, &todo, `["urgent"]`)
	seed(7, model.IssueSourceInternal, model.IssueStateOpen, "webhook 超时重试", "carol", nil, nil, ``)
	seed(8, model.IssueSourceGitHub, model.IssueStateClosed, "缓存击穿", "alice", &joinFixtureGHMeta{number: 504, labels: `["perf"]`, milestone: `{"title":"v1.3"}`}, &done, ``)
	seed(9, model.IssueSourceInternal, model.IssueStateOpen, "导入丢失列", "bob", nil, &inProgress, `["data"]`)
	// 重复筛选值组合（筛选项瘦身去重路径）：与 2 相同的 labels/assignees/milestone 四元组。
	seed(10, model.IssueSourceGitHub, model.IssueStateOpen, "审计日志缺失", "carol", &joinFixtureGHMeta{number: 505, labels: `["bug","ui"]`, assignees: `[{"login":"carol"}]`, milestone: `{"title":"v1.2"}`}, nil, ``)
	// 对象数组旧形态标签 + 无 meta 的 internal。
	seed(11, model.IssueSourceGitHub, model.IssueStateOpen, "review 提醒", "alice", &joinFixtureGHMeta{number: 506, labels: `[{"name":"legacy","color":"ff0000"}]`}, &todo, ``)
	seed(12, model.IssueSourceInternal, model.IssueStateClosed, "构建缓存", "bob", nil, &done, `["infra","ci"]`)

	recorder.reset()
	return &IssueRepository{db: db}, projectID
}

func listJoinTime(seq int) time.Time {
	return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(seq) * time.Hour)
}

// alwaysJoinFilteredQuery 重建改造前的查询形状（永远左联两张 meta 表），作为
// 按需 JOIN 的等价性 oracle。
func alwaysJoinFilteredQuery(repo *IssueRepository, q IssueListQuery) *gorm.DB {
	cond, args := buildLegacyJoinFilterCondition(q)
	return repo.db.Model(&model.Issue{}).
		Joins("LEFT JOIN issue_github_meta AS gh ON gh.issue_id = issues.id").
		Joins("LEFT JOIN issue_internal_meta AS im ON im.issue_id = issues.id").
		Where(cond, args...)
}

// buildLegacyJoinFilterCondition 按旧 buildFilteredQuery 的 WHERE 组合拼条件，
// 占位符与参数成对返回（与现实现的分支一一对应，仅不再按需省略 JOIN）。
func buildLegacyJoinFilterCondition(q IssueListQuery) (string, []any) {
	var conds []string
	var args []any
	conds = append(conds, "issues.project_id = ?")
	args = append(args, q.ProjectID)
	if q.State != "" {
		conds = append(conds, "issues.state = ?")
		args = append(args, q.State)
	}
	if q.Source != "" {
		conds = append(conds, "issues.source = ?")
		args = append(args, q.Source)
	}
	switch q.Workflow {
	case "":
	case "unset":
		sql, wfArgs := WorkflowUnset("im")
		conds = append(conds, sql)
		args = append(args, wfArgs...)
	default:
		sql, wfArgs := WorkflowStatusEquals("im", model.IssueWorkflowStatus(q.Workflow))
		conds = append(conds, sql)
		args = append(args, wfArgs...)
	}
	if q.Label != "" {
		conds = append(conds,
			"EXISTS (SELECT 1 FROM json_each("+jsonArrayOr("gh.labels_json")+") AS je WHERE lower(CASE je.type WHEN 'object' THEN json_extract(je.value,'$.name') WHEN 'text' THEN je.value END) = lower(?)) "+
				"OR EXISTS (SELECT 1 FROM json_each("+jsonArrayOr("im.labels_json")+") AS je WHERE lower(CASE je.type WHEN 'object' THEN json_extract(je.value,'$.name') WHEN 'text' THEN je.value END) = lower(?))")
		args = append(args, q.Label, q.Label)
	}
	if q.Assignee != "" {
		conds = append(conds,
			"gh.issue_id IS NOT NULL AND EXISTS (SELECT 1 FROM json_each("+jsonColumnOr("gh.assignees_json", "[]")+") AS je WHERE lower(CASE WHEN je.type = 'object' THEN json_extract(je.value,'$.login') END) = lower(?))")
		args = append(args, q.Assignee)
	}
	if q.Milestone != "" {
		conds = append(conds,
			"gh.issue_id IS NOT NULL AND lower(json_extract("+jsonColumnOr("gh.milestone_json", "{}")+",'$.title')) = lower(?)")
		args = append(args, q.Milestone)
	}
	if q.Query != "" {
		expr, qArgs := buildIssueSearchCondition(q.Query)
		conds = append(conds, expr)
		args = append(args, qArgs...)
	}
	for i := range conds {
		conds[i] = "(" + conds[i] + ")"
	}
	return strings.Join(conds, " AND "), args
}

// TestIssueListJoins_OnlyNeededTables 锁按需 JOIN 的 SQL 形状：各过滤组合只联
// 引用到的 meta 表，无筛选 CountFiltered 与默认时间排序的 ListFiltered 都不带
// 任何 JOIN，评论数排序保留 gh。
func TestIssueListJoins_OnlyNeededTables(t *testing.T) {
	repo, projectID := setupIssueJoinTestDB(t)

	assertJoins := func(name, sql string, wantGH, wantIM bool) {
		t.Helper()
		hasGH := strings.Contains(sql, "JOIN issue_github_meta")
		hasIM := strings.Contains(sql, "JOIN issue_internal_meta")
		if hasGH != wantGH || hasIM != wantIM {
			t.Fatalf("%s：JOIN 形状不符（gh=%v/%v im=%v/%v）\n%s", name, hasGH, wantGH, hasIM, wantIM, sql)
		}
	}

	// 无筛选 CountFiltered：两张表都不联。
	if _, err := repo.CountFiltered(IssueListQuery{ProjectID: projectID}); err != nil {
		t.Fatalf("count: %v", err)
	}
	assertJoins("count 无筛选", lastRecordedQuery(t, repo), false, false)

	// 仅 state/source 过滤：不联。
	if _, err := repo.CountFiltered(IssueListQuery{ProjectID: projectID, State: "open", Source: "github"}); err != nil {
		t.Fatalf("count state: %v", err)
	}
	assertJoins("count state+source", lastRecordedQuery(t, repo), false, false)

	// workflow（含 unset）：只联 im。
	for _, wf := range []string{"unset", "todo", "done"} {
		if _, err := repo.CountFiltered(IssueListQuery{ProjectID: projectID, Workflow: wf}); err != nil {
			t.Fatalf("count workflow %s: %v", wf, err)
		}
		assertJoins("count workflow "+wf, lastRecordedQuery(t, repo), false, true)
	}

	// label：两张都联。
	if _, err := repo.CountFiltered(IssueListQuery{ProjectID: projectID, Label: "bug"}); err != nil {
		t.Fatalf("count label: %v", err)
	}
	assertJoins("count label", lastRecordedQuery(t, repo), true, true)

	// assignee / milestone / q：只联 gh。
	for name, q := range map[string]IssueListQuery{
		"assignee":  {ProjectID: projectID, Assignee: "carol"},
		"milestone": {ProjectID: projectID, Milestone: "v1.2"},
		"q":         {ProjectID: projectID, Query: "webhook"},
	} {
		if _, err := repo.CountFiltered(q); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		assertJoins("count "+name, lastRecordedQuery(t, repo), true, false)
	}

	// 默认时间排序 ListFiltered：排序键已收敛 sort_number，无筛选时不联 gh。
	if _, err := repo.ListFiltered(IssueListQuery{ProjectID: projectID}, "updated_desc", 0, 5); err != nil {
		t.Fatalf("list updated_desc: %v", err)
	}
	assertJoins("list updated_desc 无筛选", lastRecordedQuery(t, repo), false, false)

	// state 筛选 + 时间排序：仍不联。
	if _, err := repo.ListFiltered(IssueListQuery{ProjectID: projectID, State: "open"}, "updated_desc", 0, 5); err != nil {
		t.Fatalf("list state: %v", err)
	}
	assertJoins("list state+updated_desc", lastRecordedQuery(t, repo), false, false)

	// 评论数排序：排序键引用 gh.comments_count，保留 gh JOIN。
	if _, err := repo.ListFiltered(IssueListQuery{ProjectID: projectID}, "comments_desc", 0, 5); err != nil {
		t.Fatalf("list comments: %v", err)
	}
	assertJoins("list comments_desc", lastRecordedQuery(t, repo), true, false)

	// 带筛选的列表：JOIN 跟随 WHERE（如 workflow 列表只联 im）。
	if _, err := repo.ListFiltered(IssueListQuery{ProjectID: projectID, Workflow: "done"}, "updated_desc", 0, 5); err != nil {
		t.Fatalf("list workflow: %v", err)
	}
	assertJoins("list workflow", lastRecordedQuery(t, repo), false, true)

	// ListFilteredWithTotal 带 q 的窗口路径：联 gh。
	if _, _, err := repo.ListFilteredWithTotal(IssueListQuery{ProjectID: projectID, Query: "webhook"}, "updated_desc", 0, 5); err != nil {
		t.Fatalf("with total q: %v", err)
	}
	assertJoins("with-total q", lastRecordedQuery(t, repo), true, false)
}

// TestIssueListJoins_EquivalentToAlwaysJoin 按需 JOIN 与「永远联两张 meta 表」
// 的旧形态逐位等价：全部筛选组合下 count、本页 id 序、GitHub meta 预载一致。
func TestIssueListJoins_EquivalentToAlwaysJoin(t *testing.T) {
	repo, projectID := setupIssueJoinTestDB(t)

	cases := []struct {
		name string
		q    IssueListQuery
		sort string
	}{
		{"无筛选", IssueListQuery{ProjectID: projectID}, "updated_desc"},
		{"state", IssueListQuery{ProjectID: projectID, State: "open"}, "updated_desc"},
		{"state+source", IssueListQuery{ProjectID: projectID, State: "open", Source: "github"}, "created_desc"},
		{"source", IssueListQuery{ProjectID: projectID, Source: "internal"}, "updated_asc"},
		{"workflow-unset", IssueListQuery{ProjectID: projectID, Workflow: "unset"}, "updated_desc"},
		{"workflow-todo", IssueListQuery{ProjectID: projectID, Workflow: "todo"}, "updated_desc"},
		{"workflow-in-progress", IssueListQuery{ProjectID: projectID, Workflow: "in_progress"}, "created_desc"},
		{"workflow-done", IssueListQuery{ProjectID: projectID, Workflow: "done"}, "updated_desc"},
		{"label", IssueListQuery{ProjectID: projectID, Label: "bug"}, "updated_desc"},
		{"label-对象数组", IssueListQuery{ProjectID: projectID, Label: "legacy"}, "updated_desc"},
		{"label-大小写", IssueListQuery{ProjectID: projectID, Label: "UI"}, "updated_desc"},
		{"assignee", IssueListQuery{ProjectID: projectID, Assignee: "carol"}, "updated_desc"},
		{"milestone", IssueListQuery{ProjectID: projectID, Milestone: "v1.2"}, "updated_desc"},
		{"q-FTS", IssueListQuery{ProjectID: projectID, Query: "webhook"}, "updated_desc"},
		{"q-短词LIKE", IssueListQuery{ProjectID: projectID, Query: "40"}, "updated_desc"},
		{"q-数字", IssueListQuery{ProjectID: projectID, Query: "502"}, "updated_desc"},
		{"组合-state+label", IssueListQuery{ProjectID: projectID, State: "open", Label: "bug"}, "updated_desc"},
		{"组合-workflow+source", IssueListQuery{ProjectID: projectID, Workflow: "todo", Source: "github"}, "updated_desc"},
		{"comments_desc", IssueListQuery{ProjectID: projectID}, "comments_desc"},
		{"comments_asc", IssueListQuery{ProjectID: projectID}, "comments_asc"},
	}

	// legacyOrderClause 用旧跨表 CASE 排序表达式作 oracle，真正检验 sort_number
	// 派生列与旧 CASE 决胜规则逐位等价。
	const legacySortNum = "CASE WHEN issues.source = 'github' AND gh.number IS NOT NULL THEN gh.number ELSE issues.sequence_number END"
	legacyOrderClause := func(sortKey string) string {
		switch sortKey {
		case "updated_asc":
			return "issues.updated_at ASC, " + legacySortNum + " ASC, issues.sequence_number DESC"
		case "created_desc":
			return "issues.created_at DESC, " + legacySortNum + " DESC, issues.sequence_number DESC"
		case "created_asc":
			return "issues.created_at ASC, " + legacySortNum + " ASC, issues.sequence_number DESC"
		case "comments_desc":
			return issueCommentCountExpr + " DESC, issues.updated_at DESC, issues.sequence_number DESC"
		case "comments_asc":
			return issueCommentCountExpr + " ASC, issues.updated_at ASC, issues.sequence_number DESC"
		default:
			return "issues.updated_at DESC, " + legacySortNum + " DESC, issues.sequence_number DESC"
		}
	}

	for _, tc := range cases {
		// oracle：旧形态（永远 JOIN + 旧跨表 CASE 排序）。
		var wantTotal int64
		if tx := alwaysJoinFilteredQuery(repo, tc.q).Count(&wantTotal); tx.Error != nil {
			t.Fatalf("%s oracle count: %v", tc.name, tx.Error)
		}
		type row struct {
			ID string
		}
		var wantRows []row
		if err := alwaysJoinFilteredQuery(repo, tc.q).
			Select("issues.id AS id").
			Order(legacyOrderClause(tc.sort)).
			Limit(100).
			Scan(&wantRows).Error; err != nil {
			t.Fatalf("%s oracle list: %v", tc.name, err)
		}

		gotTotal, err := repo.CountFiltered(tc.q)
		if err != nil {
			t.Fatalf("%s count: %v", tc.name, err)
		}
		gotPage, err := repo.ListFiltered(tc.q, tc.sort, 0, 100)
		if err != nil {
			t.Fatalf("%s list: %v", tc.name, err)
		}
		if gotTotal != wantTotal {
			t.Fatalf("%s：total 不一致 want=%d got=%d", tc.name, wantTotal, gotTotal)
		}
		if len(gotPage) != len(wantRows) {
			t.Fatalf("%s：行数不一致 want=%d got=%d", tc.name, len(wantRows), len(gotPage))
		}
		for i := range wantRows {
			if gotPage[i].ID != wantRows[i].ID {
				t.Fatalf("%s：第 %d 行不一致 want=%s got=%s", tc.name, i, wantRows[i].ID, gotPage[i].ID)
			}
		}

		// 带窗口的合并路径同口径。
		gotPage2, gotTotal2, err := repo.ListFilteredWithTotal(tc.q, tc.sort, 0, 100)
		if err != nil {
			t.Fatalf("%s with total: %v", tc.name, err)
		}
		if gotTotal2 != wantTotal || len(gotPage2) != len(wantRows) {
			t.Fatalf("%s：with-total 与 oracle 不一致 total=%d/%d rows=%d/%d", tc.name, gotTotal2, wantTotal, len(gotPage2), len(wantRows))
		}

		// 深页切片与首屏同序（分页一致性）。
		if gotTotal > 4 {
			page2, err := repo.ListFiltered(tc.q, tc.sort, 4, 4)
			if err != nil {
				t.Fatalf("%s page2: %v", tc.name, err)
			}
			for i, issue := range page2 {
				if issue.ID != gotPage[4+i].ID {
					t.Fatalf("%s：深页第 %d 行与首屏不一致", tc.name, i)
				}
			}
		}
	}
}

// TestIssueList_EQP_IndexOrderedFirstScreen 用真实生产索引锁执行计划：无筛选与
// 仅 state 筛选的首屏按复合索引输出顺序、无 TEMP B-TREE、COUNT 不触 meta 表。
func TestIssueList_EQP_IndexOrderedFirstScreen(t *testing.T) {
	repo, projectID := setupIssueJoinTestDB(t)

	explain := func(q *gorm.DB) []string {
		t.Helper()
		type eqpRow struct {
			Detail string
		}
		var plan []eqpRow
		if err := repo.db.Raw("EXPLAIN QUERY PLAN "+q.Statement.SQL.String(), q.Statement.Vars...).Scan(&plan).Error; err != nil {
			t.Fatalf("explain: %v", err)
		}
		details := make([]string, 0, len(plan))
		for _, row := range plan {
			details = append(details, row.Detail)
			t.Logf("plan: %s", row.Detail)
		}
		return details
	}
	buildList := func(lq IssueListQuery) *gorm.DB {
		dry := &IssueRepository{db: repo.db.Session(&gorm.Session{DryRun: true})}
		q := dry.buildFilteredQuery(lq, "updated_desc").
			Select(issueListColumns).
			Order(issueListOrderClause("updated_desc")).
			Offset(0).Limit(20)
		var rows []model.Issue
		q.Find(&rows)
		if q.Statement.SQL.String() == "" {
			t.Fatalf("dry run did not build SQL")
		}
		return q
	}

	// 无筛选首屏：索引序 + 提前终止，不碰任何 meta 表。
	details := explain(buildList(IssueListQuery{ProjectID: projectID}))
	joined := strings.Join(details, "\n")
	if !strings.Contains(joined, "idx_issues_project_updated") {
		t.Fatalf("无筛选首屏必须走 idx_issues_project_updated：\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("无筛选首屏不得全量排序：\n%s", joined)
	}
	if strings.Contains(joined, "issue_github_meta") || strings.Contains(joined, "issue_internal_meta") {
		t.Fatalf("无筛选首屏不得 JOIN meta 表：\n%s", joined)
	}

	// state=open 首屏：走 (project_id, state, ...) 复合索引。
	details = explain(buildList(IssueListQuery{ProjectID: projectID, State: "open"}))
	joined = strings.Join(details, "\n")
	if !strings.Contains(joined, "idx_issues_project_state_updated") {
		t.Fatalf("state 筛选首屏必须走 idx_issues_project_state_updated：\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("state 筛选首屏不得全量排序：\n%s", joined)
	}

	// 无筛选 COUNT：不 JOIN meta。
	dry := &IssueRepository{db: repo.db.Session(&gorm.Session{DryRun: true})}
	q := dry.buildFilteredQuery(IssueListQuery{ProjectID: projectID}, "")
	var total int64
	q.Count(&total)
	if strings.Contains(q.Statement.SQL.String(), "JOIN") {
		t.Fatalf("无筛选 COUNT 不得 JOIN meta：\n%s", q.Statement.SQL.String())
	}
	details = explain(q)
	joined = strings.Join(details, "\n")
	if strings.Contains(joined, "issue_github_meta") || strings.Contains(joined, "issue_internal_meta") {
		t.Fatalf("无筛选 COUNT 计划不得触 meta 表：\n%s", joined)
	}
}

// TestIssueListFilterOptionSources_SlimAndEquivalent 筛选项瘦身与旧形态等价：
// 跳过全空行 + DISTINCT 去重后，GetFilterOptions 语义下的取值集合与旧查询
// （无 WHERE 收口、不去重）逐项一致，且行数严格不多于旧查询。
func TestIssueListFilterOptionSources_SlimAndEquivalent(t *testing.T) {
	repo, projectID := setupIssueJoinTestDB(t)

	slim, err := repo.ListFilterOptionSources(projectID)
	if err != nil {
		t.Fatalf("slim sources: %v", err)
	}

	// 旧形态：不跳行、不去重（改造前的实现）。
	var legacy []IssueFilterOptionSource
	if err := repo.db.Model(&model.Issue{}).
		Joins("LEFT JOIN issue_github_meta AS gh ON gh.issue_id = issues.id").
		Joins("LEFT JOIN issue_internal_meta AS im ON im.issue_id = issues.id").
		Where("issues.project_id = ?", projectID).
		Select("COALESCE(gh.labels_json,'') AS labels_json, COALESCE(gh.assignees_json,'') AS assignees_json, " +
			"COALESCE(gh.milestone_json,'') AS milestone_json, COALESCE(im.labels_json,'') AS internal_labels_json").
		Scan(&legacy).Error; err != nil {
		t.Fatalf("legacy sources: %v", err)
	}

	// GetFilterOptions 的取值语义（service 层 extractLabelNames/parseJSON 的
	// repository 侧参考实现：坏 JSON/非目标形态一律按空处理）。
	options := func(rows []IssueFilterOptionSource) map[string]bool {
		set := map[string]bool{}
		for _, r := range rows {
			for _, name := range legacyExtractLabelNames(r.LabelsJSON) {
				set["label:"+name] = true
			}
			for _, name := range legacyExtractLabelNames(r.InternalLabelsJSON) {
				set["label:"+name] = true
			}
			for _, login := range legacyExtractAssignees(r.AssigneesJSON) {
				set["assignee:"+login] = true
			}
			if title := legacyExtractMilestone(r.MilestoneJSON); title != "" {
				set["milestone:"+title] = true
			}
		}
		return set
	}

	want, got := options(legacy), options(slim)
	if len(want) != len(got) {
		t.Fatalf("取值集合不一致：want %v got %v", want, got)
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("瘦身后丢失取值 %s", k)
		}
	}
	if len(slim) > len(legacy) {
		t.Fatalf("瘦身行数反而变多：slim=%d legacy=%d", len(slim), len(legacy))
	}
	// 夹具保证瘦身有效：全空行与重复四元组都被压掉。
	if len(slim) >= len(legacy) {
		t.Fatalf("瘦身应减少行数：slim=%d legacy=%d", len(slim), len(legacy))
	}
}

// lastRecordedQuery 取 sqlRecorder 捕获的最后一条 SQL（测试辅助）。
func lastRecordedQuery(t *testing.T, repo *IssueRepository) string {
	t.Helper()
	recorder, ok := repo.db.Statement.Logger.(*sqlRecorder)
	if !ok {
		t.Fatalf("logger 不是 sqlRecorder")
	}
	if len(recorder.queries) == 0 {
		t.Fatalf("没有捕获到 SQL")
	}
	return recorder.queries[len(recorder.queries)-1]
}

// legacyExtractLabelNames / legacyExtractAssignees / legacyExtractMilestone 是
// GetFilterOptions 消费侧的参考实现（与 service 层 parseJSON/extractLabelNames
// 的空值契约一致）：坏 JSON、非目标形态按空处理。
func legacyExtractLabelNames(raw string) []string {
	if !legacyIsJSONArray(raw) {
		return nil
	}
	var items []any
	if err := legacyUnmarshal(raw, &items); err != nil {
		return nil
	}
	var names []string
	for _, item := range items {
		switch v := item.(type) {
		case string:
			names = append(names, v)
		case map[string]any:
			if name, ok := v["name"].(string); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

func legacyExtractAssignees(raw string) []string {
	if !legacyIsJSONArray(raw) {
		return nil
	}
	var items []map[string]any
	if err := legacyUnmarshal(raw, &items); err != nil {
		return nil
	}
	var logins []string
	for _, item := range items {
		if login, ok := item["login"].(string); ok {
			logins = append(logins, login)
		}
	}
	return logins
}

func legacyExtractMilestone(raw string) string {
	if raw == "" {
		return ""
	}
	var obj map[string]any
	if err := legacyUnmarshal(raw, &obj); err != nil {
		return ""
	}
	if title, ok := obj["title"].(string); ok {
		return title
	}
	return ""
}

func legacyUnmarshal(raw string, v any) error {
	return json.Unmarshal([]byte(raw), v)
}

func legacyIsJSONArray(raw string) bool {
	if raw == "" {
		return false
	}
	var probe any
	if err := legacyUnmarshal(raw, &probe); err != nil {
		return false
	}
	_, ok := probe.([]any)
	return ok
}
