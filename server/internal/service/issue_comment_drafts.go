package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	ghclient "github.com/godbobo/fast_ship/server/internal/pkg/github"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// 评论草稿（INT-252）：MCP 对 GitHub 来源 Issue 只能提请发送，项目所有者在
// Web 逐条确认后服务端才发一次。
//
// 不变式：
//   - 只有人工确认路径（JWT 所有者）能触发远端写入；MCP/OAuth/API Key 只能
//     落草稿，拿到的返回值里没有评论 ID。
//   - 发送前必须用一个条件更新把 pending 抢占成 sending，恰好命中一行者才发：
//     并发双击、刷新重放、批准与拒绝竞态都只能让一个请求走到远端。
//   - 远端写请求不自动重试。结果不明（超时/断连/5xx）落 unknown，直到人工到
//     GitHub 核对后归档；不在 unknown 上重试，避免远端出现两条一样的评论。
const (
	// issueCommentDraftTTL 草稿有效期：过期按时间即时生效，不依赖定时任务。
	issueCommentDraftTTL = 24 * time.Hour
	// issueCommentDraftSendTimeout 单次远端写请求上限。
	issueCommentDraftSendTimeout = 30 * time.Second
	// issueCommentDraftStaleSending 超过它仍为 sending 的草稿在读取时标 unknown
	// （进程中断或请求挂死，本地已拿不到远端结果）。
	issueCommentDraftStaleSending = 2 * time.Minute
	// issueCommentDraftListWindow 列表保留窗口：未决项恒包含，其余只看近 7 天。
	issueCommentDraftListWindow = 7 * 24 * time.Hour
)

// 脱敏错误类别（落库与展示都只用这些值）。
const (
	commentDraftErrorGitHubRejected = "github_rejected"
	commentDraftErrorUnknown        = "unknown_result"
	commentDraftErrorStaleSending   = "stale_sending"
	commentDraftErrorMirrorPending  = "mirror_pending"
	commentDraftErrorSnapshot       = "snapshot_mismatch"
)

// MCPCommentResult 是 MCP fastship_add_comment 的返回值：internal Issue 直接
// 落库并带回评论；GitHub 来源 Issue 只落草稿，带回审核链接，没有任何评论 ID。
type MCPCommentResult struct {
	Comment *IssueCommentResponse
	Draft   *CommentDraftResponse
}

func toCommentDraftResponse(draft *model.IssueCommentDraft, now time.Time) *CommentDraftResponse {
	remaining := int64(0)
	if draft.ExpiresAt.After(now) {
		remaining = int64(draft.ExpiresAt.Sub(now).Seconds())
	}
	resp := &CommentDraftResponse{
		Id:               draft.ID,
		IssueId:          draft.IssueID,
		ProjectId:        draft.ProjectID,
		Status:           draft.Status,
		Body:             draft.Body,
		RepoOwner:        draft.RepoOwner,
		RepoName:         draft.RepoName,
		IssueNumber:      draft.IssueNumber,
		ActorLogin:       draft.ActorLogin,
		CreatedAt:        formatTime(draft.CreatedAt),
		ExpiresAt:        formatTime(draft.ExpiresAt),
		RemainingSeconds: remaining,
		Expired:          draft.Status == model.IssueCommentDraftStatusPending && remaining == 0,
		RemoteCommentUrl: draft.RemoteCommentURL,
		ErrorCategory:    draft.ErrorCategory,
		MirrorPending:    draft.Status == model.IssueCommentDraftStatusPublished && draft.ErrorCategory == commentDraftErrorMirrorPending,
	}
	if draft.HandledAt != nil {
		v := formatTime(*draft.HandledAt)
		resp.HandledAt = &v
	}
	if draft.RepoOwner != "" && draft.RepoName != "" && draft.IssueNumber > 0 {
		resp.IssueUrl = fmt.Sprintf("https://github.com/%s/%s/issues/%d", draft.RepoOwner, draft.RepoName, draft.IssueNumber)
	}
	return resp
}

// CreateMCPComment 是 MCP fastship_add_comment 的服务入口。internal Issue 走
// 本地落库（不经过任何可按来源切到 GitHub 的通用方法）；GitHub 来源 Issue
// 只落草稿；其他来源按只读拒绝。
func (s *IssueService) CreateMCPComment(ctx context.Context, issueID, userID string, req CreateInternalIssueCommentRequest, actor string) (*MCPCommentResult, error) {
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return nil, errs.ErrInvalidParams
	}
	issue, err := s.loadOwnedIssue(ctx, issueID, userID)
	if err != nil {
		return nil, err
	}
	switch issue.Source {
	case model.IssueSourceInternal:
		comment, err := s.createLocalInternalComment(ctx, issue, userID, body, actor, "")
		if err != nil {
			return nil, err
		}
		return &MCPCommentResult{Comment: comment}, nil
	case model.IssueSourceGitHub:
		draft, err := s.createCommentDraft(ctx, issue, userID, body)
		if err != nil {
			return nil, err
		}
		return &MCPCommentResult{Draft: draft}, nil
	default:
		return nil, errs.ErrIssueReadOnly
	}
}

// createCommentDraft 落一条待审草稿：先用项目凭据只读核实目标与发送账号，
// 把快照写进草稿，再在锁定 Issue 行的事务里查重后落库。
//
// 查重口径是「同用户 + 同目标 + 同账号 + 同正文」的有效 pending：并发重复
// 提请只回原草稿、不续期，因此不会因为多提几次就把审核窗口拖长。
func (s *IssueService) createCommentDraft(ctx context.Context, issue *model.Issue, userID, body string) (*CommentDraftResponse, error) {
	if issue.GitHubMeta == nil || issue.GitHubMeta.Number <= 0 {
		// 没有远端编号就没法确定发布目标，不降级成本地评论。
		return nil, errs.ErrInternal
	}
	project, err := s.projectRepo.FindByID(issue.ProjectID, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrInternal
	}
	tokenBytes, appErr := s.credentials.requiredGitHubToken(project)
	if appErr != nil {
		return nil, appErr
	}
	client := s.newClient(string(tokenBytes), project.GithubOwner, project.GithubRepo)

	// 目标与账号快照：只读核实，失败就报错，不落一份「猜的」快照。
	snapshot, appErr := verifyCommentDraftTarget(ctx, client)
	if appErr != nil {
		return nil, appErr
	}

	now := time.Now().UTC()
	// 先把超过 2 分钟仍未落终态的 sending 收口成 unknown（与列表读取同一口径）：
	// 进程中断留下的 sending 行不先收口，会一直以「发送中」挂在拦重里。
	if markErr := s.draftRepo.MarkStaleSendingUnknown(now.Add(-issueCommentDraftStaleSending)); markErr != nil {
		s.logger.Warn("收口超时发送草稿失败",
			zap.String("issue_id", issue.ID), zap.Error(markErr))
	}
	bodySHA := commentDraftBodySHA256(body)
	draft := &model.IssueCommentDraft{
		ID:                uuid.NewString(),
		ProjectID:         issue.ProjectID,
		IssueID:           issue.ID,
		RequestedByUserID: userID,
		RepoID:            snapshot.repoID,
		RepoOwner:         project.GithubOwner,
		RepoName:          project.GithubRepo,
		IssueNumber:       issue.GitHubMeta.Number,
		RemoteIssueID:     issue.GitHubMeta.GitHubIssueID,
		ActorID:           snapshot.actorID,
		ActorLogin:        snapshot.actorLogin,
		Body:              body,
		BodySHA256:        bodySHA,
		Status:            model.IssueCommentDraftStatusPending,
		CreatedAt:         now,
		ExpiresAt:         now.Add(issueCommentDraftTTL),
	}

	var result *model.IssueCommentDraft
	err = s.draftRepo.Transaction(func(tx *gorm.DB) error {
		// 先锁 Issue 行再查重：并发提请在这里串行，后到的请求看到先到的那条。
		if lockErr := repository.LockIssueRowTx(tx, issue.ID); lockErr != nil {
			return errs.ErrInternal
		}
		if existing, findErr := s.draftRepo.FindPendingDuplicateTx(tx, issue.ID, userID, snapshot.actorID, bodySHA, now); findErr == nil {
			result = existing
			return nil
		} else if !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return errs.ErrInternal
		}
		// 同内容有 sending 或结果不明（unknown）的草稿：落定前不允许再提请，
		// 否则发送中的窗口里会多出一条 pending，第一条发布后容易在远端出现
		// 第二条一样的评论。
		if _, findErr := s.draftRepo.FindBlockingDraftTx(tx, issue.ID, userID, bodySHA); findErr == nil {
			return errs.ErrCommentDraftUnresolved
		} else if !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return errs.ErrInternal
		}
		if createErr := s.draftRepo.CreateTx(tx, draft); createErr != nil {
			return errs.ErrInternal
		}
		result = draft
		return nil
	})
	if err != nil {
		return nil, err
	}
	return toCommentDraftResponse(result, now), nil
}

// commentDraftSnapshot 只读核实发布目标与发送账号：仓库数字 ID 与发送账号的
// 数字 ID / login。任一取不到就报错——草稿里存的快照是发布前复核的唯一依据，
// 不能用零值凑。
type commentDraftSnapshot struct {
	repoID     int64
	actorID    int64
	actorLogin string
}

func verifyCommentDraftTarget(ctx context.Context, client ghclient.Client) (*commentDraftSnapshot, *errs.AppError) {
	repo, err := client.FetchRepository(ctx)
	if err != nil {
		return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("核实 GitHub 仓库失败: %v", err))
	}
	if repo == nil || repo.GetID() == 0 {
		return nil, errs.New(errs.ErrGitHubAPI.Code, "核实 GitHub 仓库失败: 响应缺少仓库 ID")
	}
	user, err := client.GetAuthenticatedUser(ctx)
	if err != nil {
		return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("核实 GitHub 发送账号失败: %v", err))
	}
	if user.GetID() == 0 || user.GetLogin() == "" {
		return nil, errs.New(errs.ErrGitHubAPI.Code, "核实 GitHub 发送账号失败: 响应缺少账号身份")
	}
	return &commentDraftSnapshot{
		repoID:     repo.GetID(),
		actorID:    user.GetID(),
		actorLogin: user.GetLogin(),
	}, nil
}

func commentDraftBodySHA256(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// ListCommentDrafts 列当前用户在该 Issue 上的草稿。读取时顺带把「sending
// 超过 2 分钟」的草稿收口成 unknown——这类草稿本地已拿不到远端结果。
func (s *IssueService) ListCommentDrafts(ctx context.Context, issueID, userID string) ([]CommentDraftResponse, error) {
	issue, err := s.loadOwnedIssue(ctx, issueID, userID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if markErr := s.draftRepo.MarkStaleSendingUnknown(now.Add(-issueCommentDraftStaleSending)); markErr != nil {
		s.logger.Warn("收口超时发送草稿失败",
			zap.String("issue_id", issueID), zap.Error(markErr))
	}
	drafts, err := s.draftRepo.ListByIssueAndUser(issue.ID, userID, now, now.Add(-issueCommentDraftListWindow))
	if err != nil {
		return nil, errs.ErrInternal
	}
	resp := make([]CommentDraftResponse, 0, len(drafts))
	for i := range drafts {
		resp = append(resp, *toCommentDraftResponse(&drafts[i], now))
	}
	return resp, nil
}

// RejectCommentDraft 把有效 pending 改为 rejected。已过期的 pending 不可拒绝
// （按时间即时失效）；其他状态按冲突拒绝。
func (s *IssueService) RejectCommentDraft(ctx context.Context, issueID, draftID, userID string) (*CommentDraftResponse, error) {
	draft, err := s.loadOwnedDraft(ctx, issueID, draftID, userID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if draft.Status != model.IssueCommentDraftStatusPending {
		return nil, errs.ErrCommentDraftConflict
	}
	if !draft.ExpiresAt.After(now) {
		return nil, errs.ErrCommentDraftExpired
	}
	ok, txErr := s.transitionDraft(draft.ID, model.IssueCommentDraftStatusPending, model.IssueCommentDraftStatusRejected, map[string]interface{}{
		"handled_at":         now,
		"handled_by_user_id": userID,
	})
	if txErr != nil {
		return nil, errs.ErrInternal
	}
	if !ok {
		// 竞态：另一请求已把它抢占成 sending（或已拒绝）。
		return nil, errs.ErrCommentDraftConflict
	}
	s.logDraftAudit("reject_comment_draft", draft, userID, model.IssueCommentDraftStatusRejected)
	return s.reloadDraftResponse(draft.ID)
}

// ArchiveCommentDraft 只把 unknown 收口成 archived（人工到 GitHub 核对后确认
// 这条其实没发出去或已处理）。其他终态不可复用。
func (s *IssueService) ArchiveCommentDraft(ctx context.Context, issueID, draftID, userID string) (*CommentDraftResponse, error) {
	draft, err := s.loadOwnedDraft(ctx, issueID, draftID, userID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if draft.Status != model.IssueCommentDraftStatusUnknown {
		return nil, errs.ErrCommentDraftConflict
	}
	ok, txErr := s.transitionDraft(draft.ID, model.IssueCommentDraftStatusUnknown, model.IssueCommentDraftStatusArchived, map[string]interface{}{
		"handled_at":         now,
		"handled_by_user_id": userID,
	})
	if txErr != nil {
		return nil, errs.ErrInternal
	}
	if !ok {
		return nil, errs.ErrCommentDraftConflict
	}
	s.logDraftAudit("archive_comment_draft", draft, userID, model.IssueCommentDraftStatusArchived)
	return s.reloadDraftResponse(draft.ID)
}

// PublishCommentDraft 是唯一能触发远端评论写入的入口（仅 JWT 所有者可达）。
//
// 流程：逐项复核（用户/归属/来源/有效期/正文摘要/仓库与 Issue 身份/账号快照）
// → 条件更新 pending→sending（恰好一行才继续）→ 发一次远端写请求 →
// 远端成功先记 published 与远端 ID/URL，再同步镜像。
func (s *IssueService) PublishCommentDraft(ctx context.Context, issueID, draftID, userID string) (*CommentDraftResponse, error) {
	draft, err := s.loadOwnedDraft(ctx, issueID, draftID, userID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if draft.Status != model.IssueCommentDraftStatusPending {
		return nil, errs.ErrCommentDraftConflict
	}
	if !draft.ExpiresAt.After(now) {
		return nil, errs.ErrCommentDraftExpired
	}

	issue, err := s.loadOwnedIssue(ctx, issueID, userID)
	if err != nil {
		return nil, err
	}
	if issue.Source != model.IssueSourceGitHub || issue.GitHubMeta == nil {
		s.invalidateDraft(draft, userID)
		return nil, errs.ErrCommentDraftInvalidated
	}
	if commentDraftBodySHA256(draft.Body) != draft.BodySHA256 {
		s.invalidateDraft(draft, userID)
		return nil, errs.ErrCommentDraftInvalidated
	}

	project, err := s.projectRepo.FindByID(issue.ProjectID, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrInternal
	}
	if project.GithubOwner != draft.RepoOwner || project.GithubRepo != draft.RepoName ||
		issue.GitHubMeta.Number != draft.IssueNumber || issue.GitHubMeta.GitHubIssueID != draft.RemoteIssueID {
		s.invalidateDraft(draft, userID)
		return nil, errs.ErrCommentDraftInvalidated
	}
	tokenBytes, appErr := s.credentials.requiredGitHubToken(project)
	if appErr != nil {
		return nil, appErr
	}
	client := s.newClient(string(tokenBytes), project.GithubOwner, project.GithubRepo)

	// 只读复核：暂时失败（网络/限流）返回错误且保持 pending，让用户稍后重试；
	// 复核成功但与快照不符则置 invalidated，绝不按新目标重发。
	snapshot, appErr := verifyCommentDraftTarget(ctx, client)
	if appErr != nil {
		return nil, appErr
	}
	if snapshot.repoID != draft.RepoID || snapshot.actorID != draft.ActorID {
		s.invalidateDraft(draft, userID)
		return nil, errs.ErrCommentDraftInvalidated
	}

	// 复核要调两次 GitHub 只读接口（各最长 30s），到抢占时可能已经过期：
	// 条件更新用重新取的当前时间，过期草稿在这里被拒。
	claimNow := time.Now().UTC()
	claimed, err := s.claimDraftForSending(draft.ID, userID, claimNow)
	if err != nil {
		return nil, errs.ErrInternal
	}
	if !claimed {
		// 复核期间刚好过期：报 40938，而不是笼统的状态冲突。
		if latest, findErr := s.draftRepo.FindByID(draft.ID); findErr == nil &&
			latest.Status == model.IssueCommentDraftStatusPending && !latest.ExpiresAt.After(time.Now().UTC()) {
			return nil, errs.ErrCommentDraftExpired
		}
		return nil, errs.ErrCommentDraftConflict
	}

	sendCtx, cancel := context.WithTimeout(ctx, issueCommentDraftSendTimeout)
	defer cancel()
	created, sendErr := client.CreateIssueComment(sendCtx, draft.IssueNumber, draft.Body)
	if sendErr != nil {
		s.finishDraftSendFailure(draft, userID, sendErr)
		return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("发布 GitHub 评论失败: %v", sendErr))
	}
	if created == nil || created.GetID() == 0 {
		// 没有远端评论 ID 等于拿不到确认：按结果不明处理，不给重试。
		s.transitionDraftQuiet(draft.ID, model.IssueCommentDraftStatusSending, model.IssueCommentDraftStatusUnknown, map[string]interface{}{
			"handled_at":     time.Now().UTC(),
			"error_category": commentDraftErrorUnknown,
		})
		return nil, errs.New(errs.ErrGitHubAPI.Code, "发布 GitHub 评论失败: 响应缺少评论 ID")
	}

	publishedAt := time.Now().UTC()
	if !s.transitionDraftQuiet(draft.ID, model.IssueCommentDraftStatusSending, model.IssueCommentDraftStatusPublished, map[string]interface{}{
		"handled_at":         publishedAt,
		"handled_by_user_id": userID,
		"remote_comment_id":  created.GetID(),
		"remote_comment_url": created.GetHTMLURL(),
		"error_category":     "",
	}) {
		// 状态机不该走到这里：抢占成功后只有本请求能改动 sending 行。
		s.logger.Error("评论草稿发布状态落库未命中",
			zap.String("draft_id", draft.ID), zap.String("user_id", userID))
	}

	// 远端已成功：先记 published（上面已提交），再同步镜像。镜像失败只是本地
	// 视图落后，返回「已发布，等待同步」，绝不重发。
	if mirrorErr := s.mirrorPublishedComment(issue, userID, created); mirrorErr != nil {
		s.logger.Warn("已发布评论的本地镜像同步失败",
			zap.String("draft_id", draft.ID), zap.String("issue_id", issue.ID), zap.Error(mirrorErr))
		s.markDraftMirrorPending(draft.ID)
	}

	s.logDraftAudit("publish_comment_draft", draft, userID, model.IssueCommentDraftStatusPublished)
	return s.reloadDraftResponse(draft.ID)
}

// mirrorPublishedComment 把远端评论写回本地镜像并推进已读水位。失败只返回
// 错误，调用方据此提示「已发布，等待同步」，由既有同步补齐。
func (s *IssueService) mirrorPublishedComment(issue *model.Issue, userID string, created *ghclient.IssueComment) error {
	comment := buildGitHubIssueCommentModel(issue.ID, created)
	if err := s.mirror.recordPushedComment(issue, comment); err != nil {
		return err
	}
	// 发布者本人刚发过评论，把已读水位推到该评论时间。
	s.advanceReadWatermark(issue.ID, userID, comment.GitHubCreatedAt)
	return nil
}

// markDraftMirrorPending 在 published 行上只改 error_category 标记镜像待补。
func (s *IssueService) markDraftMirrorPending(draftID string) {
	err := s.draftRepo.Transaction(func(tx *gorm.DB) error {
		return tx.Model(&model.IssueCommentDraft{}).
			Where("id = ? AND status = ?", draftID, model.IssueCommentDraftStatusPublished).
			Update("error_category", commentDraftErrorMirrorPending).Error
	})
	if err != nil {
		s.logger.Warn("标记评论草稿镜像待补失败", zap.String("draft_id", draftID), zap.Error(err))
	}
}

// finishDraftSendFailure 按错误类别落 failed 或 unknown：4xx 是远端明确拒绝
// （确定未创建），超时/断连/5xx 与其余无法归因的情况都按结果不明处理。
func (s *IssueService) finishDraftSendFailure(draft *model.IssueCommentDraft, userID string, sendErr error) {
	now := time.Now().UTC()
	status := model.IssueCommentDraftStatusUnknown
	category := commentDraftErrorUnknown
	if code, ok := ghclient.ErrorStatus(sendErr); ok && code >= 400 && code < 500 &&
		code != http.StatusTooManyRequests && code != http.StatusRequestTimeout {
		status = model.IssueCommentDraftStatusFailed
		category = commentDraftErrorGitHubRejected
	}
	cols := map[string]interface{}{
		"handled_at":     now,
		"error_category": category,
	}
	if status == model.IssueCommentDraftStatusFailed {
		cols["handled_by_user_id"] = userID
	}
	if !s.transitionDraftQuiet(draft.ID, model.IssueCommentDraftStatusSending, status, cols) {
		s.logger.Error("评论草稿发送失败状态落库未命中",
			zap.String("draft_id", draft.ID), zap.String("status", string(status)))
	}
	s.logger.Warn("评论草稿发布失败",
		zap.String("draft_id", draft.ID),
		zap.String("issue_id", draft.IssueID),
		zap.String("status", string(status)),
		zap.Error(sendErr))
}

// claimDraftForSending 在事务里把有效 pending 抢占成 sending；恰好命中一行才
// 返回 true，这是「只发一次」的闸门。
func (s *IssueService) claimDraftForSending(draftID, userID string, now time.Time) (bool, error) {
	var claimed bool
	err := s.draftRepo.Transaction(func(tx *gorm.DB) error {
		ok, claimErr := s.draftRepo.ClaimPendingForSending(tx, draftID, userID, now)
		if claimErr != nil {
			return claimErr
		}
		claimed = ok
		return nil
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

func (s *IssueService) transitionDraft(id string, from, to model.IssueCommentDraftStatus, cols map[string]interface{}) (bool, error) {
	var ok bool
	err := s.draftRepo.Transaction(func(tx *gorm.DB) error {
		hit, transitionErr := s.draftRepo.Transition(tx, id, from, to, cols)
		if transitionErr != nil {
			return transitionErr
		}
		ok = hit
		return nil
	})
	return ok, err
}

// transitionDraftQuiet 与 transitionDraft 同义，但吞掉错误并记日志：发送路径上
// 落终态失败不该把远端已产生的副作用回滚成「再试一次」。
func (s *IssueService) transitionDraftQuiet(id string, from, to model.IssueCommentDraftStatus, cols map[string]interface{}) bool {
	ok, err := s.transitionDraft(id, from, to, cols)
	if err != nil {
		s.logger.Error("评论草稿状态流转失败",
			zap.String("draft_id", id), zap.String("from", string(from)), zap.String("to", string(to)), zap.Error(err))
		return false
	}
	return ok
}

// invalidateDraft 把复核失败的草稿置 invalidated；best-effort，不影响返回值。
func (s *IssueService) invalidateDraft(draft *model.IssueCommentDraft, userID string) {
	s.transitionDraftQuiet(draft.ID, model.IssueCommentDraftStatusPending, model.IssueCommentDraftStatusInvalidated, map[string]interface{}{
		"handled_at":         time.Now().UTC(),
		"handled_by_user_id": userID,
		"error_category":     commentDraftErrorSnapshot,
	})
}

func (s *IssueService) reloadDraftResponse(draftID string) (*CommentDraftResponse, error) {
	draft, err := s.draftRepo.FindByID(draftID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrCommentDraftNotFound
		}
		return nil, errs.ErrInternal
	}
	return toCommentDraftResponse(draft, time.Now().UTC()), nil
}

// loadOwnedDraft 按 (Issue, 草稿, 当前用户) 三元组取草稿：跨用户或错配 iid
// 一律按「不存在」处理，不给存在性探测留窗口。
func (s *IssueService) loadOwnedDraft(ctx context.Context, issueID, draftID, userID string) (*model.IssueCommentDraft, error) {
	if _, err := s.loadOwnedIssue(ctx, issueID, userID); err != nil {
		return nil, err
	}
	draft, err := s.draftRepo.FindByID(draftID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrCommentDraftNotFound
		}
		return nil, errs.ErrInternal
	}
	if draft.IssueID != issueID || draft.RequestedByUserID != userID {
		return nil, errs.ErrCommentDraftNotFound
	}
	return draft, nil
}

// loadOwnedIssue 取 Issue 并校验项目归属（与人工评论同一条链）。
func (s *IssueService) loadOwnedIssue(_ context.Context, issueID, userID string) (*model.Issue, error) {
	issue, err := s.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrIssueNotFound
		}
		return nil, errs.ErrInternal
	}
	if _, err := s.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrNotOwner
	}
	return issue, nil
}

// logDraftAudit 记一条审计：草稿 ID、操作者、目标、状态与时间。
// 不记录正文与凭据。
func (s *IssueService) logDraftAudit(action string, draft *model.IssueCommentDraft, userID string, status model.IssueCommentDraftStatus) {
	s.logger.With(zap.String("user_id", userID)).Info("issue comment draft",
		zap.String("action", action),
		zap.String("draft_id", draft.ID),
		zap.String("issue_id", draft.IssueID),
		zap.String("target", fmt.Sprintf("%s/%s#%d", draft.RepoOwner, draft.RepoName, draft.IssueNumber)),
		zap.String("status", string(status)),
	)
}

// CommentDraftReviewURL 拼评论草稿的 Web 审核链接：服务配置的 Web 地址 +
// /projects/{pid}/issues/{iid}?commentDraft={did}。链接里没有任何授权秘密，
// 打开它不发送任何远端请求（INT-252）。
func (s *IssueService) CommentDraftReviewURL(ctx context.Context, issueID, draftID string) string {
	issue, err := s.issueRepo.FindByID(issueID)
	if err != nil {
		return ""
	}
	base := ""
	if s.publicURL != nil {
		base = strings.TrimRight(s.publicURL.PublicURL(ctx), "/")
	}
	return fmt.Sprintf("%s/projects/%s/issues/%s?commentDraft=%s", base, issue.ProjectID, issueID, draftID)
}

// api 契约类型别名在此确认（CommentDraftResponse 见 api_types.go）。
var _ = api.IssueCommentDraft{}
