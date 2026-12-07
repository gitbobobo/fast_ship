package service

import (
	"context"
	"errors"

	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// MCP 工具层的授权前置校验（INT-245）：先确认用户对目标项目有访问权，再判定
// OAuth scope。顺序不能反——把「项目不属于你」和「scope 不够」区分开，才不会
// 通过 scope 挑战泄露其他用户项目的存在。

// EnsureProjectAccess 校验项目存在且属于该用户。不存在与不属于当前用户返回
// 同一个 ErrProjectNotFound（不泄露归属）。
func (s *IssueService) EnsureProjectAccess(ctx context.Context, projectID, userID string) error {
	resolved := s.withRepos(ctx)
	if _, err := resolved.projectRepo.FindByID(projectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errs.ErrProjectNotFound
		}
		return s.loadStoreErr("mcp_project_find", err)
	}
	return nil
}

// ResolveIssueProjectAccess 轻量解析 issue 归属（INT-247）：只查 issue 行
// 与其归属项目行，不加载 meta/checklist/附件/截图标注等详情数据——授权前置
// 不该为一次 403 付出详情读的代价（旧截图缺尺寸时还会打开存储文件）。
// issue 不存在、项目不存在、项目不归属当前用户一律返回 ErrIssueNotFound：
// issue 级工具对「不存在」与「存在但无权」给同一文案，攻击者无法用错误
// 差异探测某个 UUID 是否存在。返回归属项目 ID 供后续 scope 判定。
func (s *IssueService) ResolveIssueProjectAccess(ctx context.Context, issueID, userID string) (string, error) {
	resolved := s.withRepos(ctx)
	issue, err := resolved.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", errs.ErrIssueNotFound
		}
		return "", s.loadStoreErr("mcp_issue_find", err, zap.String("issue_id", issueID))
	}
	if _, err := resolved.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", errs.ErrIssueNotFound
		}
		return "", s.loadStoreErr("mcp_issue_project_find", err, zap.String("issue_id", issueID))
	}
	return issue.ProjectID, nil
}

// AccessibleProjectIDs 返回该用户自己的项目 ID 集合，供 scope 挑战只列出
// 用户仍然能访问的项目。
func (s *IssueService) AccessibleProjectIDs(ctx context.Context, userID string) (map[string]bool, error) {
	resolved := s.withRepos(ctx)
	projects, err := resolved.projectRepo.ListByUser(userID)
	if err != nil {
		return nil, s.loadStoreErr("mcp_accessible_projects", err)
	}
	ids := make(map[string]bool, len(projects))
	for _, project := range projects {
		ids[project.ID] = true
	}
	return ids, nil
}
