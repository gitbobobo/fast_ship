package service

import (
	"context"
	"errors"

	"github.com/godbobo/fast_ship/server/internal/model"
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

// ResolveAnnotationProjectAccess 轻量解析截图标注归属（INT-247 第二阶段）：
// 只查标注行、其所属项目行，不打开图片文件、不占裁剪解码闸——授权前置
// 不该为一次 403 付出解码的代价。标注不存在、项目不存在、项目不归属当前
// 用户一律返回 ErrScreenshotAnnotationNotFound，与既有标注工具的错误口径
// 一致，不给存在性探测留残余窗口。返回归属项目 ID 与所属截图 ID，供后续
// scope 判定与 crop/full 图片读取。
func (s *ScreenshotAnnotationService) ResolveAnnotationProjectAccess(ctx context.Context, annotationID, userID string) (projectID, screenID string, err error) {
	annotation, err := s.annotationRepo.FindByID(annotationID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", errs.ErrScreenshotAnnotationNotFound
		}
		return "", "", errs.ErrInternal
	}
	if _, err := s.projectRepo.FindByID(annotation.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", errs.ErrScreenshotAnnotationNotFound
		}
		return "", "", errs.ErrInternal
	}
	return annotation.ProjectID, annotation.ScreenID, nil
}

// ResolveScreenProjectAccess 轻量解析截图（界面）归属（INT-247 第二阶段）：
// 只查截图行与其归属项目行，不打开存储文件。截图不存在、项目不存在、项目
// 不归属当前用户一律返回 ErrScreenshotScreenNotFound。返回归属项目 ID 供
// 后续 scope 判定。
func (s *ScreenshotService) ResolveScreenProjectAccess(ctx context.Context, screenID, userID string) (string, error) {
	screen, err := s.screenshotRepo.FindScreenByID(screenID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", errs.ErrScreenshotScreenNotFound
		}
		return "", errs.ErrInternal
	}
	if _, err := s.projectRepo.FindByID(screen.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", errs.ErrScreenshotScreenNotFound
		}
		return "", errs.ErrInternal
	}
	return screen.ProjectID, nil
}

// ResolveAttachmentProjectAccess 轻量解析问题附件归属（INT-247 第二阶段）：
// 只查附件行、issue 行与项目行，不打开文件。附件、issue 或项目任一不存在，
// 或项目不归属当前用户，一律返回 ErrIssueAttachmentNotFound——与附件工具的
// 统一文案一致，不泄露「存在但无权」。返回归属项目 ID 与 issue ID。
func (s *IssueAttachmentService) ResolveAttachmentProjectAccess(ctx context.Context, attachmentID, userID string) (projectID, issueID string, err error) {
	attachment, err := s.attachmentRepo.FindByID(attachmentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", errs.ErrIssueAttachmentNotFound
		}
		return "", "", errs.ErrInternal
	}
	issue, err := s.issueRepo.FindByID(attachment.IssueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 附件还在而 issue 已被并发删除：与不存在同一文案
			return "", "", errs.ErrIssueAttachmentNotFound
		}
		return "", "", errs.ErrInternal
	}
	if _, err := s.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", errs.ErrIssueAttachmentNotFound
		}
		return "", "", errs.ErrInternal
	}
	return issue.ProjectID, issue.ID, nil
}

// ListUserProjects 返回该用户名下的全部项目（INT-247 第二阶段）：list_projects
// 工具用它圈定「令牌 scope 覆盖」的候选集，工具层再按 scope 过滤与标注
// access 级别。
func (s *IssueService) ListUserProjects(ctx context.Context, userID string) ([]model.Project, error) {
	resolved := s.withRepos(ctx)
	projects, err := resolved.projectRepo.ListByUser(userID)
	if err != nil {
		return nil, s.loadStoreErr("mcp_user_projects", err)
	}
	return projects, nil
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
