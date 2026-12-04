package service

import (
	"context"
	"errors"

	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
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
