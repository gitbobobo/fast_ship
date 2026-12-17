package service

import (
	"context"
	"errors"
	"fmt"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	ghclient "github.com/godbobo/fast_ship/server/internal/pkg/github"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"strings"
	"time"
)

func (s *IssueService) ListComments(issueID, userID string, page, pageSize int) ([]IssueCommentResponse, int64, error) {
	issue, err := s.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, errs.ErrIssueNotFound
		}
		return nil, 0, errs.ErrInternal
	}
	if _, err := s.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, errs.ErrProjectNotFound
		}
		return nil, 0, errs.ErrNotOwner
	}
	comments, total, err := s.commentRepo.List(issueID, page, pageSize)
	if err != nil {
		return nil, 0, errs.ErrInternal
	}

	resp := make([]IssueCommentResponse, 0, len(comments))
	for _, comment := range comments {
		resp = append(resp, toIssueCommentResponse(comment))
	}
	return resp, total, nil
}

// CreateInternalComment 是人工（Web JWT）发评论的入口：GitHub 来源 Issue 立即
// 发远端并写回镜像，internal Issue 存本地。
//
// MCP 不走这里：MCP 对 GitHub 来源 Issue 只能提请草稿（CreateMCPComment），
// 否则「先看来源、再调通用方法」的逻辑迟早会被复用到不该发的入口上（INT-252）。
func (s *IssueService) CreateInternalComment(issueID, userID string, req CreateInternalIssueCommentRequest, actor string) (*IssueCommentResponse, error) {
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return nil, errs.ErrInvalidParams
	}

	issue, err := s.loadOwnedIssue(context.Background(), issueID, userID)
	if err != nil {
		return nil, err
	}
	if issue.Source == model.IssueSourceGitHub {
		if issue.GitHubMeta == nil {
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
		createdComment, err := client.CreateIssueComment(context.Background(), issue.GitHubMeta.Number, body)
		if err != nil {
			return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("创建 GitHub Issue 评论失败: %v", err))
		}

		comment := buildGitHubIssueCommentModel(issue.ID, createdComment)
		if err := s.mirror.recordPushedComment(issue, comment); err != nil {
			return nil, err
		}
		// 用户自己发的评论把已读水位推到该评论时间，这条 Issue 顺带变已读
		s.advanceReadWatermark(issueID, userID, comment.GitHubCreatedAt)

		s.logger.With(zap.String("user_id", userID)).Info("issue comment created",
			zap.String("action", "create_comment"),
			zap.String("issue_id", issueID),
			zap.String("user_id", userID),
			zap.String("actor", actor),
			zap.String("source", "github"),
		)
		resp := toIssueCommentResponse(*comment)
		return &resp, nil
	}
	if issue.Source != model.IssueSourceInternal {
		return nil, errs.ErrIssueReadOnly
	}
	// 人工入口沿用原行为：存原始正文（空白已在校验阶段拦下）。
	return s.createLocalInternalComment(context.Background(), issue, userID, req.Body, actor, "")
}

// createLocalInternalComment 只做 internal Issue 的本地落库：不判断来源、不碰
// 远端、不查凭据。MCP 与人工入口共用这一份逻辑，调用方各自负责自己的前置检查
// （INT-252）。idempotencyKey 非空时随行落库，由唯一索引保证重试收敛。
func (s *IssueService) createLocalInternalComment(_ context.Context, issue *model.Issue, userID, body, actor, idempotencyKey string) (*IssueCommentResponse, error) {
	user, err := s.userRepo.FindByID(userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrUserNotFound
		}
		return nil, errs.ErrInternal
	}

	commentID, err := s.commentRepo.NextSyntheticCommentID(issue.ID)
	if err != nil {
		return nil, errs.ErrInternal
	}
	now := time.Now().UTC()
	comment := &model.IssueComment{
		ID:              uuid.NewString(),
		IssueID:         issue.ID,
		Source:          model.IssueSourceInternal,
		AuthorUserID:    userID,
		GitHubCommentID: commentID,
		Body:            body,
		BodyHTML:        "",
		AuthorLogin:     user.Username,
		AuthorAvatarURL: "",
		GitHubCreatedAt: now,
		GitHubUpdatedAt: now,
		IdempotencyKey:  idempotencyKey,
	}

	if err := s.commentRepo.Create(comment); err != nil {
		// 幂等键撞唯一索引：另一请求已经落库，回读那条。
		if idempotencyKey != "" {
			if existing, findErr := s.commentRepo.FindByIdempotencyKey(issue.ID, idempotencyKey); findErr == nil {
				dup := toIssueCommentResponse(*existing)
				return &dup, nil
			}
		}
		return nil, errs.ErrInternal
	}

	issue.UpdatedAt = now
	if err := s.issueRepo.Save(issue); err != nil {
		return nil, errs.ErrInternal
	}

	s.logger.With(zap.String("user_id", userID)).Info("issue comment created",
		zap.String("action", "create_comment"),
		zap.String("issue_id", issue.ID),
		zap.String("user_id", userID),
		zap.String("actor", actor),
		zap.String("source", "internal"),
	)
	resp := toIssueCommentResponse(*comment)
	return &resp, nil
}

// CreateInternalCommentIdempotent is used by durable workflows. The key is
// persisted with the local comment after the side effect; the local unique
// constraint and remote marker lookup make retries converge on that effect.
func (s *IssueService) CreateInternalCommentIdempotent(issueID, userID string, req CreateInternalIssueCommentRequest, actor, idempotencyKey string) (*IssueCommentResponse, error) {
	return s.CreateInternalCommentIdempotentContext(context.Background(), issueID, userID, req, actor, idempotencyKey)
}

// CreateInternalCommentIdempotentContext 是 Context 版本：GitHub 评论的网络
// 调用在调用方 context 之上加预算（机器人后台 worker 取消用，INT-101）；
// 旧签名委托此处。
func (s *IssueService) CreateInternalCommentIdempotentContext(parent context.Context, issueID, userID string, req CreateInternalIssueCommentRequest, actor, idempotencyKey string) (*IssueCommentResponse, error) {
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return nil, errs.ErrInvalidParams
	}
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
	if idempotencyKey != "" {
		if existing, findErr := s.commentRepo.FindByIdempotencyKey(issueID, idempotencyKey); findErr == nil {
			resp := toIssueCommentResponse(*existing)
			return &resp, nil
		} else if !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return nil, errs.ErrInternal
		}
	}

	if issue.Source == model.IssueSourceGitHub {
		if issue.GitHubMeta == nil {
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
		ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
		defer cancel()
		commentBody := body
		var createdComment *ghclient.IssueComment
		if idempotencyKey != "" {
			marker := fmt.Sprintf("<!-- fast-ship-hook:%s -->", idempotencyKey)
			for page := 1; createdComment == nil; {
				items, nextPage, listErr := client.ListIssueComments(ctx, issue.GitHubMeta.Number, page, 100)
				if listErr != nil {
					return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("查询 GitHub Issue 评论失败: %v", listErr))
				}
				for _, item := range items {
					if item != nil && strings.Contains(item.GetBody(), marker) {
						createdComment = item
						break
					}
				}
				if nextPage == 0 {
					break
				}
				page = nextPage
			}
			if createdComment == nil {
				commentBody += "\n\n" + marker
			}
		}
		if createdComment == nil {
			createdComment, err = client.CreateIssueComment(ctx, issue.GitHubMeta.Number, commentBody)
			if err != nil {
				return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("创建 GitHub Issue 评论失败: %v", err))
			}
		}
		comment := buildGitHubIssueCommentModel(issue.ID, createdComment)
		comment.IdempotencyKey = idempotencyKey
		if err := s.mirror.recordPushedComment(issue, comment); err != nil {
			return nil, err
		}
		resp := toIssueCommentResponse(*comment)
		return &resp, nil
	}
	if issue.Source != model.IssueSourceInternal {
		return nil, errs.ErrIssueReadOnly
	}
	resp, createErr := s.createLocalInternalComment(parent, issue, userID, body, actor, idempotencyKey)
	if createErr != nil {
		return nil, createErr
	}
	return resp, nil
}

func (s *IssueService) ListTimeline(issueID, userID string, page, pageSize int) ([]IssueTimelineEventResponse, int64, error) {
	issue, err := s.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, errs.ErrIssueNotFound
		}
		return nil, 0, errs.ErrInternal
	}
	if _, err := s.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, errs.ErrProjectNotFound
		}
		return nil, 0, errs.ErrNotOwner
	}
	if issue.Source != model.IssueSourceGitHub || issue.GitHubMeta == nil {
		return []IssueTimelineEventResponse{}, 0, nil
	}

	events, total, err := s.timelineRepo.List(issueID, false, page, pageSize)
	if err != nil {
		return nil, 0, errs.ErrInternal
	}

	resp := make([]IssueTimelineEventResponse, 0, len(events))
	for _, event := range events {
		resp = append(resp, toIssueTimelineResponse(event))
	}
	return resp, total, nil
}
