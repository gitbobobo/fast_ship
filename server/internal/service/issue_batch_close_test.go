package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	ghclient "github.com/godbobo/fast_ship/server/internal/pkg/github"
	"github.com/godbobo/fast_ship/server/internal/repository"
	gh "github.com/google/go-github/v62/github"
	"go.uber.org/zap"
)

// seedGitHubOpenIssuesForBatchClose 播种 n 条 open 的 GitHub 来源 issue（INT-246
// 起不要求 workflow done），并为 fake 配好每条的关闭响应。
func seedGitHubOpenIssuesForBatchClose(t *testing.T, svc *testServices, projectID string, n int, fake *fakeIssueGitHubClient) []model.IssueGitHubMeta {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	seeds := make([]listFixtureIssue, 0, n)
	for i := 1; i <= n; i++ {
		seeds = append(seeds, listFixtureIssue{
			seq: i, source: model.IssueSourceGitHub, state: model.IssueStateOpen,
			title: fmt.Sprintf("gh %d", i), author: "alice",
			updated: now.Add(time.Duration(i) * time.Second), created: now,
			gh: &listFixtureGHMeta{number: 100 + i},
		})
	}
	seedListFixtureIssues(t, svc, projectID, seeds)

	var metas []model.IssueGitHubMeta
	if err := svc.db.Where("project_id = ?", projectID).Order("number ASC").Find(&metas).Error; err != nil {
		t.Fatalf("load github metas: %v", err)
	}
	if len(metas) != n {
		t.Fatalf("expected %d github metas, got %d", n, len(metas))
	}
	closedAt := now.Add(time.Minute)
	fake.updatedIssuesByNumber = make(map[int]*ghclient.Issue, n)
	for _, m := range metas {
		item := testGitHubSyncIssue(m.GitHubIssueID, m.Number, closedAt)
		item.State = stringPtr("closed")
		item.StateReason = stringPtr("completed")
		item.ClosedAt = timePtr(closedAt)
		fake.updatedIssuesByNumber[m.Number] = item
	}
	return metas
}

// batchCloseItem 构造单条关闭条目（INT-246）。
func batchCloseItem(id string, reason api.IssueBatchCloseItemStateReason) IssueBatchCloseItemInput {
	return IssueBatchCloseItemInput{IssueId: id, StateReason: reason}
}

// batchCloseErrorCopies 汇总逐条失败/invalid 文案，供分组计数断言。
func batchCloseErrorCopies(resp *IssueBatchCloseResult) map[string]int {
	copies := map[string]int{}
	for _, it := range resp.Items {
		if it.Error != nil {
			copies[*it.Error]++
		}
	}
	return copies
}

// INT-246：任何 open 的内部问题都可关（不再要求 workflow done，meta 行可以
// 不存在），state_reason 按条写入，推荐随真正关闭的行一并删除。
func TestIssueServiceBatchCloseIssues_InternalClosesAnyOpenWithPerItemReason(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "done one", author: "alice",
			updated: now, created: now,
			workflow: listFixtureStatus(model.IssueWorkflowStatusDone)},
		{seq: 2, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "still todo", author: "alice",
			updated: now.Add(time.Second), created: now,
			workflow: listFixtureStatus(model.IssueWorkflowStatusTodo)},
		{seq: 3, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "no meta", author: "alice",
			updated: now.Add(2 * time.Second), created: now},
	})

	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Order("sequence_number").Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}
	for _, issue := range issues {
		rec := &model.IssueRecommendation{
			IssueID:   issue.ID,
			ProjectID: project.ID,
			Reason:    "close me",
			Priority:  model.IssueRecommendationPriorityMedium,
			CreatedBy: user.ID,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := svc.db.Create(rec).Error; err != nil {
			t.Fatalf("seed recommendation: %v", err)
		}
		dep := &model.RecommendationDependency{
			IssueID:    issue.ID,
			DepIssueID: issue.ID,
			Position:   0,
			CreatedAt:  now,
		}
		if err := svc.db.Create(dep).Error; err != nil {
			t.Fatalf("seed recommendation dep: %v", err)
		}
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, []IssueBatchCloseItemInput{
		batchCloseItem(issues[0].ID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(issues[1].ID, api.IssueBatchCloseItemStateReasonNotPlanned),
		batchCloseItem(issues[2].ID, api.IssueBatchCloseItemStateReasonNotPlanned),
	}, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Total != 3 || resp.Closed != 3 || resp.Invalid != 0 || resp.Failed != 0 || resp.Ready != 0 {
		t.Fatalf("unexpected batch close result: %+v", resp)
	}
	// items 顺序与请求一致，state_reason 回显请求值。
	for i, wantReason := range []string{"completed", "not_planned", "not_planned"} {
		item := resp.Items[i]
		if item.IssueId != issues[i].ID || item.Status != "closed" || string(item.StateReason) != wantReason {
			t.Fatalf("item %d mismatch: %+v", i, item)
		}
		if item.Error != nil {
			t.Fatalf("closed item must not carry error: %+v", item)
		}
	}

	var open int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateOpen).Count(&open).Error; err != nil {
		t.Fatalf("count open: %v", err)
	}
	if open != 0 {
		t.Fatalf("expected no open issues, got %d", open)
	}
	// state_reason 逐条落库。
	var reloaded []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Order("sequence_number").Find(&reloaded).Error; err != nil {
		t.Fatalf("reload issues: %v", err)
	}
	wantReasons := []string{"completed", "not_planned", "not_planned"}
	for i, got := range reloaded {
		if got.State != model.IssueStateClosed || got.StateReason != wantReasons[i] {
			t.Fatalf("issue %d: expected closed/%s, got %+v", i, wantReasons[i], got)
		}
	}
	var recs int64
	if err := svc.db.Model(&model.IssueRecommendation{}).Where("project_id = ?", project.ID).Count(&recs).Error; err != nil {
		t.Fatalf("count recs: %v", err)
	}
	if recs != 0 {
		t.Fatalf("expected recommendations deleted, got %d", recs)
	}
	var deps int64
	if err := svc.db.Model(&model.RecommendationDependency{}).Count(&deps).Error; err != nil {
		t.Fatalf("count deps: %v", err)
	}
	if deps != 0 {
		t.Fatalf("expected recommendation deps deleted, got %d", deps)
	}
}

// INT-246：dry_run 只做逐条校验（status 仅 ready/invalid），不写库、不调 GitHub。
func TestIssueServiceBatchCloseIssues_DryRunDoesNotWrite(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 100, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "internal open", author: "alice", updated: now, created: now},
	})
	var internal []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Find(&internal).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}

	fake := &fakeIssueGitHubClient{}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, 1, fake)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, []IssueBatchCloseItemInput{
		batchCloseItem(internal[0].ID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(metas[0].IssueID, api.IssueBatchCloseItemStateReasonNotPlanned),
		batchCloseItem("00000000-0000-0000-0000-000000000009", api.IssueBatchCloseItemStateReasonCompleted),
	}, true)
	if err != nil {
		t.Fatalf("batch close dry run: %v", err)
	}
	if resp.Ready != 2 || resp.Invalid != 1 || resp.Closed != 0 || resp.Failed != 0 || resp.Total != 3 {
		t.Fatalf("unexpected dry run result: %+v", resp)
	}
	if resp.Items[0].Status != "ready" || resp.Items[1].Status != "ready" || resp.Items[2].Status != "invalid" {
		t.Fatalf("unexpected dry run statuses: %+v", resp.Items)
	}
	if got := len(fake.recordedUpdateIssueCalls()); got != 0 {
		t.Fatalf("dry run must not PATCH GitHub, got %d calls", got)
	}
	var open int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateOpen).Count(&open).Error; err != nil {
		t.Fatalf("count open: %v", err)
	}
	if open != 2 {
		t.Fatalf("dry run must not write db, got %d open issues", open)
	}
}

// INT-246：预览与提交走同一逐条校验函数，结论一致——ready 的提交后关闭，
// invalid 的两次文案逐字相同且不写库。
func TestIssueServiceBatchCloseIssues_DryRunThenCommitConsistent(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "closable", author: "alice", updated: now, created: now},
		{seq: 2, source: model.IssueSourceInternal, state: model.IssueStateClosed,
			title: "already closed", author: "alice", updated: now, created: now},
	})
	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Order("sequence_number").Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}
	unknown := "00000000-0000-0000-0000-000000000009"
	items := []IssueBatchCloseItemInput{
		batchCloseItem(issues[0].ID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(issues[1].ID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(unknown, api.IssueBatchCloseItemStateReasonCompleted),
	}

	preview, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if preview.Ready != 1 || preview.Invalid != 2 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if preview.Items[1].Error == nil || *preview.Items[1].Error != errBatchCloseNotOpen.Error() {
		t.Fatalf("expected not-open copy for closed issue, got %+v", preview.Items[1])
	}
	if preview.Items[2].Error == nil || *preview.Items[2].Error != errBatchCloseInvalidTarget.Error() {
		t.Fatalf("expected uniform missing-target copy, got %+v", preview.Items[2])
	}

	commit, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if commit.Closed != 1 || commit.Invalid != 2 || commit.Failed != 0 {
		t.Fatalf("unexpected commit: %+v", commit)
	}
	for i := range items {
		if commit.Items[i].Status == "closed" {
			continue
		}
		if commit.Items[i].Error == nil || preview.Items[i].Error == nil ||
			*commit.Items[i].Error != *preview.Items[i].Error {
			t.Fatalf("preview/commit conclusion diverged for item %d: preview=%+v commit=%+v", i, preview.Items[i], commit.Items[i])
		}
	}
	var reloaded model.Issue
	if err := svc.db.Where("id = ?", issues[1].ID).First(&reloaded).Error; err != nil {
		t.Fatalf("reload closed issue: %v", err)
	}
	// invalid 条目不写库：updated_at 仍为播种值（提交若触碰会刷新该列）。
	if !reloaded.UpdatedAt.Equal(issues[1].UpdatedAt) {
		t.Fatalf("invalid item must not be written, got %+v", reloaded)
	}
}

// INT-246：逐条按当前用户校验项目归属——他人项目的 issue 与不存在的 issue
// 统一 invalid 文案，不泄露存在性，也不让整批 4xx。
func TestIssueServiceBatchCloseIssues_CrossProjectAndNoAccessStayInvalid(t *testing.T) {
	svc := setupTestServices(t)
	userA := createTestUser(t, svc.db, "user-a")
	userB := createTestUser(t, svc.db, "user-b")
	projectA := createTestProject(t, svc.db, userA.ID)
	projectB := createTestProject(t, svc.db, userB.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, projectA.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "mine", author: "alice", updated: now, created: now},
	})
	seedListFixtureIssues(t, svc, projectB.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "theirs", author: "bob", updated: now, created: now},
	})
	var issueA, issueB model.Issue
	if err := svc.db.Where("project_id = ?", projectA.ID).First(&issueA).Error; err != nil {
		t.Fatalf("load issue A: %v", err)
	}
	if err := svc.db.Where("project_id = ?", projectB.ID).First(&issueB).Error; err != nil {
		t.Fatalf("load issue B: %v", err)
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), userA.ID, []IssueBatchCloseItemInput{
		batchCloseItem(issueA.ID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(issueB.ID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem("00000000-0000-0000-0000-000000000009", api.IssueBatchCloseItemStateReasonCompleted),
	}, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Closed != 1 || resp.Invalid != 2 {
		t.Fatalf("unexpected result: %+v", resp)
	}
	if resp.Items[0].Status != "closed" {
		t.Fatalf("own project issue should close, got %+v", resp.Items[0])
	}
	// 跨项目与不存在统一文案（不泄露存在性），且带回自己项目的名称/引用。
	if resp.Items[1].Error == nil || resp.Items[2].Error == nil ||
		*resp.Items[1].Error != *resp.Items[2].Error ||
		*resp.Items[1].Error != errBatchCloseInvalidTarget.Error() {
		t.Fatalf("expected uniform invalid copy, got %+v / %+v", resp.Items[1], resp.Items[2])
	}
	if resp.Items[0].ProjectName == nil || *resp.Items[0].ProjectName != projectA.Name {
		t.Fatalf("expected project name on closed item, got %+v", resp.Items[0])
	}
	if resp.Items[0].Reference == nil || *resp.Items[0].Reference != "INT-1" {
		t.Fatalf("expected INT-1 reference, got %+v", resp.Items[0])
	}

	var stillOpen int64
	if err := svc.db.Model(&model.Issue{}).Where("id = ? AND state = ?", issueB.ID, model.IssueStateOpen).Count(&stillOpen).Error; err != nil {
		t.Fatalf("count issue B: %v", err)
	}
	if stillOpen != 1 {
		t.Fatalf("other user's issue must stay untouched")
	}
}

// INT-246：items 按 issue_id 去重，同一 id 以最后一行为准；去重后条数才计入
// 上限——201 条原始行去重后 1 条不触发 41201。
func TestIssueServiceBatchCloseIssues_DedupLastWinsAndCountsAfterDedup(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "dup target", author: "alice", updated: now, created: now},
	})
	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}

	raw := make([]IssueBatchCloseItemInput, 0, 201)
	for i := 0; i < 201; i++ {
		raw = append(raw, batchCloseItem(issues[0].ID, api.IssueBatchCloseItemStateReasonCompleted))
	}
	raw[200] = batchCloseItem(issues[0].ID, api.IssueBatchCloseItemStateReasonNotPlanned)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, raw, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Total != 1 || resp.Closed != 1 || len(resp.Items) != 1 {
		t.Fatalf("expected single deduped item, got %+v", resp)
	}
	if string(resp.Items[0].StateReason) != "not_planned" {
		t.Fatalf("last row must win, got %+v", resp.Items[0])
	}
	var got model.Issue
	if err := svc.db.Where("id = ?", issues[0].ID).First(&got).Error; err != nil {
		t.Fatalf("reload issue: %v", err)
	}
	if got.StateReason != "not_planned" {
		t.Fatalf("expected not_planned written, got %+v", got)
	}
}

// INT-246：issue_id 归一——UUID 大小写不敏感，去首尾空白与转小写后同一 id
// 不能当成两条（直接调 API 的调用方传大写时也要能命中并保留 last-wins）。
func TestIssueServiceBatchCloseIssues_NormalizesIssueIDs(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "case target", author: "alice", updated: now, created: now},
	})
	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}
	upper := strings.ToUpper(issues[0].ID)
	items := []IssueBatchCloseItemInput{
		batchCloseItem("  "+upper+"  ", api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(issues[0].ID, api.IssueBatchCloseItemStateReasonNotPlanned),
	}

	// dry_run 也必须认这条 id，否则预览会把它判成 invalid
	preview, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if preview.Total != 1 || preview.Ready != 1 {
		t.Fatalf("expected 1 deduped ready item, got %+v", preview)
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Total != 1 || resp.Closed != 1 {
		t.Fatalf("expected single closed item, got %+v", resp)
	}
	if string(resp.Items[0].StateReason) != "not_planned" {
		t.Fatalf("last row must win, got %+v", resp.Items[0])
	}
	if resp.Items[0].IssueId != issues[0].ID {
		t.Fatalf("issue_id must be normalized to the stored uuid, got %q", resp.Items[0].IssueId)
	}
}

// sharedConcurrencyProbe 记录跨项目共享的在途 PATCH 数与峰值（INT-246 全局闸门）。
type sharedConcurrencyProbe struct {
	inflight atomic.Int32
	max      atomic.Int32
}

// probedGitHubClient 在 fake 之上统计共享的瞬时并发，用于验证跨项目的全局上限。
type probedGitHubClient struct {
	*fakeIssueGitHubClient
	probe *sharedConcurrencyProbe
}

func (c probedGitHubClient) UpdateIssue(ctx context.Context, issueNumber int, req ghclient.UpdateIssueRequest) (*ghclient.Issue, error) {
	inFlight := c.probe.inflight.Add(1)
	defer c.probe.inflight.Add(-1)
	for {
		old := c.probe.max.Load()
		if inFlight <= old || c.probe.max.CompareAndSwap(old, inFlight) {
			break
		}
	}
	return c.fakeIssueGitHubClient.UpdateIssue(ctx, issueNumber, req)
}

// INT-246：项目组之间并发派发，但整批在途 PATCH 受 batchCloseGitHubGlobalConcurrency
// 全局闸门约束——组内并发 × 项目数不能放大成几十上百条同时在途的请求。
func TestIssueServiceBatchCloseIssues_GlobalInFlightCap(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")

	const projects = 6
	const perProject = 4
	probe := &sharedConcurrencyProbe{}
	fakes := make(map[string]probedGitHubClient, projects)
	items := make([]IssueBatchCloseItemInput, 0, projects*perProject)
	total := 0
	for i := 0; i < projects; i++ {
		owner := fmt.Sprintf("owner-%d", i)
		project := createTestProject(t, svc.db, user.ID, func(p *model.Project) { p.GithubOwner = owner })
		fake := &fakeIssueGitHubClient{updateIssueDelay: 15 * time.Millisecond}
		fakes[owner] = probedGitHubClient{fakeIssueGitHubClient: fake, probe: probe}
		metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, perProject, fake)
		for _, m := range metas {
			items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
		}
		total += len(metas)
	}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fakes[owner]
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	// 本用例只钉全局在途上限：测试用的 shared-cache SQLite 在并发落地时偶发
	// SQLITE_LOCKED（不触发 busy_timeout），个别条目会按「结果未确认」计入
	// failed；逐条成功与文案由 GitHubClosesConcurrently 等用例覆盖。
	if resp.Invalid != 0 || resp.Closed+resp.Failed != total {
		t.Fatalf("unexpected batch close result: invalid=%d closed=%d failed=%d total=%d",
			resp.Invalid, resp.Closed, resp.Failed, total)
	}
	peak := probe.max.Load()
	if peak < 2 {
		t.Fatalf("expected cross-project concurrency, peak=%d", peak)
	}
	if peak > int32(batchCloseGitHubGlobalConcurrency) {
		t.Fatalf("in-flight PATCH exceeded global cap: peak=%d cap=%d", peak, batchCloseGitHubGlobalConcurrency)
	}
}

// INT-246：去重后超过 batchCloseDoneMaxIssues 整批 41201，一条都不关。
func TestIssueServiceBatchCloseIssues_TooManyAfterDedup(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	base := listFixtureTime(1)
	seeds := make([]listFixtureIssue, 0, 201)
	for i := 1; i <= 201; i++ {
		seeds = append(seeds, listFixtureIssue{
			seq: i, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: fmt.Sprintf("open %d", i), author: "bulk",
			updated: base.Add(time.Duration(i) * time.Minute), created: base,
		})
	}
	seedListFixtureIssues(t, svc, project.ID, seeds)

	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Order("sequence_number").Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}
	items := make([]IssueBatchCloseItemInput, 0, 201)
	for _, issue := range issues {
		items = append(items, batchCloseItem(issue.ID, api.IssueBatchCloseItemStateReasonCompleted))
	}

	_, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	var appErr *errs.AppError
	if !errors.As(err, &appErr) || appErr.Code != errs.ErrBatchCloseTooMany.Code {
		t.Fatalf("expected ErrBatchCloseTooMany, got %v", err)
	}
	var closed int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateClosed).Count(&closed).Error; err != nil {
		t.Fatalf("count closed: %v", err)
	}
	if closed != 0 {
		t.Fatalf("over-limit batch must not close anything, got %d closed", closed)
	}
}

// INT-246：空 items、空 issue_id 与非法 state_reason 整批 400。
func TestIssueServiceBatchCloseIssues_RejectsInvalidParams(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	issue := createTestIssue(t, svc.db, project.ID)

	cases := []struct {
		name  string
		items []IssueBatchCloseItemInput
	}{
		{"empty items", nil},
		{"blank issue id", []IssueBatchCloseItemInput{batchCloseItem("  ", api.IssueBatchCloseItemStateReasonCompleted)}},
		{"bad reason reopened", []IssueBatchCloseItemInput{batchCloseItem(issue.ID, "reopened")}},
		{"bad reason empty", []IssueBatchCloseItemInput{batchCloseItem(issue.ID, "")}},
		{"one bad row poisons batch", []IssueBatchCloseItemInput{
			batchCloseItem(issue.ID, api.IssueBatchCloseItemStateReasonCompleted),
			batchCloseItem(issue.ID, "reopened"),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, tc.items, false)
			var appErr *errs.AppError
			if !errors.As(err, &appErr) || appErr.Code != errs.ErrInvalidParams.Code {
				t.Fatalf("expected ErrInvalidParams, got %v", err)
			}
		})
	}
}

// INT-246：GitHub 来源按条以各自的 state_reason PATCH 并写回本地。
func TestIssueServiceBatchCloseIssues_GitHubWritesPerItemReason(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	fake := &fakeIssueGitHubClient{}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, 2, fake)
	// fake 关闭响应按条回显各自的 state_reason（本地行镜像远端响应）。
	wantReason := map[int]string{metas[0].Number: "completed", metas[1].Number: "not_planned"}
	for _, m := range metas {
		fake.updatedIssuesByNumber[m.Number].StateReason = stringPtr(wantReason[m.Number])
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, []IssueBatchCloseItemInput{
		batchCloseItem(metas[0].IssueID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(metas[1].IssueID, api.IssueBatchCloseItemStateReasonNotPlanned),
	}, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Closed != 2 || resp.Failed != 0 {
		t.Fatalf("unexpected result: %+v", resp)
	}
	calls := fake.recordedUpdateIssueCalls()
	if len(calls) != 2 {
		t.Fatalf("expected one PATCH per issue, got %d", len(calls))
	}
	for _, call := range calls {
		if call.State != "closed" || call.StateReason != wantReason[call.IssueNumber] {
			t.Fatalf("unexpected update call for %d: %+v", call.IssueNumber, call)
		}
	}
	for _, m := range metas {
		var got model.Issue
		if err := svc.db.Where("id = ?", m.IssueID).First(&got).Error; err != nil {
			t.Fatalf("reload issue: %v", err)
		}
		if got.State != model.IssueStateClosed || got.StateReason != wantReason[m.Number] {
			t.Fatalf("expected closed/%s locally, got %+v", wantReason[m.Number], got)
		}
	}
}

func TestIssueServiceBatchCloseIssues_GitHubClosesConcurrently(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 200
	const delay = 20 * time.Millisecond
	fake := &fakeIssueGitHubClient{updateIssueDelay: delay}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	items := make([]IssueBatchCloseItemInput, 0, n)
	for _, m := range metas {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Total != n || resp.Closed != n || resp.Failed != 0 {
		t.Fatalf("unexpected batch close result: %+v", resp)
	}
	if got := len(fake.recordedUpdateIssueCalls()); got != n {
		t.Fatalf("expected %d github updates, got %d", n, got)
	}
	// 只断言并发度（INT-185）：墙钟对比对负载敏感，改为看 UpdateIssue 瞬时
	// 并发峰值是否达到 worker 池的水平。
	if maxConcurrent := atomic.LoadInt32(&fake.updateIssueMax); maxConcurrent < batchCloseGitHubConcurrency {
		t.Fatalf("expected concurrent UpdateIssue up to %d, max=%d", batchCloseGitHubConcurrency, maxConcurrent)
	}
}

func TestIssueServiceBatchCloseIssues_CancelStopsLaterGitHubUpdates(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 20
	// 确定性同步（INT-185）：worker 阻塞在 onUpdateIssue 钩子时仍占用
	// semaphore 槽位，用 started/release 两个通道精确钉住「第一波全部进入
	// PATCH、尚未返回」的时刻，不依赖墙钟窗口。
	started := make(chan struct{}, n)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHooks := func() { releaseOnce.Do(func() { close(release) }) }
	fake := &fakeIssueGitHubClient{}
	fake.onUpdateIssue = func(_ context.Context, _ int) {
		started <- struct{}{}
		<-release
	}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	items := make([]IssueBatchCloseItemInput, 0, n)
	for _, m := range metas {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type outcome struct {
		resp *IssueBatchCloseResult
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := svc.issueService.BatchCloseIssues(ctx, user.ID, items, false)
		done <- outcome{resp: resp, err: err}
	}()

	// 失败路径（如等 started 超时 t.Fatal）也要先取消批次再放行钩子里的
	// worker，让批次 goroutine 有界退出，不把阻塞在钩子上的 goroutine 拖到
	// 测试结束之后继续碰共享的测试 DB。
	batchExited := false
	t.Cleanup(func() {
		cancel()
		releaseHooks()
		if batchExited {
			return
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	// 第一波全部进入 PATCH（占满全部槽位）后取消：在途请求经 WithoutCancel +
	// 独立超时不受整批取消影响，必须继续走完并落库；未开始的项不再发请求。
	for i := 0; i < batchCloseGitHubConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("UpdateIssue never reached concurrency")
		}
	}
	cancel()
	releaseHooks()

	got := <-done
	batchExited = true
	if got.err != nil {
		t.Fatalf("batch close: %v", got.err)
	}

	if got.resp.Closed != batchCloseGitHubConcurrency {
		t.Fatalf("expected in-flight %d closes to persist, got Closed=%d", batchCloseGitHubConcurrency, got.resp.Closed)
	}
	if got.resp.Failed != n-batchCloseGitHubConcurrency {
		t.Fatalf("expected %d never-started failures, got %+v", n-batchCloseGitHubConcurrency, got.resp)
	}
	for _, item := range got.resp.Items {
		if item.Status == "closed" {
			continue
		}
		// 未开始的项必须是「未开始关闭」语义，不能是「结果未确认」。
		if item.Error == nil || *item.Error != "请求已取消或超时，未继续关闭" {
			t.Fatalf("expected never-started copy for %s, got %+v", item.IssueId, item)
		}
	}

	calls := len(fake.recordedUpdateIssueCalls())
	if calls != batchCloseGitHubConcurrency {
		t.Fatalf("expected calls to stop at the first wave, got %d", calls)
	}

	var stillOpen int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateOpen).Count(&stillOpen).Error; err != nil {
		t.Fatalf("count open: %v", err)
	}
	if stillOpen != n-batchCloseGitHubConcurrency {
		t.Fatalf("expected exactly %d github issues to stay open after cancel, got %d", n-batchCloseGitHubConcurrency, stillOpen)
	}
	var closed int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateClosed).Count(&closed).Error; err != nil {
		t.Fatalf("count closed: %v", err)
	}
	if closed != batchCloseGitHubConcurrency {
		t.Fatalf("expected %d in-flight closes to land in db, got %d", batchCloseGitHubConcurrency, closed)
	}
}

// INT-246：GitHub 熔断按项目分组生效——A 组整仓级 404 熔断不连坐 B 组，
// B 组照常派发并全部关闭。
func TestIssueServiceBatchCloseIssues_GitHubAbortIsolatedPerProject(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	projectA := createTestProject(t, svc.db, user.ID, func(p *model.Project) { p.GithubOwner = "owner-a" })
	projectB := createTestProject(t, svc.db, user.ID, func(p *model.Project) { p.GithubOwner = "owner-b" })

	// A 项目：仓库探测证实不可见（整仓级熔断）；B 项目：正常关闭。
	notFound := &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	fakeA := &fakeIssueGitHubClient{}
	fakeB := &fakeIssueGitHubClient{}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		if owner == "owner-a" {
			return fakeA
		}
		return fakeB
	}
	// A 组多于并发度（10 > 4）：并发触发的 PATCH 至多并发度条，熔断截断后
	// callsA < 10 才是稳定不变量（并发首波恰好 4 条不算截断失效）。
	metasA := seedGitHubOpenIssuesForBatchClose(t, svc, projectA.ID, 10, fakeA)
	errsByNumber := make(map[int]error, len(metasA))
	for _, m := range metasA {
		errsByNumber[m.Number] = notFound
	}
	fakeA.updateIssueErrs = errsByNumber
	fakeA.fetchRepositoryErr = notFound
	metasB := seedGitHubOpenIssuesForBatchClose(t, svc, projectB.ID, 3, fakeB)

	items := make([]IssueBatchCloseItemInput, 0, len(metasA)+len(metasB))
	for _, m := range metasA {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}
	for _, m := range metasB {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonNotPlanned))
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Closed != len(metasB) || resp.Failed != len(metasA) {
		t.Fatalf("expected A failed + B closed, got %+v", resp)
	}
	for i, item := range resp.Items {
		if i < len(metasA) {
			// 首个触发项回报「请检查…」，熔断后未派发项回报「未尝试」。
			if item.Status != "failed" || item.Error == nil ||
				(*item.Error != "仓库不可见或已禁用 Issue，请检查 token 授权与仓库可见性" &&
					*item.Error != "仓库不可见或已禁用 Issue，未尝试关闭") {
				t.Fatalf("project A item must fail with repo-gone copy, got %+v", item)
			}
			continue
		}
		if item.Status != "closed" || string(item.StateReason) != "not_planned" {
			t.Fatalf("project B item must close with its own reason, got %+v", item)
		}
	}
	// A 组熔断截断派发，B 组不受影响、全部派发。
	if callsA := len(fakeA.recordedUpdateIssueCalls()); callsA > batchCloseGitHubConcurrency || callsA >= len(metasA) {
		t.Fatalf("project A dispatch must be cut short, got %d calls", callsA)
	}
	if callsB := len(fakeB.recordedUpdateIssueCalls()); callsB != len(metasB) {
		t.Fatalf("project B must dispatch all items, got %d calls", callsB)
	}
	var closedB int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", projectB.ID, model.IssueStateClosed).Count(&closedB).Error; err != nil {
		t.Fatalf("count closed B: %v", err)
	}
	if closedB != int64(len(metasB)) {
		t.Fatalf("expected %d closed in project B, got %d", len(metasB), closedB)
	}
}

// INT-185：Acquire 成功不等于 worker 已调度——批次取消后、PATCH 开始前的
// worker 必须直接放弃，不再发新请求（WithoutCancel 只豁免已在途的请求）。
func TestCloseOneGitHubIssue_SkipsPatchWhenBatchCanceled(t *testing.T) {
	fake := &fakeIssueGitHubClient{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 批次已取消

	results := make(chan githubCloseNetResult, 1)
	work := &batchCloseWork{
		issue: &model.Issue{Source: model.IssueSourceGitHub, GitHubMeta: &model.IssueGitHubMeta{Number: 7}},
	}
	closeOneGitHubIssue(ctx, fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, nil, nil, nil)

	res := <-results
	if res.err == nil || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("expected canceled err, got %+v", res.err)
	}
	if got := batchCloseItemError(res.err); got != "请求已取消或超时，未继续关闭" {
		t.Fatalf("expected never-started copy, got %q", got)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls != 0 {
		t.Fatalf("canceled batch must not dispatch PATCH, got %d calls", calls)
	}
}

// INT-185：命中首个限流即熔断——剩余项不再派发，逐条记「未尝试」。
// 钩子门控与 CancelStopsLater 同构：4 个 worker 全部进入 PATCH 后统一放行，
// 每个被放行 worker 都必经 trip（全部命中限流），且每个触发 worker 都在释放
// 槽位前幂等 cancel（INT-191 R1），因此 calls==4 与文案分布是确定性事实。
// 在途请求经 WithoutCancel 落库的语义由 CancelStopsLater 覆盖。
func TestIssueServiceBatchCloseIssues_RateLimitStopsRemainingDispatch(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 20
	started := make(chan struct{}, n)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHooks := func() { releaseOnce.Do(func() { close(release) }) }
	fake := &fakeIssueGitHubClient{}
	fake.onUpdateIssue = func(_ context.Context, _ int) {
		started <- struct{}{}
		<-release
	}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.RateLimitError{Message: "API rate limit exceeded for 1.2.3.4."}
	}
	fake.updateIssueErrs = errsByNumber
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := make([]IssueBatchCloseItemInput, 0, n)
	for _, m := range metas {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		resp *IssueBatchCloseResult
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := svc.issueService.BatchCloseIssues(ctx, user.ID, items, false)
		done <- outcome{resp: resp, err: err}
	}()
	batchExited := false
	t.Cleanup(func() {
		cancel()
		releaseHooks()
		if batchExited {
			return
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	for i := 0; i < batchCloseGitHubConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("UpdateIssue never reached concurrency")
		}
	}
	releaseHooks()

	got := <-done
	batchExited = true
	if got.err != nil {
		t.Fatalf("batch close: %v", got.err)
	}
	resp := got.resp
	if calls := len(fake.recordedUpdateIssueCalls()); calls != batchCloseGitHubConcurrency {
		t.Fatalf("expected dispatch to stop at first wave, got %d calls", calls)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	copies := batchCloseErrorCopies(resp)
	if copies[batchCloseGitHubRateLimitText] != batchCloseGitHubConcurrency ||
		copies[batchCloseGitHubRateLimitRemainingText] != n-batchCloseGitHubConcurrency {
		t.Fatalf("expected %d limited + %d remaining, got %v", batchCloseGitHubConcurrency, n-batchCloseGitHubConcurrency, copies)
	}
	var closed int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateClosed).Count(&closed).Error; err != nil {
		t.Fatalf("count closed: %v", err)
	}
	if closed != 0 {
		t.Fatalf("rate-limited closes must not persist, got %d", closed)
	}
}

// INT-191：认证失败（401）与无权限（非限流 403）纳入熔断——剩余项不再派发，
// 触发项与未派发项按类别区分文案。钩子门控与 RateLimitStopsRemainingDispatch
// 同构：4 个 worker 全部进入 PATCH 后统一放行，且每个触发 worker 都在释放槽
// 位前幂等 cancel（INT-191 R1），calls==并发度与文案分布是确定性事实。
// 文案在这里逐字断言，锁死稳定性（前端按文案分组去重）。
func TestIssueServiceBatchCloseIssues_AuthFailureStopsRemainingDispatch(t *testing.T) {
	const n = 20
	cases := []struct {
		name      string
		patchErr  error
		itemText  string
		remaining string
	}{
		{
			name:      "401 trips with auth copy",
			patchErr:  &gh.ErrorResponse{Message: "Bad credentials", Response: &http.Response{StatusCode: http.StatusUnauthorized}},
			itemText:  "更新 GitHub Issue 失败：GitHub 认证失败，请检查凭证",
			remaining: "GitHub 认证失败，未尝试关闭",
		},
		{
			name:      "non-ratelimit 403 trips with forbidden copy",
			patchErr:  &gh.ErrorResponse{Message: "Repository request blocked", Response: &http.Response{StatusCode: http.StatusForbidden}},
			itemText:  "更新 GitHub Issue 失败：GitHub 仓库无权限或访问受限，请检查授权",
			remaining: "GitHub 仓库无权限或访问受限，未尝试关闭",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := setupTestServices(t)
			user := createTestUser(t, svc.db, "user-1")
			project := createTestProject(t, svc.db, user.ID)

			started := make(chan struct{}, n)
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseHooks := func() { releaseOnce.Do(func() { close(release) }) }
			fake := &fakeIssueGitHubClient{}
			fake.onUpdateIssue = func(_ context.Context, _ int) {
				started <- struct{}{}
				<-release
			}
			metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
			errsByNumber := make(map[int]error, n)
			for _, m := range metas {
				errsByNumber[m.Number] = tc.patchErr
			}
			fake.updateIssueErrs = errsByNumber
			svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
				return fake
			}
			items := make([]IssueBatchCloseItemInput, 0, n)
			for _, m := range metas {
				items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type outcome struct {
				resp *IssueBatchCloseResult
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				resp, err := svc.issueService.BatchCloseIssues(ctx, user.ID, items, false)
				done <- outcome{resp: resp, err: err}
			}()
			batchExited := false
			t.Cleanup(func() {
				cancel()
				releaseHooks()
				if batchExited {
					return
				}
				select {
				case <-done:
				case <-time.After(2 * time.Second):
				}
			})

			for i := 0; i < batchCloseGitHubConcurrency; i++ {
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("UpdateIssue never reached concurrency")
				}
			}
			releaseHooks()

			got := <-done
			batchExited = true
			if got.err != nil {
				t.Fatalf("batch close: %v", got.err)
			}
			resp := got.resp
			if calls := len(fake.recordedUpdateIssueCalls()); calls != batchCloseGitHubConcurrency {
				t.Fatalf("expected dispatch to stop at first wave, got %d calls", calls)
			}
			if resp.Closed != 0 || resp.Failed != n {
				t.Fatalf("unexpected result: %+v", resp)
			}
			copies := batchCloseErrorCopies(resp)
			if copies[tc.itemText] != batchCloseGitHubConcurrency || copies[tc.remaining] != n-batchCloseGitHubConcurrency {
				t.Fatalf("expected %d tripped + %d remaining, got %v", batchCloseGitHubConcurrency, n-batchCloseGitHubConcurrency, copies)
			}
			var closed int64
			if err := svc.db.Model(&model.Issue{}).Where("project_id = ? AND state = ?", project.ID, model.IssueStateClosed).Count(&closed).Error; err != nil {
				t.Fatalf("count closed: %v", err)
			}
			if closed != 0 {
				t.Fatalf("aborted closes must not persist, got %d", closed)
			}
		})
	}
}

// INT-198：探测不可定因（fake 未配置仓库响应，FetchRepository 按未实现报错）
// 时退回 INT-191 现状：404 不熔断，整批逐条 PATCH、逐条按规范化文案回报，
// 不出现「未尝试」类熔断文案。
func TestIssueServiceBatchCloseIssues_NotFoundDoesNotTripDispatch(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10 // 多于并发度，超发波次证明熔断未截断派发
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	}
	fake.updateIssueErrs = errsByNumber
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := make([]IssueBatchCloseItemInput, 0, n)
	for _, m := range metas {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls != n {
		t.Fatalf("404 must not trip dispatch, expected %d PATCH calls, got %d", n, calls)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	for _, item := range resp.Items {
		if item.Error == nil || *item.Error != "更新 GitHub Issue 失败：404 Not Found" {
			t.Fatalf("unexpected 404 copy for %s: %+v", item.IssueId, item)
		}
	}
}

// INT-198：探测仓库得 404（token 失去可见性/仓库已删或改名）——整仓级熔断，
// 触发项与未派发项按新类别文案回报，同一组只探测一次，派发不再超发。
func TestIssueServiceBatchCloseIssues_RepoGone404AbortsBatch(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	notFound := &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = notFound
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryErr = notFound
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("probe must run exactly once per batch, got %d", calls)
	}
	// fake 响应瞬时，首个 404 熔断后其余 worker 可能尚未发 PATCH：这里断言的
	// 不变量是派发被截断（不超过并发度、少于整批），而不是精确次数。
	if calls := len(fake.recordedUpdateIssueCalls()); calls > batchCloseGitHubConcurrency || calls >= n {
		t.Fatalf("repo-level 404 must cut dispatch short, got %d PATCH calls (batch %d)", calls, n)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	assertRepoGoneCopies(t, resp)
}

// INT-198：仓库可见但 has_issues=false（issues 被仓库设置禁用）——与仓库
// 404 同为整仓级，熔断且同一组只探测一次。
func TestIssueServiceBatchCloseIssues_IssuesDisabledProbeAbortsBatch(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryRepo = &ghclient.Repository{HasIssues: boolPtr(false)}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("probe must run exactly once per batch, got %d", calls)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls > batchCloseGitHubConcurrency || calls >= n {
		t.Fatalf("issues-disabled must cut dispatch short, got %d PATCH calls (batch %d)", calls, n)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	assertRepoGoneCopies(t, resp)
}

// INT-198：PATCH 410 探测证实仓库不可见（token 失去可见性）——与其他整仓级
// 成因一致熔断，同一组只探测一次。
func TestIssueServiceBatchCloseIssues_Gone410ProbeAbortsBatch(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Gone", Response: &http.Response{StatusCode: http.StatusGone}}
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryErr = &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("410 must probe exactly once, got %d probe calls", calls)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls > batchCloseGitHubConcurrency || calls >= n {
		t.Fatalf("repo-gone 410 must cut dispatch short, got %d PATCH calls (batch %d)", calls, n)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	assertRepoGoneCopies(t, resp)
}

// INT-198：PATCH 410 但仓库可见且开启 Issue（GitHub 对已删除的 Issue 同样
// 返回 410，官方文档口径）——单条成因，逐条回报「找不到该 Issue」，不熔断。
func TestIssueServiceBatchCloseIssues_Gone410SingleCauseReportsPerItem(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Gone", Response: &http.Response{StatusCode: http.StatusGone}}
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryRepo = &ghclient.Repository{HasIssues: boolPtr(true)}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("probe must run exactly once per batch, got %d", calls)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls != n {
		t.Fatalf("single-cause 410 must not trip dispatch, expected %d PATCH calls, got %d", n, calls)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	for _, item := range resp.Items {
		if item.Error == nil || *item.Error != batchCloseGitHubIssueNotFoundText {
			t.Fatalf("unexpected single-cause 410 copy for %s: %+v", item.IssueId, item)
		}
	}
}

// INT-198：真单条 404（仓库可见且开启 Issue，Issue 已转移/删除）——保持
// INT-191 逐条回报，文案改为指向单条成因，不再出现歧义的裸状态码。
func TestIssueServiceBatchCloseIssues_SingleCause404ReportsPerItem(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10 // 多于并发度，证明单条成因不熔断、派发不被截断
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryRepo = &ghclient.Repository{HasIssues: boolPtr(true)}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("probe must run exactly once per batch, got %d", calls)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls != n {
		t.Fatalf("single-cause 404 must not trip dispatch, expected %d PATCH calls, got %d", n, calls)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	for _, item := range resp.Items {
		if item.Error == nil || *item.Error != batchCloseGitHubIssueNotFoundText {
			t.Fatalf("unexpected single-cause 404 copy for %s: %+v", item.IssueId, item)
		}
	}
}

// INT-198：探测超时不可定因——退回现状逐条回报，不熔断。
func TestIssueServiceBatchCloseIssues_ProbeTimeoutFallsBackPerItem(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryErr = context.DeadlineExceeded
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("probe must run exactly once per batch, got %d", calls)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls != n {
		t.Fatalf("inconclusive probe must not trip dispatch, expected %d PATCH calls, got %d", n, calls)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	for _, item := range resp.Items {
		if item.Error == nil || *item.Error != "更新 GitHub Issue 失败：404 Not Found" {
			t.Fatalf("fallback copy must match INT-191 normalization for %s: %+v", item.IssueId, item)
		}
	}
}

// INT-198：探测遇限流——按已有限流类别熔断，触发项回报限流文案，未派发项
// 回报「未尝试」。
func TestIssueServiceBatchCloseIssues_ProbeRateLimitedAbortsBatch(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	const n = 10
	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, n, fake)
	errsByNumber := make(map[int]error, n)
	for _, m := range metas {
		errsByNumber[m.Number] = &gh.ErrorResponse{Message: "Not Found", Response: &http.Response{StatusCode: http.StatusNotFound}}
	}
	fake.updateIssueErrs = errsByNumber
	fake.fetchRepositoryErr = &gh.RateLimitError{Message: "API rate limit exceeded"}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if calls := fake.countFetchRepositoryCalls(); calls != 1 {
		t.Fatalf("probe must run exactly once per batch, got %d", calls)
	}
	if calls := len(fake.recordedUpdateIssueCalls()); calls > batchCloseGitHubConcurrency || calls >= n {
		t.Fatalf("probe rate limit must cut dispatch short, got %d PATCH calls (batch %d)", calls, n)
	}
	if resp.Closed != 0 || resp.Failed != n {
		t.Fatalf("unexpected result: %+v", resp)
	}
	copies := batchCloseErrorCopies(resp)
	if copies[batchCloseGitHubRateLimitText] == 0 || copies[batchCloseGitHubRateLimitRemainingText] == 0 {
		t.Fatalf("probe rate limit must report both rate-limit copies, got %v", copies)
	}
	for text := range copies {
		if text != batchCloseGitHubRateLimitText && text != batchCloseGitHubRateLimitRemainingText {
			t.Fatalf("unexpected copy under probe rate limit: %q", text)
		}
	}
}

// githubCloseItems 按 metas 顺序构造 completed 关闭条目。
func githubCloseItems(metas []model.IssueGitHubMeta) []IssueBatchCloseItemInput {
	items := make([]IssueBatchCloseItemInput, 0, len(metas))
	for _, m := range metas {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}
	return items
}

// assertRepoGoneCopies 断言仓库级熔断批次只出现触发项与未派发项两类固定文案。
// 共享字面量逐字写入断言（INT-198）：实现改文案时这里必须同步改，防止文案
// 漂移而测试仍然全绿。
func assertRepoGoneCopies(t *testing.T, resp *IssueBatchCloseResult) {
	t.Helper()
	triggered := "仓库不可见或已禁用 Issue，请检查 token 授权与仓库可见性"
	remaining := "仓库不可见或已禁用 Issue，未尝试关闭"
	copies := batchCloseErrorCopies(resp)
	if copies[triggered] == 0 || copies[remaining] == 0 {
		t.Fatalf("repo-gone abort must report both item and remaining copy, got %v", copies)
	}
	for text := range copies {
		if text != triggered && text != remaining {
			t.Fatalf("unexpected copy under repo-gone abort: %q", text)
		}
	}
}

// INT-185（复审 R3 审计）：GitHub 错误文案规范化——5xx 与传输错误按「结果
// 未确认」，4xx 按「<状态码> <Message>」输出且不含 URL/Issue 号；同类错误
// 逐字相同，前端按文案分组计数才有效。
func TestIssueServiceBatchCloseIssues_GitHubErrorCopyNormalization(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, 3, fake)
	ghResp := func(status int) *http.Response { return &http.Response{StatusCode: status} }
	fake.updateIssueErrs = map[int]error{
		metas[0].Number: &gh.ErrorResponse{Message: "Internal Server Error", Response: ghResp(http.StatusBadGateway)},
		metas[1].Number: &gh.ErrorResponse{Message: "Not Found", Response: ghResp(http.StatusNotFound)},
		metas[2].Number: &gh.ErrorResponse{Message: "Not Found", Response: ghResp(http.StatusNotFound)},
	}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Closed != 0 || resp.Failed != 3 {
		t.Fatalf("unexpected result: %+v", resp)
	}
	copies := batchCloseErrorCopies(resp)
	if got := copies["关闭结果未确认：GitHub 侧可能已关闭，请刷新查看"]; got != 1 {
		t.Fatalf("502 must be classified as unconfirmed once, got %d in %v", got, copies)
	}
	notFound := "更新 GitHub Issue 失败：404 Not Found"
	if got := copies[notFound]; got != 2 {
		t.Fatalf("identical 404 copies must dedupe to one group ×2, got %d in %v", got, copies)
	}
	if strings.Contains(notFound, "repos/") || strings.Contains(notFound, "https://") {
		t.Fatalf("normalized copy must not carry URL, got %q", notFound)
	}
}

// INT-185（复审 R3 审计）：传输错误（非 ErrorResponse）结果未知，按「结果
// 未确认」处理。
func TestClassifyGitHubCloseError(t *testing.T) {
	ghResp := func(status int) *http.Response { return &http.Response{StatusCode: status} }
	var unconfirmed *batchClosePatchUnconfirmedError
	if e := classifyGitHubCloseError(&gh.ErrorResponse{Message: "oops", Response: ghResp(http.StatusBadGateway)}); !errors.As(e, &unconfirmed) {
		t.Fatalf("5xx must be unconfirmed, got %v", e)
	}
	if e := classifyGitHubCloseError(errors.New("connection reset by peer")); !errors.As(e, &unconfirmed) {
		t.Fatalf("transport error must be unconfirmed, got %v", e)
	}
	if e := classifyGitHubCloseError(&gh.ErrorResponse{Response: ghResp(http.StatusNotFound)}); batchCloseItemError(e) != "更新 GitHub Issue 失败：404" {
		t.Fatalf("empty message must not leave trailing space, got %q", batchCloseItemError(e))
	}
}

// INT-185（复审 R4）：明细上限不能吞掉后续类别——先占满名额的类别之后，
// 新类别的样例仍要进明细（每类至少出现一次），同类第二条不再追加。该上限
// 逻辑由批量 internal-meta 与批量关闭共用（appendBatchFailureEntry）。
func TestAppendBatchFailureEntry_ReservesFirstOfEachCategoryPastCap(t *testing.T) {
	resp := &BatchCloseDoneIssuesResponse{Failures: make([]BatchCloseDoneIssueFailure, 0)}
	for i := 0; i < batchCloseDoneMaxFailures; i++ {
		appendBatchFailureEntry(resp, BatchCloseDoneIssueFailure{Id: fmt.Sprintf("id-%d", i), Error: errBatchCloseSkippedNotOpen.Error()})
	}
	appendBatchFailureEntry(resp, BatchCloseDoneIssueFailure{Id: "more-skip", Error: errBatchCloseSkippedNotOpen.Error()})
	if len(resp.Failures) != batchCloseDoneMaxFailures {
		t.Fatalf("same-category past cap must not append, got %d entries", len(resp.Failures))
	}
	limitErr := errs.New(errs.ErrGitHubAPI.Code, batchCloseGitHubRateLimitText)
	appendBatchFailureEntry(resp, BatchCloseDoneIssueFailure{Id: "rate-1", Error: limitErr.Message})
	appendBatchFailureEntry(resp, BatchCloseDoneIssueFailure{Id: "rate-2", Error: limitErr.Message})
	if len(resp.Failures) != batchCloseDoneMaxFailures+1 {
		t.Fatalf("new-category sample must append past cap exactly once, got %d", len(resp.Failures))
	}
	last := resp.Failures[len(resp.Failures)-1]
	if last.Id != "rate-1" || last.Error != batchCloseGitHubRateLimitText {
		t.Fatalf("expected rate-1 sample kept, got %+v", last)
	}
}

// INT-185（复审 R5）：派发阶段的 ctx err 按当时的熔断状态当场定死归因，
// drain 阶段不再重读全局标志——同一批次的失败原因不随 goroutine 时序漂移。
// INT-191：归因按触发类别取「未尝试」文案，限流/认证/权限各不相同。
func TestBatchCloseCancelErr_AttributedAtProductionTime(t *testing.T) {
	var trip atomic.Int32
	// 未熔断：保留原始 ctx err（batchCloseItemError 走「未开始」文案）。
	got := batchCloseCancelErr(context.DeadlineExceeded, &trip)
	if got != context.DeadlineExceeded {
		t.Fatalf("untripped flag must keep raw ctx err, got %v", got)
	}
	if batchCloseItemError(got) != "请求已取消或超时，未继续关闭" {
		t.Fatalf("unexpected copy: %q", batchCloseItemError(got))
	}
	// 熔断已触发：按触发类别当场归因为「未尝试」。
	trip.Store(int32(abortRateLimit))
	if batchCloseItemError(batchCloseCancelErr(context.DeadlineExceeded, &trip)) != batchCloseGitHubRateLimitRemainingText {
		t.Fatalf("tripped flag must attribute to rate limit remaining")
	}
	trip.Store(int32(abortAuth))
	if batchCloseItemError(batchCloseCancelErr(context.DeadlineExceeded, &trip)) != abortAuth.remainingText() {
		t.Fatalf("tripped flag must attribute to auth remaining")
	}
	trip.Store(int32(abortForbidden))
	if batchCloseItemError(batchCloseCancelErr(context.DeadlineExceeded, &trip)) != abortForbidden.remainingText() {
		t.Fatalf("tripped flag must attribute to forbidden remaining")
	}
	// nil 标志等价于未熔断。
	if got := batchCloseCancelErr(context.Canceled, nil); got != context.Canceled {
		t.Fatalf("nil flag must keep raw ctx err, got %v", got)
	}
}

// INT-185（复审 R7）：发 PATCH 前按 id 复核本地行仍 open——被并发方改出
// open 的行不发 PATCH、按「已跳过关闭」回报；复核出错也不发 PATCH（INT-246
// 起不再要求 done）。
func TestCloseOneGitHubIssue_GuardSkipsBeforePatch(t *testing.T) {
	work := &batchCloseWork{
		issue: &model.Issue{Source: model.IssueSourceGitHub, GitHubMeta: &model.IssueGitHubMeta{Number: 9}},
	}

	fake := &fakeIssueGitHubClient{}
	results := make(chan githubCloseNetResult, 1)
	closeOneGitHubIssue(context.Background(), fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, nil,
		func(ctx context.Context, id string) (bool, error) { return false, nil }, nil)
	res := <-results
	if res.err != errBatchCloseSkippedNotOpen {
		t.Fatalf("expected skipped-not-open, got %v", res.err)
	}
	if len(fake.recordedUpdateIssueCalls()) != 0 {
		t.Fatal("guard must stop the PATCH")
	}

	results = make(chan githubCloseNetResult, 1)
	closeOneGitHubIssue(context.Background(), fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, nil,
		func(ctx context.Context, id string) (bool, error) { return false, errors.New("db down") }, nil)
	res = <-results
	if res.err == nil || batchCloseItemError(res.err) != "复核本地状态失败，未关闭该项" {
		t.Fatalf("expected guard-failure copy, got %v", res.err)
	}
	if len(fake.recordedUpdateIssueCalls()) != 0 {
		t.Fatal("guard error must stop the PATCH")
	}

	// 守卫通过时照常发 PATCH。
	results = make(chan githubCloseNetResult, 1)
	closeOneGitHubIssue(context.Background(), fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, nil,
		func(ctx context.Context, id string) (bool, error) { return true, nil }, nil)
	res = <-results
	if res.err != nil {
		t.Fatalf("guard-passed item must PATCH, got err=%v", res.err)
	}
	if len(fake.recordedUpdateIssueCalls()) != 1 {
		t.Fatalf("expected exactly one PATCH, got %d", len(fake.recordedUpdateIssueCalls()))
	}

}

// INT-185（复审 R9/R10）：守卫真正执行时批次被取消/熔断——守卫因带
// batchCtx 返回 ctx err，要按「未开始/熔断类别」归因，不能误报为「复核本地
// 状态失败」。守卫阻塞到批次取消后才返回 ctx.Err()，保证进入守卫出错
// 分支而非顶部 batchCtx.Err() 提前返回（R10 Note：之前用例在调用前就
// cancel，guard 从未执行）。
func TestCloseOneGitHubIssue_GuardCtxCancelAttribution(t *testing.T) {
	work := &batchCloseWork{
		issue: &model.Issue{Source: model.IssueSourceGitHub, GitHubMeta: &model.IssueGitHubMeta{Number: 11}},
	}
	fake := &fakeIssueGitHubClient{}

	// 守卫执行中批次被取消（未熔断）：守卫返回 ctx.Canceled，按取消归因。
	batchCtx, cancel := context.WithCancel(context.Background())
	guardStarted := make(chan struct{})
	var trip atomic.Int32
	results := make(chan githubCloseNetResult, 1)
	go func() {
		closeOneGitHubIssue(batchCtx, fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, &trip,
			func(ctx context.Context, id string) (bool, error) {
				close(guardStarted)
				<-ctx.Done() // 阻塞到批次取消后返回 ctx err
				return false, ctx.Err()
			}, nil)
	}()
	<-guardStarted
	cancel()
	res := <-results
	if res.err == nil || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("guard ctx-cancel must attribute to cancellation (ctx err passthrough), got %v", res.err)
	}

	// 守卫执行中批次被限流熔断：守卫返回 DeadlineExceeded，归限流文案。
	batchCtx2, cancel2 := context.WithCancel(context.Background())
	guardStarted2 := make(chan struct{})
	var trip2 atomic.Int32
	trip2.Store(int32(abortRateLimit))
	results = make(chan githubCloseNetResult, 1)
	go func() {
		closeOneGitHubIssue(batchCtx2, fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, &trip2,
			func(ctx context.Context, id string) (bool, error) {
				close(guardStarted2)
				<-ctx.Done()
				return false, context.DeadlineExceeded
			}, nil)
	}()
	<-guardStarted2
	cancel2()
	res = <-results
	if res.err == nil || batchCloseItemError(res.err) != batchCloseGitHubRateLimitRemainingText {
		t.Fatalf("guard ctx-deadline under fuse must attribute to rate-limit, got %v", res.err)
	}
	if len(fake.recordedUpdateIssueCalls()) != 0 {
		t.Fatal("ctx-cancelled guard must never PATCH")
	}

	// 守卫通过但返回后批次才取消：走守卫后第二次 batchCtx.Err() 复核，
	// 按「未开始」计数不发 PATCH。
	batchCtx3, cancel3 := context.WithCancel(context.Background())
	guardReturned := make(chan struct{})
	var trip3 atomic.Int32
	results = make(chan githubCloseNetResult, 1)
	go func() {
		closeOneGitHubIssue(batchCtx3, fake, nil, work, ghclient.UpdateIssueRequest{}, results, nil, &trip3,
			func(ctx context.Context, id string) (bool, error) {
				close(guardReturned)
				<-ctx.Done() // 等批次取消后才返回 true，让第二次 ctx 复核命中
				return true, nil
			}, nil)
	}()
	<-guardReturned
	cancel3()
	res = <-results
	if res.err == nil || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("post-guard cancellation must attribute to cancellation, got %v", res.err)
	}
	if len(fake.recordedUpdateIssueCalls()) != 0 {
		t.Fatal("post-guard-cancelled item must never PATCH")
	}
}

// INT-246：混合来源批次——GitHub 项失败只影响自身，内部项照常关闭并按条
// 写入各自的 state_reason。
func TestIssueServiceBatchCloseIssues_MixedSourcesGitHubFailureKeepsInternalClosed(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "internal open", author: "alice", updated: now, created: now},
		{seq: 2, source: model.IssueSourceGitHub, state: model.IssueStateOpen,
			title: "github open", author: "alice",
			updated: now.Add(time.Second), created: now,
			gh: &listFixtureGHMeta{number: 42}},
	})

	fake := &fakeIssueGitHubClient{
		updateIssueErrs: map[int]error{42: errors.New("github down")},
	}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}

	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Order("sequence_number").Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}
	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, []IssueBatchCloseItemInput{
		batchCloseItem(issues[0].ID, api.IssueBatchCloseItemStateReasonNotPlanned),
		batchCloseItem(issues[1].ID, api.IssueBatchCloseItemStateReasonCompleted),
	}, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Total != 2 || resp.Closed != 1 || resp.Failed != 1 {
		t.Fatalf("unexpected batch close result: %+v", resp)
	}
	if resp.Items[0].Status != "closed" || resp.Items[1].Status != "failed" {
		t.Fatalf("unexpected statuses: %+v", resp.Items)
	}

	var internal model.Issue
	if err := svc.db.Where("project_id = ? AND source = ?", project.ID, model.IssueSourceInternal).First(&internal).Error; err != nil {
		t.Fatalf("load internal: %v", err)
	}
	if internal.State != model.IssueStateClosed || internal.StateReason != "not_planned" {
		t.Fatalf("internal should be closed with its own reason, got %+v", internal)
	}
	var github model.Issue
	if err := svc.db.Where("project_id = ? AND source = ?", project.ID, model.IssueSourceGitHub).First(&github).Error; err != nil {
		t.Fatalf("load github: %v", err)
	}
	if github.State != model.IssueStateOpen {
		t.Fatalf("failed github issue should stay open, got %+v", github)
	}
}

// INT-185：行在逐条校验之后、关闭事务之前被并发方关闭（已非 open）时，
// 不计入成功、不误删推荐，按 failed 逐条回报。
func TestIssueServiceBatchCloseIssues_InternalSkipsAlreadyClosed(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "open one", author: "alice", updated: now, created: now},
	})

	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	issue := issues[0]

	rec := &model.IssueRecommendation{
		IssueID: issue.ID, ProjectID: project.ID, Reason: "keep me",
		Priority: model.IssueRecommendationPriorityMedium, CreatedBy: user.ID,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := svc.db.Create(rec).Error; err != nil {
		t.Fatalf("seed recommendation: %v", err)
	}
	dep := &model.RecommendationDependency{IssueID: issue.ID, DepIssueID: issue.ID, Position: 0, CreatedAt: now}
	if err := svc.db.Create(dep).Error; err != nil {
		t.Fatalf("seed recommendation dep: %v", err)
	}

	// 模拟并发方提前关闭：行已非 open，事务内的 UPDATE 不应命中。
	closedAt := now.Add(time.Minute)
	if _, err := svc.issueRepo.BatchCloseInternalTx(svc.db, []repository.IssueCloseItem{{ID: issue.ID, StateReason: "completed"}}, closedAt); err != nil {
		t.Fatalf("pre-close issue: %v", err)
	}

	// 内存中的 issue 仍是校验时的 open 快照。
	work := &batchCloseWork{
		issueID: issue.ID, stateReason: "completed",
		status: batchCloseStatusReady, issue: &issues[0],
	}
	svc.issueService.closeInternalIssues(context.Background(), []*batchCloseWork{work})
	if work.status != batchCloseStatusFailed {
		t.Fatalf("expected failed, got %+v", work)
	}
	if work.errText != errBatchCloseSkippedNotOpen.Error() {
		t.Fatalf("unexpected failure copy: %q", work.errText)
	}

	var got model.Issue
	if err := svc.db.Where("id = ?", issue.ID).First(&got).Error; err != nil {
		t.Fatalf("reload issue: %v", err)
	}
	if got.State != model.IssueStateClosed || got.StateReason != "completed" {
		t.Fatalf("expected the concurrent close to stand, got %+v", got)
	}
	var recs, deps int64
	if err := svc.db.Model(&model.IssueRecommendation{}).Where("issue_id = ?", issue.ID).Count(&recs).Error; err != nil {
		t.Fatalf("count recs: %v", err)
	}
	if err := svc.db.Model(&model.RecommendationDependency{}).Where("issue_id = ?", issue.ID).Count(&deps).Error; err != nil {
		t.Fatalf("count deps: %v", err)
	}
	if recs != 1 || deps != 1 {
		t.Fatalf("expected recommendation to stay, got recs=%d deps=%d", recs, deps)
	}
}

// INT-185：取消文案分两类——未开始的取消与已发出 PATCH 的未确认结果。
func TestBatchCloseItemError_CancelCategories(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		if got := batchCloseItemError(err); got != "请求已取消或超时，未继续关闭" {
			t.Fatalf("never-started cancel copy, got %q", got)
		}
	}
	unconfirmed := &batchClosePatchUnconfirmedError{err: context.DeadlineExceeded}
	if got := batchCloseItemError(unconfirmed); got != "关闭结果未确认：GitHub 侧可能已关闭，请刷新查看" {
		t.Fatalf("unconfirmed copy, got %q", got)
	}
	if !errors.Is(unconfirmed, context.DeadlineExceeded) {
		t.Fatal("unconfirmed error must unwrap to the underlying ctx err")
	}
}

// INT-185：批量关闭识别 GitHub 限流，各类型命中与不命中各测一条。
func TestIsGitHubRateLimitError(t *testing.T) {
	resp := func(status int) *http.Response { return &http.Response{StatusCode: status} }
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"RateLimitError", &gh.RateLimitError{Message: "API rate limit exceeded for 1.2.3.4."}, true},
		{"AbuseRateLimitError", &gh.AbuseRateLimitError{
			Message:  "You have exceeded a secondary rate limit",
			Response: resp(http.StatusForbidden),
		}, true},
		{"ErrorResponse403RateLimitBody", &gh.ErrorResponse{
			Message:  "You have exceeded a secondary rate limit",
			Response: resp(http.StatusForbidden),
		}, true},
		{"ErrorResponse429RateLimitBody", &gh.ErrorResponse{
			Message:  "API rate limit exceeded",
			Response: resp(http.StatusTooManyRequests),
		}, true},
		// INT-185（复审 R13）：裸 429（空 body/无文案、网关自定义文案）也是权威
		// 限流信号，无需 body 含 rate limit 字样，否则不熔断会继续派发 PATCH。
		{"ErrorResponse429EmptyBody", &gh.ErrorResponse{
			Message:  "",
			Response: resp(http.StatusTooManyRequests),
		}, true},
		{"ErrorResponse429CustomGatewayBody", &gh.ErrorResponse{
			Message:  "request rejected by edge",
			Response: resp(http.StatusTooManyRequests),
		}, true},
		{"ErrorResponse403RateLimitRawBody", &gh.ErrorResponse{
			Message: "",
			Response: func() *http.Response {
				r := resp(http.StatusForbidden)
				r.Body = io.NopCloser(strings.NewReader(`{"message":"abuse detection mechanism triggered"}`))
				return r
			}(),
		}, true},
		{"ErrorResponse403OtherBody", &gh.ErrorResponse{
			Message:  "Repository request blocked",
			Response: resp(http.StatusForbidden),
		}, false},
		{"ErrorResponse500RateLimitBody", &gh.ErrorResponse{
			Message:  "rate limit",
			Response: resp(http.StatusInternalServerError),
		}, false},
		{"ErrorResponseNilHTTPResponse", &gh.ErrorResponse{Message: "rate limit"}, false},
		{"PlainError", errors.New("rate limit exceeded"), false},
	}
	for _, tc := range cases {
		if got := ghclient.IsRateLimitError(tc.err); got != tc.want {
			t.Errorf("%s: isGitHubRateLimitError=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// INT-191：整批性失败类别判定——限流（含限流文案 403、裸 429）归
// abortRateLimit，401 归 abortAuth，其余 403 归 abortForbidden；404、5xx、
// 传输错误是单条或结果未知，不熔断。
func TestGitHubBatchCloseAbort(t *testing.T) {
	resp := func(status int) *http.Response { return &http.Response{StatusCode: status} }
	cases := []struct {
		name       string
		err        error
		wantReason batchCloseGitHubAbortReason
		wantFatal  bool
	}{
		{"RateLimitError", &gh.RateLimitError{Message: "API rate limit exceeded for 1.2.3.4."}, abortRateLimit, true},
		{"AbuseRateLimitError", &gh.AbuseRateLimitError{Message: "You have exceeded a secondary rate limit", Response: resp(http.StatusForbidden)}, abortRateLimit, true},
		{"ErrorResponse403RateLimitBody", &gh.ErrorResponse{Message: "You have exceeded a secondary rate limit", Response: resp(http.StatusForbidden)}, abortRateLimit, true},
		{"ErrorResponse429CustomGatewayBody", &gh.ErrorResponse{Message: "request rejected by edge", Response: resp(http.StatusTooManyRequests)}, abortRateLimit, true},
		{"ErrorResponse401", &gh.ErrorResponse{Message: "Bad credentials", Response: resp(http.StatusUnauthorized)}, abortAuth, true},
		{"ErrorResponse403OtherBody", &gh.ErrorResponse{Message: "Repository request blocked", Response: resp(http.StatusForbidden)}, abortForbidden, true},
		{"ErrorResponse404", &gh.ErrorResponse{Message: "Not Found", Response: resp(http.StatusNotFound)}, abortNone, false},
		{"ErrorResponse410Gone", &gh.ErrorResponse{Message: "Gone", Response: resp(http.StatusGone)}, abortNone, false},
		{"ErrorResponse500", &gh.ErrorResponse{Message: "Internal Server Error", Response: resp(http.StatusInternalServerError)}, abortNone, false},
		{"ErrorResponseNilHTTPResponse", &gh.ErrorResponse{Message: "Bad credentials"}, abortNone, false},
		{"PlainError", errors.New("connection reset by peer"), abortNone, false},
	}
	for _, tc := range cases {
		reason, fatal := githubBatchCloseAbort(tc.err)
		if fatal != tc.wantFatal || reason != tc.wantReason {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tc.name, reason, fatal, tc.wantReason, tc.wantFatal)
		}
	}
}

// INT-198：仓库探测结论判定——仓库可见（含 has_issues 缺失）归单条，仓库 404
// 与 has_issues=false 归整仓级，限流归限流类别，其余（超时/5xx）不可定因；
// 同一组多次读取共享首次结论（sync.Once），只发一次探测；nil probe 按不可定因。
func TestBatchCloseRepoProbeOutcome(t *testing.T) {
	ghResp := func(status int) *http.Response { return &http.Response{StatusCode: status} }
	cases := []struct {
		name  string
		repo  *ghclient.Repository
		err   error
		empty bool // 注入「请求成功但仓库响应为空」
		want  batchCloseRepoProbeOutcome
	}{
		{"RepoVisibleWithIssues", &ghclient.Repository{HasIssues: boolPtr(true)}, nil, false, repoProbeIssueVisible},
		{"RepoVisibleMissingHasIssues", &ghclient.Repository{}, nil, false, repoProbeIssueVisible},
		{"RepoHasIssuesDisabled", &ghclient.Repository{HasIssues: boolPtr(false)}, nil, false, repoProbeRepoGone},
		{"RepoNotFound", nil, &gh.ErrorResponse{Message: "Not Found", Response: ghResp(http.StatusNotFound)}, false, repoProbeRepoGone},
		{"EmptyRepoResponse", nil, nil, true, repoProbeInconclusive},
		{"ProbeRateLimited", nil, &gh.RateLimitError{Message: "API rate limit exceeded"}, false, repoProbeRateLimited},
		{"ProbeTimeout", nil, context.DeadlineExceeded, false, repoProbeInconclusive},
		{"Probe5xx", nil, &gh.ErrorResponse{Message: "boom", Response: ghResp(http.StatusBadGateway)}, false, repoProbeInconclusive},
	}
	for _, tc := range cases {
		fake := &fakeIssueGitHubClient{fetchRepositoryRepo: tc.repo, fetchRepositoryErr: tc.err, fetchRepositoryEmpty: tc.empty}
		probe := &batchCloseRepoProbe{}
		for i := 0; i < 2; i++ {
			if got := probe.outcome(context.Background(), fake, nil); got != tc.want {
				t.Errorf("%s: outcome=%v, want %v", tc.name, got, tc.want)
			}
		}
		if calls := fake.countFetchRepositoryCalls(); calls != 1 {
			t.Errorf("%s: probe must run once per batch, got %d", tc.name, calls)
		}
	}
	if got := (*batchCloseRepoProbe)(nil).outcome(context.Background(), &fakeIssueGitHubClient{}, nil); got != repoProbeInconclusive {
		t.Errorf("nil probe must be inconclusive, got %v", got)
	}
}

// INT-185：UpdateIssue 命中限流时逐条失败文案必须指向限流重试。
func TestIssueServiceBatchCloseIssues_GitHubRateLimitFailureMessage(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	fake := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, 1, fake)
	fake.updateIssueErrs = map[int]error{
		metas[0].Number: &gh.RateLimitError{Message: "API rate limit exceeded for 1.2.3.4."},
	}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	items := githubCloseItems(metas)

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Closed != 0 || resp.Failed != 1 {
		t.Fatalf("unexpected batch close result: %+v", resp)
	}
	if resp.Items[0].Error == nil || *resp.Items[0].Error != batchCloseGitHubRateLimitText {
		t.Fatalf("expected rate limit copy, got %+v", resp.Items[0])
	}
}

// INT-185：upsertGitHubIssue 的入口守卫——nil 或缺 GitHub ID 的响应返回
// 错误而不是 panic，且不写任何行。
func TestIssueMirrorUpsertGitHubIssue_RejectsEmptyPayload(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	if _, err := svc.issueService.mirror.upsertGitHubIssue(project.ID, nil); err == nil {
		t.Fatal("nil payload must return an error, not panic")
	}
	missing := &ghclient.Issue{}
	if _, err := svc.issueService.mirror.upsertGitHubIssue(project.ID, missing); err == nil {
		t.Fatal("payload without GitHub ID must return an error, not panic")
	}
	var issues int64
	if err := svc.db.Model(&model.Issue{}).Where("project_id = ?", project.ID).Count(&issues).Error; err != nil {
		t.Fatalf("count issues: %v", err)
	}
	if issues != 0 {
		t.Fatalf("guard must not write rows, got %d issues", issues)
	}
}

// INT-185（复审 R11 Note）：PATCH 成功但本地落地失败（upsertGitHubIssue/
// markCollectionsStaleAfterPush 返回 error）必须归「结果未确认」——GitHub 已关、
// 本地可能仍 open，按普通内部错误会让用户以为没关成功而重复操作。注入一个
// 返回错误的窄 storer，断言计入 failed 且文案为刷新确认类。
func TestIssueServiceBatchCloseIssues_GitHubLocalPersistFailureIsUnconfirmed(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)

	fake := &fakeIssueGitHubClient{}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		return fake
	}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, project.ID, 2, fake)
	items := githubCloseItems(metas)

	// 注入落地失败：upsert 返回 error。
	failing := &failingBatchCloseStorer{upsertErr: errors.New("disk full")}
	svc.issueService.batchCloseStorer = failing
	defer func() { svc.issueService.batchCloseStorer = nil }()

	resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close: %v", err)
	}
	if resp.Failed != 2 || resp.Closed != 0 {
		t.Fatalf("all github rows must fail on upsert, got %+v", resp)
	}
	for i, item := range resp.Items {
		if item.Error == nil || *item.Error != "关闭结果未确认：GitHub 侧可能已关闭，请刷新查看" {
			t.Fatalf("failure %d must be the refresh-confirm copy, got %+v", i, item)
		}
	}
	// PATCH 确实发出过（远端已关，正是要提示刷新的原因）。
	if got := len(fake.recordedUpdateIssueCalls()); got != 2 {
		t.Fatalf("expected 2 PATCH calls, got %d", got)
	}

	// markStale 失败同样归未确认。
	failing2 := &failingBatchCloseStorer{staleErr: errors.New("stale flag failed")}
	svc.issueService.batchCloseStorer = failing2
	resp2, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("batch close 2: %v", err)
	}
	for i, item := range resp2.Items {
		if item.Error == nil || *item.Error != "关闭结果未确认：GitHub 侧可能已关闭，请刷新查看" {
			t.Fatalf("stale failure %d must be the refresh-confirm copy, got %+v", i, item)
		}
	}
}

// failingBatchCloseStorer 测试注入：PATCH 成功后本地落地的两个调用点按字段
// 返回错误（INT-185 R11）。upsertErr 命中时先返回 upsert 错误。
type failingBatchCloseStorer struct {
	upsertErr error
	staleErr  error
}

func (f *failingBatchCloseStorer) upsertGitHubIssue(projectID string, item *ghclient.Issue) (*model.Issue, error) {
	if f.upsertErr != nil {
		return nil, f.upsertErr
	}
	return &model.Issue{ID: "stored"}, nil
}

func (f *failingBatchCloseStorer) markCollectionsStaleAfterPush(issueID string) error {
	return f.staleErr
}

// INT-185（复审 R12/R13）：事务失败归因——批次 ctx 已死（取消/超时）时逐条
// 归「请求已取消或超时」，即使驱动/GORM 把事务错误包装成非 ctx 类型；批次
// 仍存活才报内部错误。用 classifyInternalCloseErr 直接断言三条边界，避免
// 依赖共享内存库上脆弱的持锁阻塞（R13 Note：原先用例在调用前就 cancel，
// 顶部早退、从未进事务失败分支）。
func TestClassifyInternalCloseErr(t *testing.T) {
	dbErr := errors.New("SQLITE_BUSY: database is locked")

	// 批次 ctx 已死 + 非 ctx 包装错误：回读 ctx.Err() 归取消/超时。
	done, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	if got := classifyInternalCloseErr(done, dbErr, nil); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("dead ctx must attribute to its own err, got %v", got)
	}
	dead, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if got := classifyInternalCloseErr(dead, dbErr, nil); !errors.Is(got, context.Canceled) {
		t.Fatalf("cancelled ctx must attribute to its own err, got %v", got)
	}

	// 批次存活 + ctx err：透传原 err（仍是取消类文案）。
	live := context.Background()
	if got := classifyInternalCloseErr(live, context.Canceled, nil); !errors.Is(got, context.Canceled) {
		t.Fatalf("live ctx with ctx err must passthrough, got %v", got)
	}

	// 批次存活 + 非 ctx 错误：归 ErrInternal 并记 warn（用 logger 验证告警）。
	var logged bool
	warn := func(msg string, fields ...zap.Field) { logged = true }
	if got := classifyInternalCloseErr(live, dbErr, warn); got != errs.ErrInternal {
		t.Fatalf("live ctx with wrapped err must be ErrInternal, got %v", got)
	}
	if !logged {
		t.Fatal("internal failure must be logged")
	}
}

// INT-185（复审 R14 Note）：closeInternalIssues 调用点回归保护——注入返回
// 驱动包装错误（非 ctx 类型）的事务缝，批次 ctx 已死时按批次归因取消/超时
// 而非「服务器内部错误」。验证 issue_batch_close.go 对
// classifyInternalCloseErr 的调用点没被回退。
func TestIssueServiceBatchCloseIssues_InternalTxInjectedErrorAttribution(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	project := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 1, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "open", author: "alice", updated: now, created: now},
	})
	var issues []model.Issue
	if err := svc.db.Where("project_id = ?", project.ID).Find(&issues).Error; err != nil {
		t.Fatalf("load issues: %v", err)
	}

	// 事务返回驱动包装错误（非 ctx 类型，模拟 SQLITE_INTERRUPT/SQLITE_BUSY）。
	svc.issueService.runCloseInternalTx = func(items []repository.IssueCloseItem, now time.Time) ([]string, error) {
		return nil, errors.New("SQLITE_INTERRUPT: interrupted")
	}
	defer func() { svc.issueService.runCloseInternalTx = nil }()

	// 批次 ctx 已死（取消）：回读 ctx.Err() 归「请求已取消或超时」。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	work := &batchCloseWork{
		issueID: issues[0].ID, stateReason: "completed",
		status: batchCloseStatusReady, issue: &issues[0],
	}
	svc.issueService.closeInternalIssues(ctx, []*batchCloseWork{work})
	if work.status != batchCloseStatusFailed || work.errText != "请求已取消或超时，未继续关闭" {
		t.Fatalf("dead ctx + wrapped err must attribute to cancellation, got %+v", work)
	}

	// 批次 ctx 存活：同一包装错误应归「服务器内部错误」（ErrInternal）。
	work2 := &batchCloseWork{
		issueID: issues[0].ID, stateReason: "completed",
		status: batchCloseStatusReady, issue: &issues[0],
	}
	svc.issueService.closeInternalIssues(context.Background(), []*batchCloseWork{work2})
	if work2.status != batchCloseStatusFailed || work2.errText != errs.ErrInternal.Message {
		t.Fatalf("live ctx + wrapped err must be ErrInternal, got %+v", work2)
	}
}

// INT-246：GitHub 来源在本地就能判定的关闭前置条件（缺镜像 meta、项目未配公开
// 仓库 Token）必须落在逐条校验里——预览显示 invalid，提交也不发任何 PATCH，保证
// 「预览与提交结论一致」。远端限流/认证等执行期失败仍归 failed。
func TestIssueServiceBatchCloseIssues_GitHubPreconditionsInvalidInDryRun(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	noToken := createTestProject(t, svc.db, user.ID, func(p *model.Project) { p.PublicGitHubTokenID = "" })
	fakeNoToken := &fakeIssueGitHubClient{}
	metas := seedGitHubOpenIssuesForBatchClose(t, svc, noToken.ID, 1, fakeNoToken)

	// 有 token 但 issue 没有 GitHub 镜像 meta：远端编号未知，同样不可关。
	withToken := createTestProject(t, svc.db, user.ID)
	now := time.Now().UTC().Truncate(time.Second)
	seedListFixtureIssues(t, svc, withToken.ID, []listFixtureIssue{{
		seq: 1, source: model.IssueSourceGitHub, state: model.IssueStateOpen,
		title: "no github meta", author: "alice", updated: now, created: now,
	}})
	var noMeta model.Issue
	if err := svc.db.Where("project_id = ? AND source = ?", withToken.ID, model.IssueSourceGitHub).First(&noMeta).Error; err != nil {
		t.Fatalf("load no-meta issue: %v", err)
	}

	items := []IssueBatchCloseItemInput{
		batchCloseItem(metas[0].IssueID, api.IssueBatchCloseItemStateReasonCompleted),
		batchCloseItem(noMeta.ID, api.IssueBatchCloseItemStateReasonCompleted),
	}

	dry, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Ready != 0 || dry.Invalid != 2 {
		t.Fatalf("expected both items invalid in dry run, got %+v", dry)
	}
	if dry.Items[0].Error == nil || *dry.Items[0].Error != errs.ErrProjectPublicGitHubTokenMissing.Message {
		t.Fatalf("expected missing-token copy for project without token, got %+v", dry.Items[0])
	}
	if dry.Items[1].Error == nil || *dry.Items[1].Error != errs.ErrIssueReadOnly.Message {
		t.Fatalf("expected read-only copy for issue without github meta, got %+v", dry.Items[1])
	}
	// 项目名即使在 invalid 行也要带出（预览需要显示归属项目）。
	if dry.Items[0].ProjectName == nil || *dry.Items[0].ProjectName != noToken.Name {
		t.Fatalf("expected project name on invalid row, got %+v", dry.Items[0])
	}

	committed, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if committed.Closed != 0 || committed.Invalid != 2 || committed.Failed != 0 {
		t.Fatalf("expected commit to stay invalid-only, got %+v", committed)
	}
	if calls := fakeNoToken.recordedUpdateIssueCalls(); len(calls) != 0 {
		t.Fatalf("no PATCH may be sent for locally-invalid items, got %d calls", len(calls))
	}
}

// INT-246：GitHub 分组并发派发——A 组的 PATCH 全部卡住时，B 组仍能立刻派发并
// 关闭，不会因为 A 组耗尽 30s 预算而一条都发不出去（跨项目连坐）。
func TestIssueServiceBatchCloseIssues_GitHubGroupsDispatchIndependently(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "user-1")
	projectA := createTestProject(t, svc.db, user.ID, func(p *model.Project) { p.GithubOwner = "owner-a" })
	projectB := createTestProject(t, svc.db, user.ID, func(p *model.Project) { p.GithubOwner = "owner-b" })

	fakeA := &fakeIssueGitHubClient{}
	fakeB := &fakeIssueGitHubClient{}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client {
		if owner == "owner-a" {
			return fakeA
		}
		return fakeB
	}

	release := make(chan struct{})
	started := make(chan struct{}, 8)
	var once sync.Once
	fakeA.onUpdateIssue = func(context.Context, int) {
		once.Do(func() { close(started) })
		<-release
	}

	metasA := seedGitHubOpenIssuesForBatchClose(t, svc, projectA.ID, 3, fakeA)
	metasB := seedGitHubOpenIssuesForBatchClose(t, svc, projectB.ID, 2, fakeB)
	items := make([]IssueBatchCloseItemInput, 0, len(metasA)+len(metasB))
	for _, m := range metasA {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonCompleted))
	}
	for _, m := range metasB {
		items = append(items, batchCloseItem(m.IssueID, api.IssueBatchCloseItemStateReasonNotPlanned))
	}

	type outcome struct {
		resp *IssueBatchCloseResult
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := svc.issueService.BatchCloseIssues(context.Background(), user.ID, items, false)
		done <- outcome{resp: resp, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("project A never started a PATCH")
	}
	// A 组全部卡在 PATCH 里：B 组必须已经派发并完成，而不是排在 A 组之后。
	deadline := time.After(5 * time.Second)
	for len(fakeB.recordedUpdateIssueCalls()) != len(metasB) {
		select {
		case <-deadline:
			t.Fatalf("project B starved behind project A: %d/%d dispatched", len(fakeB.recordedUpdateIssueCalls()), len(metasB))
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	close(release)

	var got outcome
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("batch close did not finish after releasing project A")
	}
	if got.err != nil {
		t.Fatalf("batch close: %v", got.err)
	}
	if got.resp.Closed != len(metasA)+len(metasB) || got.resp.Failed != 0 {
		t.Fatalf("expected all items closed, got %+v", got.resp)
	}
}
