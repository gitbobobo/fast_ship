package service

import (
	"context"
	"errors"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
)

// MCP 发现阶段工具（INT-247 第二阶段）：list_projects / list_labels。
// list_projects 不需要项目 scope 才能调用——它只返回令牌 scope 覆盖的
// 项目，本身就是 scope 的可见面；list_labels 仍按项目级 read 管控。

type mcpListProjectsIn struct {
	// IncludeShelved 缺省 false：搁置项目默认不出现在的挑选面里。
	IncludeShelved bool `json:"include_shelved,omitempty" jsonschema:"是否包含搁置中的项目，缺省 false"`
}

type mcpListLabelsIn struct {
	ProjectID string `json:"project_id" jsonschema:"项目 ID（UUID），必填"`
}

// registerDiscoveryTools 登记发现阶段工具：项目清单与可用的标签/指派人/
// 里程碑选项。授权前置与其它工具同序：先归属（用户自己的项目），后 scope。
func (s *MCPService) registerDiscoveryTools(server *mcpsdk.Server, auth *OAuthAccessTokenInfo, rec *MCPToolErrorRecorder) {
	userID := ""
	scopes := ""
	if auth != nil {
		userID = auth.UserID
		scopes = auth.Scopes
	}

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "list_projects",
		Description: "列出当前令牌可访问的 Fast Ship 项目（含 access 级别 read/write）。挑不到项目时先调它，不要猜测项目 ID；需要写项目时认准 access=write",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpListProjectsIn) (*mcpsdk.CallToolResult, any, error) {
		projects, err := s.issues.ListUserProjects(ctx, userID)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		now := time.Now()
		items := make([]map[string]any, 0, len(projects))
		for i := range projects {
			project := &projects[i]
			shelved := project.IsShelved(now)
			if shelved && !in.IncludeShelved {
				continue
			}
			// 只返回令牌 scope 覆盖的项目；access 反映最高级别
			//（write 隐含 read，见 ScopeHasWrite/ScopeHasRead）。
			access := ""
			switch {
			case ScopeHasWrite(scopes, project.ID):
				access = "write"
			case ScopeHasRead(scopes, project.ID):
				access = "read"
			default:
				continue
			}
			items = append(items, map[string]any{
				"id":           project.ID,
				"name":         project.Name,
				"description":  project.Description,
				"github_owner": project.GithubOwner,
				"github_repo":  project.GithubRepo,
				"is_shelved":   shelved,
				"access":       access,
			})
		}
		return nil, map[string]any{"projects": items}, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "list_labels",
		Description: "列出项目可用的标签、指派人与里程碑选项。配了 GitHub 仓库时标签来自仓库（带颜色），否则回退站内已在用的标签名（source 字段标注来源）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpListLabelsIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issues.EnsureProjectAccess(ctx, in.ProjectID, userID); err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, in.ProjectID, false); err != nil {
			return nil, nil, err
		}
		// assignees/milestones 恒来自 GetFilterOptions（站内已在用的值）；
		// 标签的回退口径也直接复用它，不重复查库。
		opts, err := s.issues.GetFilterOptions(in.ProjectID, userID)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		labels, source := s.mcpLabelOptions(in.ProjectID, userID, opts)
		return nil, map[string]any{
			"labels":     labels,
			"assignees":  opts.Assignees,
			"milestones": opts.Milestones,
			"source":     source,
		}, nil
	})
}

// mcpLabelOptions 解析标签选项：项目配了 GitHub 仓库时先用仓库标签（带
// color/description）；获取失败或为空时回退站内标签名（opts.Labels，
// color/description 为空串），回退记一条 warn（不带任何凭证内容）。
// 未配 GitHub 仓库（ErrProjectGitHubNotConfigured）不算失败，静默回退。
func (s *MCPService) mcpLabelOptions(projectID, userID string, opts *IssueFilterOptionsResponse) ([]IssueLabelResponse, string) {
	repoLabels, err := s.issues.GetRepositoryLabels(projectID, userID)
	if err == nil && len(repoLabels) > 0 {
		return repoLabels, "repo"
	}
	if err != nil && !errors.Is(err, errs.ErrProjectGitHubNotConfigured) {
		s.issues.logger.Warn("MCP list_labels 读取 GitHub 仓库标签失败，回退站内标签",
			zap.String("project_id", projectID), zap.String("user_id", userID), zap.Error(err))
	} else {
		s.issues.logger.Warn("MCP list_labels 未用仓库标签，回退站内标签",
			zap.String("project_id", projectID), zap.String("user_id", userID))
	}
	labels := make([]IssueLabelResponse, 0, len(opts.Labels))
	for _, name := range opts.Labels {
		labels = append(labels, IssueLabelResponse{Name: name})
	}
	return labels, "project"
}
