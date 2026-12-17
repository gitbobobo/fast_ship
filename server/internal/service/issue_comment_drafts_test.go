package service

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	ghclient "github.com/godbobo/fast_ship/server/internal/pkg/github"
	gh "github.com/google/go-github/v62/github"
)

// 评论草稿（INT-252）的服务层用例：MCP 只能落草稿、零远端写；人工确认后才
// 恰好发一次；过期 / 快照不符 / 结果不明都按约定不重试。

const (
	draftTestRepoID  = int64(9001)
	draftTestActorID = int64(700)
	draftTestActor   = "fastship-bot"
	draftTestNumber  = 42
)

// fakeCommentDraftGitHub 记录 CreateIssueComment 调用（「只发一次」的证据），
// 并只读返回仓库与发送账号快照。
type fakeCommentDraftGitHub struct {
	stubGitHubClient
	mu          sync.Mutex
	repo        *ghclient.Repository
	repoErr     error
	user        *ghclient.User
	userErr     error
	comment     *ghclient.IssueComment
	createErr   error
	createCalls []fakeCreateCommentCall
	// fetchStarted/fetchRelease 让用例能把发布流程停在远端只读复核里，
	// 确定地模拟「复核期间刚好过期」。
	fetchStarted chan struct{}
	fetchRelease chan struct{}
}

func (f *fakeCommentDraftGitHub) FetchRepository(context.Context) (*ghclient.Repository, error) {
	if f.fetchStarted != nil {
		close(f.fetchStarted)
	}
	if f.fetchRelease != nil {
		<-f.fetchRelease
	}
	return f.repo, f.repoErr
}

func (f *fakeCommentDraftGitHub) GetAuthenticatedUser(context.Context) (*ghclient.User, error) {
	return f.user, f.userErr
}

func (f *fakeCommentDraftGitHub) CreateIssueComment(_ context.Context, issueNumber int, body string) (*ghclient.IssueComment, error) {
	f.mu.Lock()
	f.createCalls = append(f.createCalls, fakeCreateCommentCall{IssueNumber: issueNumber, Body: body})
	f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	return f.comment, nil
}

func (f *fakeCommentDraftGitHub) countCreateCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.createCalls)
}

func newDraftEnvironment(t *testing.T) (*testServices, *model.User, *model.Project, *model.Issue, *fakeCommentDraftGitHub) {
	t.Helper()
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "draft-user")
	project := createTestProject(t, svc.db, user.ID)
	issue := createTestIssue(t, svc.db, project.ID)

	commentTime := time.Now().UTC().Truncate(time.Second)
	fake := &fakeCommentDraftGitHub{
		repo: &ghclient.Repository{ID: int64Ptr(draftTestRepoID), Name: stringPtr("owner/repo")},
		user: &ghclient.User{ID: int64Ptr(draftTestActorID), Login: stringPtr(draftTestActor)},
		comment: &ghclient.IssueComment{
			ID:        int64Ptr(555),
			NodeID:    stringPtr("IC_kw_draft"),
			Body:      stringPtr("请确认这条"),
			BodyHTML:  stringPtr("<p>请确认这条</p>"),
			HTMLURL:   stringPtr("https://github.com/owner/repo/issues/42#issuecomment-555"),
			User:      &ghclient.User{ID: int64Ptr(draftTestActorID), Login: stringPtr(draftTestActor)},
			CreatedAt: timePtr(commentTime),
			UpdatedAt: timePtr(commentTime),
		},
	}
	svc.issueService.newClient = func(token, owner, repo string) ghclient.Client { return fake }
	return svc, user, project, issue, fake
}

func draftComment(t *testing.T, svc *testServices, issueID, userID, body string) *MCPCommentResult {
	t.Helper()
	result, err := svc.issueService.CreateMCPComment(context.Background(), issueID, userID,
		CreateInternalIssueCommentRequest{Body: body}, "MCP")
	if err != nil {
		t.Fatalf("CreateMCPComment: %v", err)
	}
	return result
}

// GitHub 来源 Issue：MCP 只能落一条 pending 草稿，返回里没有任何评论 ID，
// 且对远端零写入。
func TestCreateMCPComment_GitHubIssueOnlyCreatesPendingDraft(t *testing.T) {
	svc, user, project, issue, fake := newDraftEnvironment(t)
	svc.issueService.SetPublicURLSource(staticPublicURL("https://fs.example.com"))

	result := draftComment(t, svc, issue.ID, user.ID, "  请确认这条  ")

	if result.Comment != nil {
		t.Fatalf("GitHub Issue 的 MCP 评论不应直接落评论: %+v", result.Comment)
	}
	if result.Draft == nil {
		t.Fatalf("应返回待审草稿")
	}
	draft := result.Draft
	if draft.Status != model.IssueCommentDraftStatusPending {
		t.Fatalf("草稿应为 pending，得到 %q", draft.Status)
	}
	if draft.Body != "请确认这条" {
		t.Fatalf("草稿正文应 trim 后保存，得到 %q", draft.Body)
	}
	if draft.RepoOwner != project.GithubOwner || draft.RepoName != project.GithubRepo || draft.IssueNumber != draftTestNumber {
		t.Fatalf("目标快照错误: %+v", draft)
	}
	if draft.ActorLogin != draftTestActor {
		t.Fatalf("应记录发送账号快照: %+v", draft)
	}
	if draft.Expired || draft.RemainingSeconds <= 0 || draft.RemainingSeconds > 24*3600 {
		t.Fatalf("24h 有效期计算错误: remaining=%d expired=%v", draft.RemainingSeconds, draft.Expired)
	}
	reviewURL := svc.issueService.CommentDraftReviewURL(context.Background(), issue.ID, draft.Id)
	wantURL := "https://fs.example.com/projects/" + project.ID + "/issues/" + issue.ID + "?commentDraft=" + draft.Id
	if reviewURL != wantURL {
		t.Fatalf("审核链接应为 %q，得到 %q", wantURL, reviewURL)
	}

	if fake.countCreateCalls() != 0 {
		t.Fatalf("MCP 路径绝不能向 GitHub 发评论，实际调用 %d 次", fake.countCreateCalls())
	}
	comments, total, err := svc.issueService.ListComments(issue.ID, user.ID, 1, 20)
	if err != nil {
		t.Fatalf("list comments: %v", err)
	}
	if total != 0 || len(comments) != 0 {
		t.Fatalf("MCP 路径不应写评论镜像，得到 total=%d len=%d", total, len(comments))
	}
}

// internal 来源 Issue：MCP 仍直接落本地评论，且不产生任何草稿。
func TestCreateMCPComment_InternalIssueStillWritesLocalComment(t *testing.T) {
	svc, user, project, _, fake := newDraftEnvironment(t)
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 2, source: model.IssueSourceInternal, state: model.IssueStateOpen,
			title: "内部问题", author: "alice", updated: now, created: now},
	})
	var issue model.Issue
	if err := svc.db.Where("project_id = ? AND sequence_number = ?", project.ID, 2).First(&issue).Error; err != nil {
		t.Fatalf("load internal issue: %v", err)
	}

	result := draftComment(t, svc, issue.ID, user.ID, "内部结论")
	if result.Draft != nil {
		t.Fatalf("internal Issue 不应落草稿: %+v", result.Draft)
	}
	if result.Comment == nil {
		t.Fatalf("internal Issue 应直接返回本地评论")
	}
	if result.Comment.Body != "内部结论" || result.Comment.Source != model.IssueSourceInternal {
		t.Fatalf("本地评论内容错误: %+v", result.Comment)
	}
	if fake.countCreateCalls() != 0 {
		t.Fatalf("internal Issue 不应调 GitHub，实际 %d 次", fake.countCreateCalls())
	}
	var drafts int64
	if err := svc.db.Model(&model.IssueCommentDraft{}).Count(&drafts).Error; err != nil {
		t.Fatalf("count drafts: %v", err)
	}
	if drafts != 0 {
		t.Fatalf("internal Issue 不应产生草稿行，得到 %d", drafts)
	}
}

// 相同内容重复提请只回同一条 pending 草稿，且不延长有效期。
func TestCreateMCPComment_DedupesPendingDraftWithoutExtendingTTL(t *testing.T) {
	svc, user, _, issue, _ := newDraftEnvironment(t)

	first := draftComment(t, svc, issue.ID, user.ID, "重复内容").Draft
	time.Sleep(5 * time.Millisecond)
	second := draftComment(t, svc, issue.ID, user.ID, "重复内容").Draft

	if first.Id != second.Id {
		t.Fatalf("相同内容的 pending 草稿应去重，得到 %s 与 %s", first.Id, second.Id)
	}
	if first.ExpiresAt != second.ExpiresAt {
		t.Fatalf("去重不应延长有效期: %q → %q", first.ExpiresAt, second.ExpiresAt)
	}
	var count int64
	if err := svc.db.Model(&model.IssueCommentDraft{}).Count(&count).Error; err != nil {
		t.Fatalf("count drafts: %v", err)
	}
	if count != 1 {
		t.Fatalf("应只有 1 条草稿，得到 %d", count)
	}

	// 不同正文是另一条草稿。
	third := draftComment(t, svc, issue.ID, user.ID, "另一段内容").Draft
	if third.Id == first.Id {
		t.Fatalf("不同正文不应复用到同一条草稿")
	}
}

// sending 窗口内同内容再提请被拦（40937）：否则第一条发布成功后，所有者再
// 确认第二条，GitHub 上会出现两条一样的评论。
func TestCreateMCPComment_BlocksResubmissionWhileSending(t *testing.T) {
	svc, user, _, issue, _ := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "发送中的内容").Draft
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", draft.Id).Updates(map[string]interface{}{
		"status":     model.IssueCommentDraftStatusSending,
		"sending_at": time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("mark sending: %v", err)
	}

	_, err := svc.issueService.CreateMCPComment(context.Background(), issue.ID, user.ID,
		CreateInternalIssueCommentRequest{Body: "发送中的内容"}, "MCP")
	if !errorCodeIs(err, errs.ErrCommentDraftUnresolved.Code) {
		t.Fatalf("sending 窗口内同内容再提请应报 40937，得到 %v", err)
	}
	var count int64
	if err := svc.db.Model(&model.IssueCommentDraft{}).Count(&count).Error; err != nil {
		t.Fatalf("count drafts: %v", err)
	}
	if count != 1 {
		t.Fatalf("sending 窗口内不应新建草稿，得到 %d", count)
	}

	// 超过 2 分钟的 sending 在提请前先收口为 unknown（与列表读取同一口径），
	// 仍按 unknown 拦重；归档后可重新提请。
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", draft.Id).
		Update("sending_at", time.Now().UTC().Add(-3*time.Minute)).Error; err != nil {
		t.Fatalf("age sending: %v", err)
	}
	if _, err := svc.issueService.CreateMCPComment(context.Background(), issue.ID, user.ID,
		CreateInternalIssueCommentRequest{Body: "发送中的内容"}, "MCP"); !errorCodeIs(err, errs.ErrCommentDraftUnresolved.Code) {
		t.Fatalf("陈旧 sending 应收口为 unknown 后仍报 40937，得到 %v", err)
	}
	var stale model.IssueCommentDraft
	if err := svc.db.First(&stale, "id = ?", draft.Id).Error; err != nil {
		t.Fatalf("load draft: %v", err)
	}
	if stale.Status != model.IssueCommentDraftStatusUnknown || stale.ErrorCategory != commentDraftErrorStaleSending {
		t.Fatalf("陈旧 sending 应收口为 unknown/stale_sending: %+v", stale)
	}
	if _, err := svc.issueService.ArchiveCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); err != nil {
		t.Fatalf("archive stale unknown: %v", err)
	}
	if res := draftComment(t, svc, issue.ID, user.ID, "发送中的内容"); res.Draft == nil || res.Draft.Id == draft.Id {
		t.Fatalf("归档后同内容应可重新提请")
	}

	// 不同正文仍可独立提请。
	if other := draftComment(t, svc, issue.ID, user.ID, "另一段内容").Draft; other.Id == draft.Id {
		t.Fatalf("不同正文应新建草稿")
	}
}

// 并发双击 / 重放：只有一个请求拿到发送资格，远端恰好一次 POST。
func TestPublishCommentDraft_PublishesExactlyOnceUnderConcurrency(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "只应发一次").Draft

	const workers = 6
	start := make(chan struct{})
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
			t.Fatalf("落败请求应是冲突错误，得到 %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("并发确认应恰好 1 个成功，得到 %d", successes)
	}
	if fake.countCreateCalls() != 1 {
		t.Fatalf("远端应恰好 1 次 POST，实际 %d 次", fake.countCreateCalls())
	}

	var stored model.IssueCommentDraft
	if err := svc.db.First(&stored, "id = ?", draft.Id).Error; err != nil {
		t.Fatalf("load draft: %v", err)
	}
	if stored.Status != model.IssueCommentDraftStatusPublished {
		t.Fatalf("草稿应为 published，得到 %q", stored.Status)
	}
	if stored.RemoteCommentID != 555 || stored.RemoteCommentURL == "" {
		t.Fatalf("应记录远端评论 ID/URL: id=%d url=%q", stored.RemoteCommentID, stored.RemoteCommentURL)
	}

	comments, total, err := svc.issueService.ListComments(issue.ID, user.ID, 1, 20)
	if err != nil {
		t.Fatalf("list comments: %v", err)
	}
	if total != 1 || len(comments) != 1 || comments[0].GithubCommentId != 555 {
		t.Fatalf("应写回 1 条评论镜像，得到 total=%d %+v", total, comments)
	}
}

// 过期草稿：不能确认也不能拒绝，远端零调用；按时间即时生效。
func TestCommentDraft_ExpiredDraftIsNotPublishable(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "过期内容").Draft
	if err := svc.db.Model(&model.IssueCommentDraft{}).
		Where("id = ?", draft.Id).
		Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire draft: %v", err)
	}

	if _, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftExpired.Code) {
		t.Fatalf("过期发布应报 40938，得到 %v", err)
	}
	if _, err := svc.issueService.RejectCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftExpired.Code) {
		t.Fatalf("过期拒绝应报 40938，得到 %v", err)
	}
	if fake.countCreateCalls() != 0 {
		t.Fatalf("过期草稿不应发远端请求，实际 %d 次", fake.countCreateCalls())
	}

	list, err := svc.issueService.ListCommentDrafts(context.Background(), issue.ID, user.ID)
	if err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	if len(list) != 1 || !list[0].Expired || list[0].RemainingSeconds != 0 {
		t.Fatalf("列表应标出已过期且剩余秒数为 0: %+v", list)
	}
}

// 复核期间刚好过期：抢占前重新取当前时间，不能拿复核前的旧时间把它发出去。
func TestPublishCommentDraft_ExpiringDuringRemoteRecheckIsRejected(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "复核期间过期").Draft
	fake.fetchStarted = make(chan struct{})
	fake.fetchRelease = make(chan struct{})

	result := make(chan error, 1)
	go func() {
		_, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
		result <- err
	}()
	<-fake.fetchStarted
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", draft.Id).
		Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire draft: %v", err)
	}
	close(fake.fetchRelease)

	if err := <-result; !errorCodeIs(err, errs.ErrCommentDraftExpired.Code) {
		t.Fatalf("复核期间到期应报 40938，得到 %v", err)
	}
	if fake.countCreateCalls() != 0 {
		t.Fatalf("已过期草稿不应发远端写请求，实际 %d 次", fake.countCreateCalls())
	}
}

// 快照复核失败（换绑仓库 / 账号变化 / 正文被改）→ invalidated，绝不按新目标重发。
func TestPublishCommentDraft_InvalidatesWhenSnapshotChanged(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, svc *testServices, project *model.Project, issue *model.Issue, draftID string, fake *fakeCommentDraftGitHub)
	}{
		{
			name: "仓库数字 ID 变化",
			mutate: func(t *testing.T, _ *testServices, _ *model.Project, _ *model.Issue, _ string, fake *fakeCommentDraftGitHub) {
				fake.repo = &ghclient.Repository{ID: int64Ptr(draftTestRepoID + 1), Name: stringPtr("owner/repo")}
			},
		},
		{
			name: "发送账号变化",
			mutate: func(t *testing.T, _ *testServices, _ *model.Project, _ *model.Issue, _ string, fake *fakeCommentDraftGitHub) {
				fake.user = &ghclient.User{ID: int64Ptr(draftTestActorID + 1), Login: stringPtr("another-bot")}
			},
		},
		{
			name: "项目换绑仓库",
			mutate: func(t *testing.T, svc *testServices, project *model.Project, _ *model.Issue, _ string, _ *fakeCommentDraftGitHub) {
				if err := svc.db.Model(&model.Project{}).Where("id = ?", project.ID).
					Update("github_repo", "other-repo").Error; err != nil {
					t.Fatalf("rebind project: %v", err)
				}
			},
		},
		{
			name: "草稿正文被改",
			mutate: func(t *testing.T, svc *testServices, _ *model.Project, _ *model.Issue, draftID string, _ *fakeCommentDraftGitHub) {
				if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", draftID).
					Update("body", "被篡改的正文").Error; err != nil {
					t.Fatalf("tamper draft body: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, user, project, issue, fake := newDraftEnvironment(t)
			draft := draftComment(t, svc, issue.ID, user.ID, "复核失败的内容").Draft
			tc.mutate(t, svc, project, issue, draft.Id, fake)

			_, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
			if !errorCodeIs(err, errs.ErrCommentDraftInvalidated.Code) {
				t.Fatalf("快照不符应报 40939，得到 %v", err)
			}
			if fake.countCreateCalls() != 0 {
				t.Fatalf("快照不符不应发远端请求，实际 %d 次", fake.countCreateCalls())
			}
			var stored model.IssueCommentDraft
			if err := svc.db.First(&stored, "id = ?", draft.Id).Error; err != nil {
				t.Fatalf("load draft: %v", err)
			}
			if stored.Status != model.IssueCommentDraftStatusInvalidated {
				t.Fatalf("草稿应置 invalidated，得到 %q", stored.Status)
			}
		})
	}
}

// 远端结果分类：4xx 明确拒绝落 failed（可重新提请）；5xx/超时落 unknown，
// 同内容被拦到人工归档后为止。
func TestPublishCommentDraft_FailureClassificationAndUnknownGate(t *testing.T) {
	t.Run("4xx 落 failed 且可重新提请", func(t *testing.T) {
		svc, user, _, issue, fake := newDraftEnvironment(t)
		draft := draftComment(t, svc, issue.ID, user.ID, "会被拒绝的内容").Draft
		fake.createErr = &gh.ErrorResponse{
			Response: &http.Response{StatusCode: http.StatusUnprocessableEntity},
			Message:  "Validation Failed",
		}

		_, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
		if !errorCodeIs(err, errs.ErrGitHubAPI.Code) {
			t.Fatalf("远端写失败应报 50200，得到 %v", err)
		}
		var stored model.IssueCommentDraft
		if err := svc.db.First(&stored, "id = ?", draft.Id).Error; err != nil {
			t.Fatalf("load draft: %v", err)
		}
		if stored.Status != model.IssueCommentDraftStatusFailed || stored.ErrorCategory != commentDraftErrorGitHubRejected {
			t.Fatalf("4xx 应落 failed/github_rejected，得到 %q/%q", stored.Status, stored.ErrorCategory)
		}
		if fake.countCreateCalls() != 1 {
			t.Fatalf("失败不自动重试，应只有 1 次 POST，实际 %d 次", fake.countCreateCalls())
		}

		// 确定未创建 → 允许重新提请同内容。
		again := draftComment(t, svc, issue.ID, user.ID, "会被拒绝的内容").Draft
		if again.Id == draft.Id || again.Status != model.IssueCommentDraftStatusPending {
			t.Fatalf("failed 之后应可重新提请新草稿: %+v", again)
		}
	})

	t.Run("5xx 落 unknown 且阻塞同内容重提请直到归档", func(t *testing.T) {
		svc, user, _, issue, fake := newDraftEnvironment(t)
		draft := draftComment(t, svc, issue.ID, user.ID, "结果不明的内屑").Draft
		fake.createErr = &gh.ErrorResponse{
			Response: &http.Response{StatusCode: http.StatusBadGateway},
			Message:  "Server Error",
		}

		_, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
		if !errorCodeIs(err, errs.ErrGitHubAPI.Code) {
			t.Fatalf("远端写失败应报 50200，得到 %v", err)
		}
		var stored model.IssueCommentDraft
		if err := svc.db.First(&stored, "id = ?", draft.Id).Error; err != nil {
			t.Fatalf("load draft: %v", err)
		}
		if stored.Status != model.IssueCommentDraftStatusUnknown || stored.ErrorCategory != commentDraftErrorUnknown {
			t.Fatalf("5xx 应落 unknown/unknown_result，得到 %q/%q", stored.Status, stored.ErrorCategory)
		}
		if fake.countCreateCalls() != 1 {
			t.Fatalf("unknown 不自动重试，应只有 1 次 POST，实际 %d 次", fake.countCreateCalls())
		}

		// 同内容再提请被拦（40937）。
		if _, err := svc.issueService.CreateMCPComment(context.Background(), issue.ID, user.ID,
			CreateInternalIssueCommentRequest{Body: "结果不明的内屑"}, "MCP"); !errorCodeIs(err, errs.ErrCommentDraftUnresolved.Code) {
			t.Fatalf("unknown 未归档前应拒绝同内容提请，得到 %v", err)
		}
		// unknown 不能确认，也不能拒绝。
		if _, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
			t.Fatalf("unknown 不能再确认，得到 %v", err)
		}
		if _, err := svc.issueService.RejectCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
			t.Fatalf("unknown 不能拒绝，得到 %v", err)
		}

		archived, err := svc.issueService.ArchiveCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
		if err != nil {
			t.Fatalf("archive: %v", err)
		}
		if archived.Status != model.IssueCommentDraftStatusArchived {
			t.Fatalf("应归档为 archived，得到 %q", archived.Status)
		}
		if fake.countCreateCalls() != 1 {
			t.Fatalf("归档不应触发远端请求，实际 %d 次", fake.countCreateCalls())
		}

		// 归档后允许重新提请。
		again := draftComment(t, svc, issue.ID, user.ID, "结果不明的内屑").Draft
		if again.Id == draft.Id || again.Status != model.IssueCommentDraftStatusPending {
			t.Fatalf("归档后应可重新提请: %+v", again)
		}
	})
}

// 超时按结果不明处理（远端可能已经收下）。
func TestPublishCommentDraft_TimeoutBecomesUnknown(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "超时内容").Draft
	fake.createErr = context.DeadlineExceeded

	if _, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrGitHubAPI.Code) {
		t.Fatalf("超时应报 50200，得到 %v", err)
	}
	var stored model.IssueCommentDraft
	if err := svc.db.First(&stored, "id = ?", draft.Id).Error; err != nil {
		t.Fatalf("load draft: %v", err)
	}
	if stored.Status != model.IssueCommentDraftStatusUnknown {
		t.Fatalf("超时应落 unknown，得到 %q", stored.Status)
	}
}

// 远端已发布但本地镜像写回失败：仍记 published，返回 mirror_pending，绝不重发。
func TestPublishCommentDraft_MirrorFailureMarksMirrorPending(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "镜像失败内容").Draft
	if err := svc.db.Exec("CREATE TRIGGER fail_comment_insert BEFORE INSERT ON issue_comments BEGIN SELECT RAISE(ABORT, 'injected'); END").Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	resp, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
	if err != nil {
		t.Fatalf("远端成功后不应整体报错: %v", err)
	}
	if resp.Status != model.IssueCommentDraftStatusPublished || !resp.MirrorPending {
		t.Fatalf("应记 published 且 mirror_pending=true: %+v", resp)
	}
	if resp.RemoteCommentUrl == "" {
		t.Fatalf("应带回远端评论链接: %+v", resp)
	}
	if fake.countCreateCalls() != 1 {
		t.Fatalf("镜像失败也不得重发，实际 POST %d 次", fake.countCreateCalls())
	}
}

// 拒绝：pending → rejected；已终态不可再确认；跨用户按不存在处理。
func TestRejectCommentDraft_TransitionsPendingToRejected(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "不想发了").Draft

	rejected, err := svc.issueService.RejectCommentDraft(context.Background(), issue.ID, draft.Id, user.ID)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if rejected.Status != model.IssueCommentDraftStatusRejected || rejected.HandledAt == nil {
		t.Fatalf("应置 rejected 并记录处理时间: %+v", rejected)
	}
	if _, err := svc.issueService.RejectCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
		t.Fatalf("重复拒绝应报冲突，得到 %v", err)
	}
	if _, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
		t.Fatalf("拒后确认应报冲突，得到 %v", err)
	}
	if fake.countCreateCalls() != 0 {
		t.Fatalf("拒绝不应触发远端请求，实际 %d 次", fake.countCreateCalls())
	}
}

// 归档只接受 unknown：pending 不可直接归档。
func TestArchiveCommentDraft_OnlyUnknownIsArchivable(t *testing.T) {
	svc, user, _, issue, _ := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "待确认").Draft

	if _, err := svc.issueService.ArchiveCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
		t.Fatalf("pending 直接归档应报冲突，得到 %v", err)
	}
}

// sending 超过 2 分钟未落终态：读取时收口成 unknown 并标注 stale_sending，
// 这类草稿只能核对后归档，不会被重发。
func TestListCommentDrafts_MarksStaleSendingUnknown(t *testing.T) {
	svc, user, _, issue, fake := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "发到一半的").Draft
	stale := time.Now().UTC().Add(-3 * time.Minute)
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", draft.Id).Updates(map[string]interface{}{
		"status":     model.IssueCommentDraftStatusSending,
		"sending_at": stale,
	}).Error; err != nil {
		t.Fatalf("mark sending: %v", err)
	}

	list, err := svc.issueService.ListCommentDrafts(context.Background(), issue.ID, user.ID)
	if err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	if len(list) != 1 || list[0].Status != model.IssueCommentDraftStatusUnknown || list[0].ErrorCategory != commentDraftErrorStaleSending {
		t.Fatalf("超时发送应收口为 unknown/stale_sending: %+v", list)
	}
	if _, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftConflict.Code) {
		t.Fatalf("stale sending 不能再确认，得到 %v", err)
	}
	if fake.countCreateCalls() != 0 {
		t.Fatalf("stale 收口不应触发远端请求，实际 %d 次", fake.countCreateCalls())
	}
}

// 过期 pending 不算未决：它不再恒包含于列表，只随 7 天窗口自然淡出；未过期
// pending 即使超过 7 天也恒包含。
func TestListCommentDrafts_ExpiredPendingIsNotUndecided(t *testing.T) {
	svc, user, _, issue, _ := newDraftEnvironment(t)
	expired := draftComment(t, svc, issue.ID, user.ID, "过期历史").Draft
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", expired.Id).
		Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire draft: %v", err)
	}

	// 过期但在 7 天窗口内：作为历史记录列出并标 expired。
	list, err := svc.issueService.ListCommentDrafts(context.Background(), issue.ID, user.ID)
	if err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	if len(list) != 1 || !list[0].Expired {
		t.Fatalf("窗口内的过期草稿应作为历史列出: %+v", list)
	}

	// 超过 7 天窗口：过期 pending 不再列出。
	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", expired.Id).
		Update("created_at", old).Error; err != nil {
		t.Fatalf("age draft: %v", err)
	}
	list, err = svc.issueService.ListCommentDrafts(context.Background(), issue.ID, user.ID)
	if err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("窗口外的过期 pending 不应再列出: %+v", list)
	}

	// 未过期的 pending 即使超过 7 天也恒包含。
	live := draftComment(t, svc, issue.ID, user.ID, "仍可确认").Draft
	if err := svc.db.Model(&model.IssueCommentDraft{}).Where("id = ?", live.Id).
		Update("created_at", old).Error; err != nil {
		t.Fatalf("age live draft: %v", err)
	}
	list, err = svc.issueService.ListCommentDrafts(context.Background(), issue.ID, user.ID)
	if err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	if len(list) != 1 || list[0].Id != live.Id {
		t.Fatalf("未过期 pending 应恒包含: %+v", list)
	}
}

// 跨用户 / 跨 Issue 的草稿访问按「不存在」处理，不留存在性探测窗口。
func TestCommentDraft_CrossUserAccessIsNotFound(t *testing.T) {
	svc, user, project, issue, _ := newDraftEnvironment(t)
	draft := draftComment(t, svc, issue.ID, user.ID, "只有我能看").Draft

	other := createTestUser(t, svc.db, "other-user")
	if _, err := svc.issueService.ListCommentDrafts(context.Background(), issue.ID, other.ID); err == nil {
		t.Fatalf("他人列出该 Issue 的草稿应失败")
	}
	if _, err := svc.issueService.PublishCommentDraft(context.Background(), issue.ID, draft.Id, other.ID); err == nil {
		t.Fatalf("他人确认应失败")
	}
	if _, err := svc.issueService.RejectCommentDraft(context.Background(), issue.ID, draft.Id, other.ID); err == nil {
		t.Fatalf("他人拒绝应失败")
	}

	// 同一个用户、但换了另一个 Issue 的路径参数：按不存在处理。
	now := time.Now().UTC()
	seedListFixtureIssues(t, svc, project.ID, []listFixtureIssue{
		{seq: 2, source: model.IssueSourceGitHub, state: model.IssueStateOpen,
			title: "另一个 Issue", author: "alice", updated: now, created: now,
			gh: &listFixtureGHMeta{number: 43}},
	})
	var otherIssue model.Issue
	if err := svc.db.Where("project_id = ? AND sequence_number = ?", project.ID, 2).First(&otherIssue).Error; err != nil {
		t.Fatalf("load other issue: %v", err)
	}
	if _, err := svc.issueService.RejectCommentDraft(context.Background(), otherIssue.ID, draft.Id, user.ID); !errorCodeIs(err, errs.ErrCommentDraftNotFound.Code) {
		t.Fatalf("错配 Issue 应报 40438，得到 %v", err)
	}
}

// 只读核实失败（仓库 / 账号取不到）时不落草稿，不写「猜的快照」。
func TestCreateMCPComment_SnapshotVerificationFailureCreatesNoDraft(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(fake *fakeCommentDraftGitHub)
	}{
		{"仓库读取失败", func(f *fakeCommentDraftGitHub) { f.repoErr = errors.New("boom") }},
		{"仓库响应缺 ID", func(f *fakeCommentDraftGitHub) { f.repo = &ghclient.Repository{Name: stringPtr("owner/repo")} }},
		{"账号读取失败", func(f *fakeCommentDraftGitHub) { f.userErr = errors.New("boom") }},
		{"账号响应缺身份", func(f *fakeCommentDraftGitHub) { f.user = &ghclient.User{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, user, _, issue, fake := newDraftEnvironment(t)
			tc.mutate(fake)
			_, err := svc.issueService.CreateMCPComment(context.Background(), issue.ID, user.ID,
				CreateInternalIssueCommentRequest{Body: "内容"}, "MCP")
			if !errorCodeIs(err, errs.ErrGitHubAPI.Code) {
				t.Fatalf("核实失败应报 50200，得到 %v", err)
			}
			var count int64
			if err := svc.db.Model(&model.IssueCommentDraft{}).Count(&count).Error; err != nil {
				t.Fatalf("count drafts: %v", err)
			}
			if count != 0 {
				t.Fatalf("核实失败不应落草稿，得到 %d", count)
			}
			if fake.countCreateCalls() != 0 {
				t.Fatalf("核实失败不应发远端写请求，实际 %d 次", fake.countCreateCalls())
			}
		})
	}
}

func errorCodeIs(err error, code int) bool {
	if err == nil {
		return false
	}
	var appErr *errs.AppError
	if errors.As(err, &appErr) {
		return appErr.Code == code
	}
	return false
}
