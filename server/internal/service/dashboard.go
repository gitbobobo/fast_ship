package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/repository"
)

const (
	dashboardResolvedWindowDays = 30
	dashboardCycleTimeMax       = 5
)

// codeStatsReader 仪表盘对代码统计的只读窄接口（CodeRepoStatsRepository 实现）。
// 读侧绝不现场克隆或统计：所有数据都来自采集器每小时落库的快照。
type codeStatsReader interface {
	// ListUserProjects 当前用户未搁置项目的代码仓绑定视图（含未绑定项目）。
	ListUserProjects(userID string) ([]repository.CodeProjectRef, error)
	// ListByRepoKeys 按 repo_key 批量取采集状态与统计结果。
	ListByRepoKeys(keys []string) ([]model.CodeRepoSync, error)
	// ListDailyByRepoKeys 按 repo_key 批量取逐日增删行。
	ListDailyByRepoKeys(keys []string) ([]model.CodeRepoDailyChange, error)
}

type DashboardService struct {
	dashboardRepo *repository.DashboardRepository
	codeStats     codeStatsReader
}

// NewDashboardService 组装仪表盘聚合；codeStats 为代码规模/代码变更两块的
// 只读来源，nil 时两块按降级返回（结构完整，不 500）。
func NewDashboardService(
	dashboardRepo *repository.DashboardRepository,
	codeStats codeStatsReader,
) *DashboardService {
	return &DashboardService{dashboardRepo: dashboardRepo, codeStats: codeStats}
}

func (s *DashboardService) GetOverview(ctx context.Context, userID string) (*DashboardOverviewResponse, error) {
	openCounts, err := s.dashboardRepo.GetOpenIssueCounts(userID)
	if err != nil {
		return nil, errs.ErrInternal
	}

	today := time.Now().UTC().Truncate(24 * time.Hour)
	startInclusive := today.AddDate(0, 0, -(dashboardResolvedWindowDays - 1))
	endExclusive := today.AddDate(0, 0, 1)

	resolvedCounts, err := s.dashboardRepo.GetDailyResolvedCounts(userID, startInclusive, endExclusive)
	if err != nil {
		return nil, errs.ErrInternal
	}

	resolvedByDate := make(map[string]int, len(resolvedCounts))
	for _, row := range resolvedCounts {
		resolvedByDate[row.Date] = row.ResolvedCount
	}

	resp := &DashboardOverviewResponse{
		OpenIssuesByProject: make([]DashboardProjectOpenIssuePoint, 0, len(openCounts)),
		DailyResolved:       make([]DashboardDailyResolvedPoint, 0, dashboardResolvedWindowDays),
	}

	for _, row := range openCounts {
		resp.OpenIssuesByProject = append(resp.OpenIssuesByProject, DashboardProjectOpenIssuePoint{
			ProjectId:      row.ProjectID,
			ProjectName:    row.ProjectName,
			OpenIssueCount: row.OpenIssueCount,
		})
	}

	for offset := 0; offset < dashboardResolvedWindowDays; offset++ {
		current := startInclusive.AddDate(0, 0, offset)
		date := current.Format("2006-01-02")
		resp.DailyResolved = append(resp.DailyResolved, DashboardDailyResolvedPoint{
			Date:          date,
			ResolvedCount: resolvedByDate[date],
		})
	}

	// 流转效率（阶段二）：与 daily_resolved 共用同一 UTC 窗口。
	resp.Flow = s.buildFlow(userID, startInclusive, endExclusive)

	// 代码规模与代码变更（INT-250）：只读采集快照，两块独立降级。
	resp.CodeScale = s.buildCodeScale(userID)
	resp.CodeChanges = s.buildCodeChanges(userID)

	return resp, nil
}

// buildFlow 流转效率聚合：待办分桶、internal 新建趋势、周期中位数与积压
// 年龄。任一子查询失败整块降级（complete=false、计数清零、结构仍完整），
// 绝不 500——前端据此显示「暂不可用」而不是误读成零。
func (s *DashboardService) buildFlow(userID string, startInclusive, endExclusive time.Time) *api.DashboardFlow {
	degraded := func() *api.DashboardFlow {
		return &api.DashboardFlow{
			Complete:           api.Ptr(false),
			DailyCreated:       make([]api.DashboardDailyCreatedPoint, 0, dashboardResolvedWindowDays),
			CycleTimeByProject: []api.DashboardCycleTimeProject{},
			BacklogAge:         api.DashboardBacklogAge{},
		}
	}

	// Flow 五项聚合（待办/进行中两桶 + 积压年龄三档）由
	// repository.GetFlowIssueStats 单次扫描取齐：口径与拆分前的
	// GetWorkflowBuckets + GetBacklogAge 逐谓词一致，任一失败整块降级不变。
	today := time.Now().UTC().Truncate(24 * time.Hour)
	flowStats, err := s.dashboardRepo.GetFlowIssueStats(userID,
		today.AddDate(0, 0, -7), today.AddDate(0, 0, -30))
	if err != nil {
		return degraded()
	}

	createdRows, err := s.dashboardRepo.GetDailyCreatedCounts(userID, startInclusive, endExclusive)
	if err != nil {
		return degraded()
	}
	createdByDate := make(map[string]int, len(createdRows))
	for _, row := range createdRows {
		createdByDate[row.Date] = row.CreatedCount
	}
	dailyCreated := make([]api.DashboardDailyCreatedPoint, 0, dashboardResolvedWindowDays)
	for offset := 0; offset < dashboardResolvedWindowDays; offset++ {
		date := startInclusive.AddDate(0, 0, offset).Format("2006-01-02")
		dailyCreated = append(dailyCreated, api.DashboardDailyCreatedPoint{
			Date: date, CreatedCount: createdByDate[date],
		})
	}

	samples, err := s.dashboardRepo.GetCycleTimeSamples(userID, startInclusive, endExclusive)
	if err != nil {
		return degraded()
	}

	return &api.DashboardFlow{
		TodoCount:          flowStats.TodoCount,
		InProgressCount:    flowStats.InProgressCount,
		DailyCreated:       dailyCreated,
		CycleTimeByProject: dashboardCycleTimeByProject(samples, dashboardCycleTimeMax),
		BacklogAge:         api.DashboardBacklogAge{Under7d: flowStats.Under7d, D7To30d: flowStats.D7To30d, Over30d: flowStats.Over30d},
	}
}

// dashboardCycleTimeByProject 按项目聚合周期样本：零时长（started==completed，
// 常见为同步回填）剔除；中位数在 Go 内算（防空切片与 SQL 方言差异，偶数样本
// 取中间两数均值）；按 completed_count 降序、项目名升序取前 limit。
func dashboardCycleTimeByProject(samples []repository.DashboardCycleTimeSample, limit int) []api.DashboardCycleTimeProject {
	durations := make(map[string][]float64)
	names := make(map[string]string, len(samples))
	for _, sample := range samples {
		if !sample.CompletedAt.After(sample.StartedAt) {
			continue
		}
		durations[sample.ProjectID] = append(durations[sample.ProjectID], sample.CompletedAt.Sub(sample.StartedAt).Hours()/24)
		names[sample.ProjectID] = sample.ProjectName
	}
	items := make([]api.DashboardCycleTimeProject, 0, len(durations))
	for projectID, ds := range durations {
		sort.Float64s(ds)
		median := ds[len(ds)/2]
		if len(ds)%2 == 0 {
			median = (ds[len(ds)/2-1] + ds[len(ds)/2]) / 2
		}
		items = append(items, api.DashboardCycleTimeProject{
			ProjectId:      projectID,
			ProjectName:    names[projectID],
			MedianDays:     median,
			CompletedCount: len(ds),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CompletedCount != items[j].CompletedCount {
			return items[i].CompletedCount > items[j].CompletedCount
		}
		return items[i].ProjectName < items[j].ProjectName
	})
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

// buildCodeScale 代码规模块：未搁置且已绑定代码仓的项目按 repo_key 去重聚合，
// 统计值取库内快照（ready 才算行数）。查询失败 → complete=false、结构完整，
// 绝不让整页 500。
func (s *DashboardService) buildCodeScale(userID string) *api.DashboardCodeScale {
	scale := &api.DashboardCodeScale{
		Repos: []api.DashboardCodeScaleRepo{},
	}
	if s.codeStats == nil {
		scale.Complete = api.Ptr(false)
		return scale
	}

	projects, err := s.codeStats.ListUserProjects(userID)
	if err != nil {
		scale.Complete = api.Ptr(false)
		return scale
	}

	// 只算显式绑定代码仓的项目；按 repo_key 归组并记录引用它的项目。
	type group struct {
		owner, repo  string
		projectIDs   []string
		projectNames []string
	}
	groups := make(map[string]*group)
	for _, p := range projects {
		if p.CodeOwner == "" || p.CodeRepo == "" {
			continue
		}
		key := repository.CodeRepoKey(p.CodeIntegrationID, p.CodeOwner, p.CodeRepo)
		g, ok := groups[key]
		if !ok {
			g = &group{owner: strings.ToLower(p.CodeOwner), repo: strings.ToLower(p.CodeRepo)}
			groups[key] = g
		}
		g.projectIDs = append(g.projectIDs, p.ProjectID)
		g.projectNames = append(g.projectNames, p.ProjectName)
	}
	if len(groups) == 0 {
		return scale
	}

	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	syncs, err := s.codeStats.ListByRepoKeys(keys)
	if err != nil {
		scale.Complete = api.Ptr(false)
		return scale
	}
	syncByKey := make(map[string]*model.CodeRepoSync, len(syncs))
	for i := range syncs {
		syncByKey[syncs[i].RepoKey] = &syncs[i]
	}

	for key, g := range groups {
		// 项目名升序（project_ids 与 project_names 同步重排）。
		order := make([]int, len(g.projectNames))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool { return g.projectNames[order[i]] < g.projectNames[order[j]] })
		ids := make([]string, 0, len(order))
		names := make([]string, 0, len(order))
		for _, i := range order {
			ids = append(ids, g.projectIDs[i])
			names = append(names, g.projectNames[i])
		}

		item := api.DashboardCodeScaleRepo{
			RepoKey:      key,
			Owner:        g.owner,
			Repo:         g.repo,
			ProjectIds:   ids,
			ProjectNames: names,
			Languages:    []api.DashboardCodeLanguage{},
			Status:       api.DashboardCodeRepoStatusPending,
		}
		sync := syncByKey[key]
		if sync == nil {
			// 尚未有采集行：首轮采集还没跑到这个仓库，给默认原因而不是裸 pending。
			item.Error = api.Ptr(codeRepoStatusReason(model.CodeRepoSyncStatusPending))
			scale.Repos = append(scale.Repos, item)
			continue
		}
		item.Status = api.DashboardCodeRepoStatus(sync.Status)
		if sync.Status != model.CodeRepoSyncStatusReady {
			msg := sync.ErrorMessage
			if msg == "" {
				msg = codeRepoStatusReason(sync.Status)
			}
			item.Error = api.Ptr(msg)
			scale.Repos = append(scale.Repos, item)
			continue
		}
		item.CodeLines = sync.CodeLines
		item.Languages = dashboardCodeLanguages(sync.LanguagesJSON)
		if sync.HeadSHA != "" {
			item.HeadSha = api.Ptr(sync.HeadSHA)
		}
		scale.Repos = append(scale.Repos, item)
		scale.TotalCodeLines += sync.CodeLines
	}

	// 按 code_lines 降序，同值按 owner/repo 升序。
	sort.Slice(scale.Repos, func(i, j int) bool {
		a, b := scale.Repos[i], scale.Repos[j]
		if a.CodeLines != b.CodeLines {
			return a.CodeLines > b.CodeLines
		}
		if a.Owner != b.Owner {
			return a.Owner < b.Owner
		}
		return a.Repo < b.Repo
	})
	return scale
}

// buildCodeChanges 代码变更块：projects 列出全部未搁置项目（含未绑定/不可
// 采集的，带 unavailable_reason），repos 按被引用的 repo_key 去重并补齐 30 天。
// 查询失败 → complete=false、结构完整。
func (s *DashboardService) buildCodeChanges(userID string) *api.DashboardCodeChanges {
	changes := &api.DashboardCodeChanges{
		Projects: []api.DashboardCodeChangeProject{},
		Repos:    []api.DashboardCodeChangesRepo{},
	}
	if s.codeStats == nil {
		changes.Complete = api.Ptr(false)
		return changes
	}

	projects, err := s.codeStats.ListUserProjects(userID)
	if err != nil {
		changes.Complete = api.Ptr(false)
		return changes
	}

	keys := make([]string, 0, len(projects))
	for _, p := range projects {
		if p.CodeOwner == "" || p.CodeRepo == "" {
			continue
		}
		keys = append(keys, repository.CodeRepoKey(p.CodeIntegrationID, p.CodeOwner, p.CodeRepo))
	}
	var syncs []model.CodeRepoSync
	if len(keys) > 0 {
		if syncs, err = s.codeStats.ListByRepoKeys(keys); err != nil {
			changes.Complete = api.Ptr(false)
			return changes
		}
	}
	syncByKey := make(map[string]*model.CodeRepoSync, len(syncs))
	for i := range syncs {
		syncByKey[syncs[i].RepoKey] = &syncs[i]
	}

	// referencedKeys 保持首次出现顺序去重，供 repos 列表与 daily 查询。
	referencedKeys := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	projectItems := make([]api.DashboardCodeChangeProject, 0, len(projects))
	for _, p := range projects {
		item := api.DashboardCodeChangeProject{
			ProjectId:   p.ProjectID,
			ProjectName: p.ProjectName,
		}
		if p.CodeOwner == "" || p.CodeRepo == "" {
			item.UnavailableReason = api.Ptr("未绑定代码仓")
			projectItems = append(projectItems, item)
			continue
		}
		key := repository.CodeRepoKey(p.CodeIntegrationID, p.CodeOwner, p.CodeRepo)
		if !seen[key] {
			seen[key] = true
			referencedKeys = append(referencedKeys, key)
		}
		sync := syncByKey[key]
		switch {
		case sync == nil:
			// 尚未有采集行：首轮采集还没跑到这个仓库。
			item.UnavailableReason = api.Ptr("尚未采集完成")
		case sync.Status == model.CodeRepoSyncStatusReady:
			item.RepoKey = api.Ptr(key)
		default:
			// 下拉项只放状态短句：这是选择器里的一行小字，塞 git 的整句报错
			//（常含克隆地址与端口）既读不懂也被截断。原始原因在
			// code_scale.repos[].error 里，卡片的 title/aria-label 会带出来。
			item.UnavailableReason = api.Ptr(codeRepoStatusReason(sync.Status))
		}
		projectItems = append(projectItems, item)
	}
	changes.Projects = projectItems
	if len(referencedKeys) == 0 {
		return changes
	}

	var daily []model.CodeRepoDailyChange
	if daily, err = s.codeStats.ListDailyByRepoKeys(referencedKeys); err != nil {
		changes.Complete = api.Ptr(false)
		return changes
	}
	dailyByKey := make(map[string]map[string]model.CodeRepoDailyChange, len(syncByKey))
	for _, row := range daily {
		byKey, ok := dailyByKey[row.RepoKey]
		if !ok {
			byKey = make(map[string]model.CodeRepoDailyChange)
			dailyByKey[row.RepoKey] = byKey
		}
		byKey[row.Date] = row
	}

	// 窗口与 daily_resolved/flow 的 UTC 30 天口径一致，含今天、缺日补 0。
	today := time.Now().UTC().Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -(dashboardResolvedWindowDays - 1))
	for _, key := range referencedKeys {
		byKey := dailyByKey[key]
		points := make([]api.DashboardDailyFileChange, 0, dashboardResolvedWindowDays)
		for offset := 0; offset < dashboardResolvedWindowDays; offset++ {
			date := start.AddDate(0, 0, offset).Format("2006-01-02")
			point := api.DashboardDailyFileChange{Date: date}
			if row, ok := byKey[date]; ok {
				point.Additions = row.Additions
				point.Deletions = row.Deletions
			}
			points = append(points, point)
		}
		status := api.DashboardCodeRepoStatusPending
		if sync := syncByKey[key]; sync != nil {
			status = api.DashboardCodeRepoStatus(sync.Status)
		}
		changes.Repos = append(changes.Repos, api.DashboardCodeChangesRepo{
			RepoKey: key,
			Status:  status,
			Daily:   points,
		})
	}
	return changes
}

// dashboardCodeLanguages 解析采集落库的语言明细 JSON；解析失败按空明细处理
// （行数列仍在，只是语言展开不可用——降级不影响卡片主体）。
func dashboardCodeLanguages(raw string) []api.DashboardCodeLanguage {
	if raw == "" {
		return []api.DashboardCodeLanguage{}
	}
	var langs []struct {
		Name    string `json:"name"`
		Code    int64  `json:"code"`
		Comment int64  `json:"comment"`
		Blank   int64  `json:"blank"`
		Files   int    `json:"files"`
	}
	if err := json.Unmarshal([]byte(raw), &langs); err != nil {
		return []api.DashboardCodeLanguage{}
	}
	items := make([]api.DashboardCodeLanguage, 0, len(langs))
	for _, l := range langs {
		items = append(items, api.DashboardCodeLanguage{
			Name: l.Name, Code: l.Code, Comment: l.Comment, Blank: l.Blank, Files: l.Files,
		})
	}
	// 按 code 降序、同值按名称升序，契约注明「按 code 降序」。
	sort.Slice(items, func(i, j int) bool {
		if items[i].Code != items[j].Code {
			return items[i].Code > items[j].Code
		}
		return items[i].Name < items[j].Name
	})
	return items
}

// codeRepoStatusReason 状态对应的默认中文短句：采集行 error_message 为空时
// （如 too_large/cloning 由采集器直接写状态），前端也要能解释为什么不可选。
func codeRepoStatusReason(status string) string {
	switch status {
	case model.CodeRepoSyncStatusCloning:
		return "正在采集代码仓"
	case model.CodeRepoSyncStatusPending:
		return "尚未采集完成"
	case model.CodeRepoSyncStatusTooLarge:
		return "仓库超过大小上限，已跳过"
	case model.CodeRepoSyncStatusFailed:
		return "代码仓采集失败"
	default:
		return fmt.Sprintf("未知状态 %s", status)
	}
}
