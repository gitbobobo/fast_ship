package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// toIssueListQuery 把 service 层过滤器映射为 repository 的查询条件；
// q 在此统一 TrimSpace，repository 收到的 Query 保证已归一化。
func toIssueListQuery(projectID string, filters IssueListFilters) repository.IssueListQuery {
	return repository.IssueListQuery{
		ProjectID: projectID,
		State:     filters.State,
		Source:    filters.Source,
		Workflow:  filters.Workflow,
		Query:     strings.TrimSpace(filters.Query),
		Label:     filters.Label,
		Assignee:  filters.Assignee,
		Milestone: filters.Milestone,
	}
}

// List 过滤、排序、分页全部下推 SQL（INT-106）：带 q 时单条 SQL 同时取 total
// 与本页（INT-212，免付两次搜索过滤成本），无 q 时 COUNT + 分页 SELECT；
// meta/shipHook/未读/PR 聚合只按本页 Issue 查询，读盘量与项目 Issue 总量解耦。
// 列表响应不携带正文（Body/BodyHtml 为空串，详情走 Get）。page 超过末页时
// 返回空切片且 total 不变，与迁移前一致。
// ctx 为请求 context（handler 传 c.Request.Context()），nil 退化为 Background：
// 归属校验与全部分页读库走 ctx 绑定的仓库视图，借连接等待随请求取消
// （INT-187 热点口径），失败经 loadStoreErr 归类。
func (s *IssueService) List(ctx context.Context, projectID, userID string, filters IssueListFilters, page, pageSize int) ([]IssueResponse, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := s.withRepos(ctx)

	if _, err := resolved.projectRepo.FindByID(projectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, errs.ErrProjectNotFound
		}
		return nil, 0, s.loadStoreErr("list_project_find", err)
	}

	query := toIssueListQuery(projectID, filters)
	offset := (page - 1) * pageSize
	if offset < 0 {
		offset = 0
	}
	pageIssues, total, err := resolved.issueRepo.ListFilteredWithTotal(query, filters.Sort, offset, pageSize)
	if err != nil {
		return nil, 0, s.loadStoreErr("list_issues", err)
	}

	metaByIssueID, err := resolved.internalMetaByIssueIDs(pageIssues)
	if err != nil {
		return nil, 0, s.loadStoreErr("list_internal_meta", err)
	}

	labelMap, err := resolved.buildLabelMap(projectID)
	if err != nil {
		return nil, 0, s.loadStoreErr("list_labels", err)
	}

	shipHooksByIssueID, err := resolved.shipHookService.shipHooksByIssueIDs(pageIssues)
	if err != nil {
		return nil, 0, s.loadStoreErr("list_ship_hooks", err)
	}

	unread, err := resolved.unreadCountsByIssueIDs(userID, pageIssues)
	if err != nil {
		return nil, 0, s.loadStoreErr("list_unread", err)
	}

	pullRequestSummaries, err := resolved.pullRequestSummariesByIssueIDs(pageIssues)
	if err != nil {
		return nil, 0, s.loadStoreErr("list_pr_summaries", err)
	}

	resp := make([]IssueResponse, 0, len(pageIssues))
	for _, issue := range pageIssues {
		item := s.toIssueResponse(
			issue,
			metaByIssueID[issue.ID],
			nil,
			labelMap,
			shipHooksByIssueID[issue.ID],
			int(unread[issue.ID]),
		)
		summary := pullRequestSummaries[issue.ID]
		item.PullRequestSummary = &IssuePullRequestSummaryResponse{
			Total:  summary.Total,
			Open:   summary.Open,
			Merged: summary.Merged,
		}
		resp = append(resp, item)
	}
	return resp, total, nil
}

// CountIssues 与 List 同口径（INT-187）：归属校验与计数读库随请求 ctx 取消，
// nil ctx 退化为 Background。
func (s *IssueService) CountIssues(ctx context.Context, projectID, userID string, filters IssueListFilters) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := s.withRepos(ctx)

	if _, err := resolved.projectRepo.FindByID(projectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, errs.ErrProjectNotFound
		}
		return 0, s.loadStoreErr("count_project_find", err)
	}

	total, err := resolved.issueRepo.CountFiltered(toIssueListQuery(projectID, filters))
	if err != nil {
		return 0, s.loadStoreErr("count_issues", err)
	}
	return total, nil
}

// GetFilterOptions 走只读投影查询（INT-106）：不读整行 Issue，只取两张 meta 表的
// 标签/指派人/里程碑 JSON，去重与排序行为与迁移前一致。
func (s *IssueService) GetFilterOptions(projectID, userID string) (*IssueFilterOptionsResponse, error) {
	if _, err := s.projectRepo.FindByID(projectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrInternal
	}

	sources, err := s.issueRepo.ListFilterOptionSources(projectID)
	if err != nil {
		return nil, errs.ErrInternal
	}

	labelSet := make(map[string]struct{})
	assigneeSet := make(map[string]struct{})
	milestoneSet := make(map[string]struct{})

	for _, source := range sources {
		for _, name := range extractLabelNames(source.LabelsJSON) {
			if name != "" {
				labelSet[name] = struct{}{}
			}
		}
		for _, assignee := range parseJSON[[]issueUserPayload](source.AssigneesJSON) {
			if assignee.Login != "" {
				assigneeSet[assignee.Login] = struct{}{}
			}
		}
		if milestone := parseJSON[*issueMilestonePayload](source.MilestoneJSON); milestone != nil && milestone.Title != "" {
			milestoneSet[milestone.Title] = struct{}{}
		}
		for _, name := range extractLabelNames(source.InternalLabelsJSON) {
			if name != "" {
				labelSet[name] = struct{}{}
			}
		}
	}

	return &IssueFilterOptionsResponse{
		Labels:     sortedKeys(labelSet),
		Assignees:  sortedKeys(assigneeSet),
		Milestones: sortedKeys(milestoneSet),
	}, nil
}

func (s *IssueService) GetRepositoryLabels(projectID, userID string) ([]IssueLabelResponse, error) {
	project, err := s.projectRepo.FindByID(projectID, userID)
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

	cached, err := s.githubRepoLabelRepo.ListByProject(projectID)
	if err == nil && len(cached) > 0 {
		labels := make([]IssueLabelResponse, 0, len(cached))
		for _, item := range cached {
			labels = append(labels, IssueLabelResponse{
				Name:        item.Name,
				Color:       item.Color,
				Description: item.Description,
			})
		}
		return labels, nil
	}

	client := s.newClient(string(tokenBytes), project.GithubOwner, project.GithubRepo)
	const perPage = 100
	page := 1
	labelsByKey := make(map[string]IssueLabelResponse)

	for {
		items, nextPage, err := client.ListRepositoryLabels(context.Background(), page, perPage)
		if err != nil {
			return nil, errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("获取 GitHub 标签失败: %v", err))
		}

		for _, item := range items {
			if item == nil {
				continue
			}
			name := strings.TrimSpace(item.GetName())
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			if _, ok := labelsByKey[key]; ok {
				continue
			}
			labelsByKey[key] = IssueLabelResponse{
				Name:        name,
				Color:       item.GetColor(),
				Description: item.GetDescription(),
			}
		}

		if nextPage == 0 {
			break
		}
		page = nextPage
	}

	labels := make([]IssueLabelResponse, 0, len(labelsByKey))
	for _, item := range labelsByKey {
		labels = append(labels, item)
	}
	sort.Slice(labels, func(i, j int) bool {
		return strings.ToLower(labels[i].Name) < strings.ToLower(labels[j].Name)
	})

	now := time.Now().UTC()
	for _, item := range labels {
		if err := s.githubRepoLabelRepo.Save(&model.GitHubRepoLabel{
			ProjectID:   projectID,
			Name:        item.Name,
			Color:       item.Color,
			Description: item.Description,
			SyncedAt:    now,
		}); err != nil {
			s.logger.With(zap.String("user_id", userID)).Warn("缓存仓库标签失败", zap.String("project_id", projectID), zap.String("label", item.Name), zap.Error(err))
		}
	}

	return labels, nil
}

func (s *IssueService) GetSyncState(projectID, userID string) (*IssueSyncStateResponse, error) {
	if _, err := s.projectRepo.FindByID(projectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrInternal
	}

	state, err := s.syncStateRepo.GetOrCreate(projectID)
	if err != nil {
		return nil, errs.ErrInternal
	}

	return toIssueSyncStateResponse(state), nil
}

func (s *IssueService) Get(issueID, userID string) (*IssueResponse, error) {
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

	meta, err := s.loadInternalMeta(issue.ID)
	if err != nil {
		return nil, err
	}
	checklist, err := s.loadChecklist(issue.ID)
	if err != nil {
		return nil, err
	}

	shipHook, err := s.shipHookService.loadShipHook(issue.ID)
	if err != nil {
		return nil, err
	}

	attachments, err := s.attachmentRepo.ListByIssueID(issue.ID)
	if err != nil {
		return nil, errs.ErrInternal
	}

	resp := s.toIssueResponse(*issue, meta, checklist, nil, shipHook, 0)
	if len(attachments) > 0 {
		resp.Attachments = toIssueAttachmentResponses(attachments)
	}

	annotations, err := s.annotationRepo.ListByIssueID(issue.ID)
	if err != nil {
		return nil, errs.ErrInternal
	}
	if len(annotations) > 0 {
		related, err := s.annotationRepo.LoadRelated(annotations)
		if err != nil {
			return nil, errs.ErrInternal
		}
		resp.ScreenshotAnnotations = assembleScreenshotAnnotations(
			annotations, related,
			map[string]model.Issue{issue.ID: *issue},
			func(screen *model.ScreenshotScreen) (int, int) {
				return resolveScreenshotDims(s.storage, screen)
			},
		)
	}
	return &resp, nil
}
