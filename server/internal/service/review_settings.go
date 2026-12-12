package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/forge"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// PR 审查设置（INT-135 1b）：项目级开关 + 组合配置。启用时全量校验前置条件
// （部署 App、安装、public_url、Token、环境绑定）与同仓库唯一占用；
// t3_project_id 保存时从 project_t3_bindings 快照，不信任客户端回传值。

const (
	reviewMaxCodeCombinations   = 5
	reviewMaxVisualCombinations = 3

	// reviewDefaultRoundCap 项目轮次上限的缺省值（INT-204）：设置无行、入参
	// 省略或显式 0、同步/派发路径读取失败时都按它走——大 PR 逐轮全量重审的
	// 成本主要由默认档兜住，不要求每个项目显式配置。
	reviewDefaultRoundCap = 3
	// reviewMaxRoundCap 轮次上限的合法上界：上限只是止血阈值，不是配额，
	// 放得太宽就失去了「超过后只看阻断问题」的意图。
	reviewMaxRoundCap = 20
)

// reviewComboError 组合结构/归属/绑定校验失败一律 40001（参数类错误，
// 不是 41202 前置条件缺项——前置条件指部署与项目级资源是否就绪）。
func reviewComboError(format string, args ...any) error {
	return errs.New(errs.ErrInvalidParams.Code, fmt.Sprintf(format, args...))
}

// normalizeRoundCap 轮次上限归一（INT-204）：0/负值按缺省 3 处理。落库列
// not null default 3，正常不会读到 0；这里兜底的是升级窗口内存量行的读值
// 与直调构造的结构体，超上界交给保存时的校验、读取侧不擅自钳制。
func normalizeRoundCap(n int) int {
	if n <= 0 {
		return reviewDefaultRoundCap
	}
	return n
}

// persistedCombination 落库的组合 JSON 元素：与 api.ReviewCombination 同形，
// 但 environment_name 是响应专用字段、不落库。
type persistedCombination struct {
	EnvironmentID string                  `json:"environment_id"`
	InstanceID    string                  `json:"instance_id"`
	Model         string                  `json:"model"`
	Options       []api.ReviewModelOption `json:"options,omitempty"`
	T3ProjectID   string                  `json:"t3_project_id,omitempty"`
}

// GetSettings 读取项目审查设置（项目必须属于该用户，否则 40401）；
// prerequisites 实时计算（github_app_installation 会调一次 GitHub），
// taken_by 是同仓库已被其他项目开启时的占用者登录名。
func (s *ReviewService) GetSettings(ctx context.Context, userID, projectID string) (*api.ReviewSettings, error) {
	project, err := s.ownedProject(userID, projectID)
	if err != nil {
		return nil, err
	}

	var row model.ProjectReviewSettings
	err = s.db.WithContext(ctx).Where("project_id = ?", projectID).First(&row).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		s.logger.Error("读取审查设置失败", zap.Error(err))
		return nil, errs.ErrInternal
	}

	codeCombos, err := parseCombinations(row.CodeCombinationsJSON)
	if err != nil {
		return nil, errs.ErrInternal
	}
	visualCombos, err := parseCombinations(row.VisualCombinationsJSON)
	if err != nil {
		return nil, errs.ErrInternal
	}
	s.fillEnvironmentNames(ctx, userID, codeCombos, visualCombos)

	prereqs, err := s.reviewPrerequisites(ctx, project, codeCombos, visualCombos)
	if err != nil {
		return nil, err
	}
	takenBy, err := s.reviewTakenBy(ctx, project)
	if err != nil {
		return nil, err
	}

	// 未关联仓库（owner/repo 任一为空）时不回显 "/"：CodeRepoFullName() 会把
	// 两个空串拼成 "/"，响应里归一为空串；反查/同步路径已有空值守卫。
	repoFullName := ""
	if owner, repo := project.CodeRepo(); owner != "" && repo != "" {
		repoFullName = owner + "/" + repo
	}

	// 未保存过的行采用模型默认触发项（opened/synchronize 开）。
	out := &api.ReviewSettings{
		ProjectId:             projectID,
		RepoFullName:          repoFullName,
		Enabled:               false,
		TriggerOpened:         true,
		TriggerSynchronize:    true,
		TriggerReadyForReview: false,
		TriggerReopened:       false,
		RoundCap:              reviewDefaultRoundCap,
		CodeCombinations:      codeCombos,
		VisualCombinations:    visualCombos,
		Prerequisites:         prereqs,
	}
	if row.ProjectID != "" {
		out.Enabled = row.Enabled
		out.TriggerOpened = row.TriggerOpened
		out.TriggerSynchronize = row.TriggerSynchronize
		out.TriggerReadyForReview = row.TriggerReadyForReview
		out.TriggerReopened = row.TriggerReopened
		out.RoundCap = normalizeRoundCap(row.RoundCap)
	}
	if takenBy != "" {
		out.TakenBy = api.Ptr(takenBy)
	}
	out.CanManage = api.Ptr(takenBy == "")
	return out, nil
}

// UpdateSettings 全量保存审查设置。enabled=false 允许零组合、跳过前置条件
// 校验（仍做组合字段结构与 t3_project_id 快照的净化）；enabled=true 依次
// 校验：组合数量与重复/环境归属/环境绑定（40001）、部署前置条件（41202）、
// 同仓库唯一（40922）。保存后读回保证与 GET 一致。
func (s *ReviewService) UpdateSettings(ctx context.Context, userID, projectID string, input *api.ReviewSettingsInput) (*api.ReviewSettings, error) {
	project, err := s.ownedProject(userID, projectID)
	if err != nil {
		return nil, err
	}
	if input == nil {
		return nil, reviewComboError("请求体不能为空")
	}

	// 轮次上限（INT-204）：可选输入，省略或 0 按缺省 3 落库；越界返回与组合
	// 校验同风格的 400。不挂在 enabled 分支里——关闭审查的项目也允许调整
	// 该值，下次开启即生效。
	roundCap := reviewDefaultRoundCap
	if input.RoundCap != nil && *input.RoundCap != 0 {
		if *input.RoundCap < 1 || *input.RoundCap > reviewMaxRoundCap {
			return nil, reviewComboError("轮次上限需 1-%d", reviewMaxRoundCap)
		}
		roundCap = *input.RoundCap
	}

	codeCombos := input.CodeCombinations
	if codeCombos == nil {
		codeCombos = []api.ReviewCombination{}
	}
	visualCombos := input.VisualCombinations
	if visualCombos == nil {
		visualCombos = []api.ReviewCombination{}
	}

	if input.Enabled {
		// 代码仓库集成（INT-167 任务 3）：绑定 Forgejo 集成的项目开启前校验集成
		// 行存在且 kind=forgejo；仓库级可访问性走前置条件的实时 GetRepository
		// 检查（41202 语义，与下方 GitHub 段落同一映射风格）。
		if project.CodeIntegrationID != "" {
			if err := s.checkForgejoIntegrationRow(project.CodeIntegrationID); err != nil {
				return nil, err
			}
		}
		if cOwner, cRepo := project.CodeRepo(); cOwner == "" || cRepo == "" {
			return nil, errs.ErrProjectGitHubNotConfigured
		}
		if n := len(codeCombos); n < 1 || n > reviewMaxCodeCombinations {
			return nil, reviewComboError("代码审查组合需 1-%d 个", reviewMaxCodeCombinations)
		}
		if len(visualCombos) > reviewMaxVisualCombinations {
			return nil, reviewComboError("视觉审查组合最多 %d 个", reviewMaxVisualCombinations)
		}
		if err := s.validateCombinations(ctx, userID, projectID, codeCombos); err != nil {
			return nil, err
		}
		if err := s.validateCombinations(ctx, userID, projectID, visualCombos); err != nil {
			return nil, err
		}
		if err := checkDuplicateCombinations(codeCombos); err != nil {
			return nil, err
		}
		if err := checkDuplicateCombinations(visualCombos); err != nil {
			return nil, err
		}

		// 前置条件缺项（41202）：缺项逐条写进 message。
		prereqs, err := s.reviewPrerequisites(ctx, project, codeCombos, visualCombos)
		if err != nil {
			return nil, err
		}
		var missing []string
		for _, p := range prereqs {
			if !p.Missing {
				continue
			}
			item := p.Label
			if p.Detail != nil && *p.Detail != "" {
				item += "（" + *p.Detail + "）"
			}
			missing = append(missing, item)
		}
		if len(missing) > 0 {
			return nil, errs.New(errs.ErrReviewPrerequisitesMissing.Code,
				"开启 PR 审查缺少前置条件："+strings.Join(missing, "；"))
		}

		// 同仓库唯一（40922）：其他项目已启用时拒绝并给出占用者登录名。
		if takenBy, err := s.reviewTakenBy(ctx, project); err != nil {
			return nil, err
		} else if takenBy != "" {
			return nil, errs.New(errs.ErrReviewRepoTaken.Code,
				fmt.Sprintf("该仓库已被用户 %s 的项目开启审查", takenBy))
		}
	}

	// 快照净化：t3_project_id 只取绑定表真值（客户端回传值一律覆盖）；
	// environment_name 是响应字段，不落库。
	s.snapshotT3ProjectIDs(ctx, projectID, codeCombos)
	s.snapshotT3ProjectIDs(ctx, projectID, visualCombos)

	codeJSON, err := marshalCombinations(codeCombos)
	if err != nil {
		return nil, errs.ErrInternal
	}
	visualJSON, err := marshalCombinations(visualCombos)
	if err != nil {
		return nil, errs.ErrInternal
	}

	now := time.Now().UTC()
	row := model.ProjectReviewSettings{
		ProjectID:              projectID,
		UserID:                 userID,
		RepoFullName:           strings.ToLower(project.CodeRepoFullName()),
		IntegrationID:          reviewIntegrationID(project.CodeIntegrationID),
		Enabled:                input.Enabled,
		TriggerOpened:          input.TriggerOpened,
		TriggerSynchronize:     input.TriggerSynchronize,
		TriggerReadyForReview:  input.TriggerReadyForReview,
		TriggerReopened:        input.TriggerReopened,
		RoundCap:               roundCap,
		CodeCombinationsJSON:   codeJSON,
		VisualCombinationsJSON: visualJSON,
		UpdatedAt:              now,
	}
	// upsert：主键 project_id，已存在整行覆盖。启用时在同一事务里再查一次
	// 同仓库占用（此前那次在事务外，两个并发保存可能都通过），并由部分唯一
	// 索引 idx_project_review_settings_repo 兜底。
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 事务内复核项目仓库（代码仓库，未单独配置即公开仓库）与集成身份：
		// 此前前置条件校验用的是事务外的项目快照，并发改仓库/改绑集成可能让
		// enabled 落到旧键上（唯一占用与账本分区都按旧键写错）。事务时刻与
		// 快照不一致一律 400，让用户刷新重来。
		var fresh model.Project
		if err := tx.Select("id", "github_owner", "github_repo", "code_github_owner", "code_github_repo", "code_integration_id").
			Where("id = ?", projectID).First(&fresh).Error; err != nil {
			return err
		}
		// 事务内复核集成身份：入参侧读的是事务外快照，「读旧状态→并发改绑/
		// 删集成→重启用」的窗口在这里关掉。绑定 Forgejo 时在事务内再查一次
		// 集成行（经事务句柄，INT-97；行被删或改 kind 报「集成已失效」）；
		// 身份与快照不一致走下方「仓库已变更」。只对启用保存把关——改绑侧
		// repository.Update 已把设置行压回 disabled，停用保存放行。
		if row.Enabled && fresh.CodeIntegrationID != "" {
			var txRow model.ForgeIntegration
			findErr := tx.Where("id = ?", fresh.CodeIntegrationID).First(&txRow).Error
			switch {
			case errors.Is(findErr, gorm.ErrRecordNotFound):
				return reviewComboError("代码仓库集成已失效，请刷新后重试")
			case findErr != nil:
				return findErr
			case txRow.Kind != model.ForgeIntegrationKindForgejo:
				return reviewComboError("代码仓库集成已失效，请刷新后重试")
			}
		}
		if !strings.EqualFold(fresh.CodeRepoFullName(), project.CodeRepoFullName()) ||
			fresh.CodeIntegrationID != project.CodeIntegrationID {
			return errs.New(errs.ErrInvalidParams.Code, "项目仓库已变更，请刷新后重试")
		}
		if row.Enabled {
			var otherID string
			err := tx.Model(&model.ProjectReviewSettings{}).
				Where("enabled = 1 AND integration_id = ? AND repo_full_name = ? AND project_id <> ?",
					row.IntegrationID, row.RepoFullName, projectID).
				Limit(1).Pluck("project_id", &otherID).Error
			if err != nil {
				return err
			}
			if otherID != "" {
				return errs.ErrReviewRepoTaken
			}
			// 接管收尾：唯一占用保证没有其他 enabled 项目，这里清的是曾
			// 开启过该仓库的其他项目留下的执行态——未终态运行置
			// cancelled/taken_over 并消费令牌、删防抖、清总账
			// sync_pending（不让旧项目继续发 GitHub 产出）。
			if err := s.takeoverRepoTx(tx, row.IntegrationID, row.RepoFullName, projectID, now); err != nil {
				return err
			}
		}
		// 停用审查时把在途/排队的运行一并取消：调度按 status 挑选，留着
		// queued/dispatched 会在停用之后继续开线程。
		if !row.Enabled {
			if err := cancelProjectReviewRunsTx(tx, projectID, "disabled", now); err != nil {
				return err
			}
		}
		var existing model.ProjectReviewSettings
		findErr := tx.Where("project_id = ?", projectID).First(&existing).Error
		switch {
		case errors.Is(findErr, gorm.ErrRecordNotFound):
			row.CreatedAt = now
		case findErr != nil:
			return findErr
		default:
			row.CreatedAt = existing.CreatedAt
		}
		if row.Enabled {
			// 启用基线（INT-167 轮询）：false→true 翻转重新打点；已启用
			// 期间改组合等无关保存沿用原基线，存量不重启判定窗口。改绑
			// 集成/仓库先经 repository.Update 压回 disabled，重回启用也
			// 走翻转分支。存量升级行（enabled 且无基线）首次保存回溯到
			// 行创建时刻——created_at 不晚于实际启用时点，把「启用期间
			// 漏网事件」留在受理窗口内，打 now 会把刚丢的 webhook 事件
			// 误划成存量。
			row.EnabledAt = existing.EnabledAt
			switch {
			case !existing.Enabled:
				row.EnabledAt = &now
			case row.EnabledAt == nil:
				if existing.CreatedAt.IsZero() {
					row.EnabledAt = &now
				} else {
					row.EnabledAt = &existing.CreatedAt
				}
			}
		}
		if errors.Is(findErr, gorm.ErrRecordNotFound) {
			return tx.Create(&row).Error
		}
		return tx.Save(&row).Error
	})
	if err != nil {
		var appErr *errs.AppError
		switch {
		case errors.Is(err, errs.ErrReviewRepoTaken) || strings.Contains(err.Error(), "UNIQUE constraint failed"):
			return nil, errs.New(errs.ErrReviewRepoTaken.Code,
				"该仓库已被其他项目开启审查")
		case errors.Is(err, gorm.ErrRecordNotFound):
			return nil, errs.ErrProjectNotFound
		case errors.As(err, &appErr):
			return nil, appErr
		}
		s.logger.Error("保存审查设置失败", zap.Error(err))
		return nil, errs.ErrInternal
	}
	return s.GetSettings(ctx, userID, projectID)
}

// forgeIntegrationRow 前置条件展示用的集成行读取：读取面缺失或任何查询失败
// 都按「行不存在」口径返回——前置条件是展示面，失败不把 GET 设置变成 500；
// 启用保存路径的严格校验（含 DB 错误透出）在 checkForgejoIntegrationRow。
func (s *ReviewService) forgeIntegrationRow(integrationID string) (*model.ForgeIntegration, error) {
	if s.forgeIntegrations == nil {
		return nil, gorm.ErrRecordNotFound
	}
	row, err := s.forgeIntegrations.FindByID(integrationID)
	if err != nil {
		return nil, gorm.ErrRecordNotFound
	}
	return row, nil
}

// checkForgejoIntegrationRow 启用审查前对绑定集成的落库校验（INT-167 任务 3）：
// 行必须存在且 kind=forgejo（内置 github-default 不经此处——绑定空串走 GitHub
// 段落）。仓库级可访问性不在这里查，交给前置条件的实时 GetRepository（41202
// 语义，缺项明细随响应逐条列出）。
func (s *ReviewService) checkForgejoIntegrationRow(integrationID string) error {
	if s.forgeIntegrations == nil {
		return reviewComboError("代码仓库集成不可用，请重新选择集成")
	}
	row, err := s.forgeIntegrations.FindByID(integrationID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return reviewComboError("代码仓库集成 %s 不存在或已删除，请重新选择集成", integrationID)
		}
		s.logger.Error("读取代码仓库集成失败", zap.String("integration", integrationID), zap.Error(err))
		return errs.ErrInternal
	}
	if row.Kind != model.ForgeIntegrationKindForgejo {
		return reviewComboError("代码仓库集成 %s 不是 Forgejo 类型", integrationID)
	}
	return nil
}

// takeoverRepoTx 启用某仓库时的接管收尾：同一 (集成, 仓库) 下其他项目残留
// 的未终态运行全部 cancelled/taken_over 并消费令牌、删除防抖行、清掉总账
// sync_pending。调用前已由部分唯一索引语义保证同 (集成, 仓库) 没有其他
// enabled 项目——残留行来自曾开启后停用、或换过仓库/换绑集成的项目。其他
// 集成下的同名仓库不归本次接管管。
func (s *ReviewService) takeoverRepoTx(tx *gorm.DB, integrationID, repo, projectID string, now time.Time) error {
	active := []model.ReviewRunStatus{model.ReviewRunQueued, model.ReviewRunDispatched, model.ReviewRunRunning}
	var runIDs []string
	if err := tx.Model(&model.ReviewRun{}).
		Where("integration_id = ? AND repo_full_name = ? AND project_id <> ? AND status IN ?",
			integrationID, repo, projectID, active).
		Pluck("id", &runIDs).Error; err != nil {
		return err
	}
	if len(runIDs) > 0 {
		if err := tx.Model(&model.ReviewRun{}).
			Where("id IN ? AND status IN ?", runIDs, active).
			Updates(map[string]any{
				"status":      model.ReviewRunCancelled,
				"error_code":  "taken_over",
				"finished_at": now,
				"updated_at":  now,
			}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.ReviewRunToken{}).
			Where("run_id IN ? AND consumed_at IS NULL", runIDs).
			Update("consumed_at", now).Error; err != nil {
			return err
		}
	}
	if err := tx.Where("integration_id = ? AND repo_full_name = ? AND project_id <> ?",
		integrationID, repo, projectID).
		Delete(&model.ReviewDebounce{}).Error; err != nil {
		return err
	}
	return tx.Model(&model.ReviewPullRequest{}).
		Where("integration_id = ? AND repo_full_name = ? AND project_id <> ? AND sync_pending",
			integrationID, repo, projectID).
		Updates(map[string]any{"sync_pending": false, "updated_at": now}).Error
}

// ownedProject 读项目并要求归属当前用户；不存在/不属于统一 40401。
func (s *ReviewService) ownedProject(userID, projectID string) (*model.Project, error) {
	project, err := s.projects.FindByID(projectID, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrInternal
	}
	return project, nil
}

// validateCombinations 校验一组组合的字段完整性、环境归属与项目绑定，
// 并把绑定的 t3_project_id 快照进组合（供落库）。
func (s *ReviewService) validateCombinations(ctx context.Context, userID, projectID string, combos []api.ReviewCombination) error {
	for i := range combos {
		c := &combos[i]
		if strings.TrimSpace(c.EnvironmentId) == "" || strings.TrimSpace(c.InstanceId) == "" || strings.TrimSpace(c.Model) == "" {
			return reviewComboError("审查组合缺少 environment_id、instance_id 或 model")
		}
		var env model.T3Environment
		err := s.db.WithContext(ctx).Where("id = ? AND user_id = ?", c.EnvironmentId, userID).First(&env).Error
		if err != nil {
			return reviewComboError("审查环境 %s 不存在或不属于当前用户", c.EnvironmentId)
		}
		// 只读会话（缺 orchestration:operate）无法建线程；保存时就拒绝，
		// 否则每次派发都会落 dispatch_failed。
		if !t3HasOperateScope(env.BearerScope) {
			return reviewComboError("审查环境 %s 是只读会话，重新配对后才能用于审查", env.Name)
		}
		var binding model.ProjectT3Binding
		err = s.db.WithContext(ctx).
			Where("project_id = ? AND environment_id = ?", projectID, c.EnvironmentId).
			First(&binding).Error
		if err != nil {
			return reviewComboError("环境 %s 未绑定该项目", env.Name)
		}
		c.T3ProjectId = api.Ptr(binding.T3ProjectID)
		c.EnvironmentName = nil
	}
	return nil
}

// checkDuplicateCombinations 按规范化键（environment_id+instance_id+model+
// options 的 canonical JSON）判重；nil 与空的 options 视为相同。
func checkDuplicateCombinations(combos []api.ReviewCombination) error {
	seen := map[string]struct{}{}
	for i := range combos {
		key := combinationKey(&combos[i])
		if _, dup := seen[key]; dup {
			return reviewComboError("审查组合重复：%s", combinationLabel(&combos[i]))
		}
		seen[key] = struct{}{}
	}
	return nil
}

func combinationKey(c *api.ReviewCombination) string {
	return c.EnvironmentId + "\x00" + c.InstanceId + "\x00" + c.Model + "\x00" + canonicalOptionsJSON(c.Options)
}

// canonicalOptionsJSON 把选项数组规范化成稳定 JSON：按 id 排序、去重（后者覆盖前者）。
// 选项顺序来自 UI 的 descriptor 顺序，不能作为身份的一部分。
func canonicalOptionsJSON(options []api.ReviewModelOption) string {
	if len(options) == 0 {
		return "null"
	}
	sorted := make([]api.ReviewModelOption, len(options))
	copy(sorted, options)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Id < sorted[j].Id })
	out := make([]api.ReviewModelOption, 0, len(sorted))
	for _, opt := range sorted {
		if n := len(out); n > 0 && out[n-1].Id == opt.Id {
			out[n-1] = opt
			continue
		}
		out = append(out, opt)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "null"
	}
	return string(raw)
}

func combinationLabel(c *api.ReviewCombination) string {
	return fmt.Sprintf("%s/%s/%s", c.EnvironmentId, c.InstanceId, c.Model)
}

// snapshotT3ProjectIDs 非校验路径的快照净化（enabled=false 保存）：
// 绑得上的环境写 t3_project_id，绑不上清掉客户端回传值。
func (s *ReviewService) snapshotT3ProjectIDs(ctx context.Context, projectID string, combos []api.ReviewCombination) {
	for i := range combos {
		c := &combos[i]
		c.EnvironmentName = nil
		c.T3ProjectId = nil
		var binding model.ProjectT3Binding
		if err := s.db.WithContext(ctx).
			Where("project_id = ? AND environment_id = ?", projectID, c.EnvironmentId).
			First(&binding).Error; err == nil {
			c.T3ProjectId = api.Ptr(binding.T3ProjectID)
		}
	}
}

// reviewPrerequisites 计算五项前置条件；环境绑定按给定组合逐个判定。
// github_app_installation 在 App 已配置且项目有仓库时实时调一次 GitHub。
func (s *ReviewService) reviewPrerequisites(ctx context.Context, project *model.Project, codeCombos, visualCombos []api.ReviewCombination) ([]api.ReviewPrerequisite, error) {
	out := []api.ReviewPrerequisite{}
	add := func(code api.ReviewPrerequisiteCode, label string, missing bool, detail string) {
		p := api.ReviewPrerequisite{Code: code, Label: label, Missing: missing}
		if detail != "" {
			p.Detail = api.Ptr(detail)
		}
		out = append(out, p)
	}

	// 1&2. 平台前置条件两项。Forgejo 代码仓（INT-167 任务 3）换语义不换码位：
	// 「部署已配置 GitHub App」→「Forgejo 集成已配置（行存在且 kind=forgejo）」，
	// 「GitHub App 已安装到该仓库」→「Forgejo 集成可访问该仓库」（经 resolver
	// 取 Forgejo 适配器实时 GetRepository，installationID=0——安装语义对
	// Forgejo 不存在）。仓库名不发往 GitHub 查安装：同名 GitHub 仓的安装状态
	// 与 Forgejo 仓无关。
	var forgeRow *model.ForgeIntegration
	if project.CodeIntegrationID != "" {
		integrationConfigured := false
		appDetail := "Forgejo 代码仓库集成不可用"
		row, rowErr := s.forgeIntegrationRow(project.CodeIntegrationID)
		forgeRow = row
		switch {
		case rowErr != nil:
			appDetail = "Forgejo 集成不存在或已删除，请重新绑定"
		case row.Kind != model.ForgeIntegrationKindForgejo:
			appDetail = "代码仓库集成不是 Forgejo 类型"
		default:
			integrationConfigured = true
			appDetail = ""
		}
		add(api.GithubApp, "代码仓库集成已配置（Forgejo）", !integrationConfigured, appDetail)

		repoOwner, repoName := project.CodeRepo()
		repoFullName := repoOwner + "/" + repoName
		repoLinked := repoOwner != "" && repoName != ""

		installed := false
		installDetail := "Forgejo 代码仓库集成不可用"
		if integrationConfigured && repoLinked {
			// 取审查客户端不再传安装哨兵（INT-230）：Forgejo 经集成凭证构造。
			client, err := s.reviewClient(ctx, reviewIntegrationID(project.CodeIntegrationID), repoFullName)
			switch {
			case err != nil:
				installDetail = "Forgejo 集成访问面不可用：" + err.Error()
			default:
				if err := client.GetRepository(ctx, repoFullName); err != nil {
					installDetail = "Forgejo 集成无法访问该仓库：" + err.Error()
				} else {
					installed = true
					installDetail = ""
				}
			}
		} else if integrationConfigured && !repoLinked {
			installDetail = "项目未关联代码仓库"
		}
		add(api.GithubAppInstallation, "代码仓库集成可访问该仓库（Forgejo）", !installed, installDetail)
	} else {
		// 1. 部署 GitHub App 已配置：debug fake 视为已配置，否则问部署集成。
		appConfigured := s.cfg != nil && s.cfg.GitHubApp.Fake && s.cfg.Server.Mode == "debug"
		if !appConfigured && s.appSource != nil {
			_, ok, err := s.appSource.Current(ctx)
			if err != nil {
				return nil, err
			}
			appConfigured = ok
		}
		appDetail := ""
		if !appConfigured {
			appDetail = "请在「设置 → 部署」配置 GitHub App"
		}
		add(api.GithubApp, "部署已配置 GitHub App", !appConfigured, appDetail)

		repoOwner, repoName := project.CodeRepo()
		repoFullName := repoOwner + "/" + repoName
		repoLinked := repoOwner != "" && repoName != ""

		// 2. App 已安装到该仓库：保存/读取前实时调一次 GitHub，失败即缺项。
		// 仓库级检查经 resolver 取审查客户端：安装解析已内联进适配器（INT-230），
		// 未配置 App / 未安装都在构造或 GetRepository 处报真实原因。
		installed := false
		installDetail := "部署未配置 GitHub App"
		if appConfigured && repoLinked {
			client, err := s.reviewClient(ctx, model.ForgeIntegrationBuiltinGitHubID, repoFullName)
			switch {
			case errors.Is(err, forge.ErrGitHubAccessUnconfigured):
				installDetail = "部署未配置 GitHub App"
			case err != nil && !forge.IsRateLimit(err) &&
				(forge.IsNotFound(err) || forge.IsForbidden(err) || forge.IsUnauthorized(err)):
				// 安装解析内联进 resolver 后，「App 未装到该仓库」在构造阶段就
				// 失败（404；凭证被拒为 401/403）——仍按未安装归类，不误报
				// 访问面不可用，与改造前 GetRepository 分支口径一致。
				installDetail = "App 未安装到该仓库或仓库不可访问：" + err.Error()
			case err != nil:
				installDetail = "GitHub App 访问面不可用：" + err.Error()
			default:
				if err := client.GetRepository(ctx, repoFullName); err != nil {
					installDetail = "App 未安装到该仓库或仓库不可访问：" + err.Error()
				} else {
					installed = true
					installDetail = ""
				}
			}
		} else if appConfigured && !repoLinked {
			installDetail = "项目未关联 GitHub 仓库"
		}
		add(api.GithubAppInstallation, "GitHub App 已安装到该仓库", !installed, installDetail)
	}

	// 3. public_url 已配置。
	publicURL := ""
	if s.publicURL != nil {
		publicURL = s.publicURL.PublicURL(ctx)
	}
	urlDetail := ""
	if publicURL == "" {
		urlDetail = "请在「设置 → 部署」填写对外访问地址"
	}
	add(api.PublicUrl, "已配置对外访问地址（public_url）", publicURL == "", urlDetail)

	// 4. 审查凭证就绪：GitHub 项目查 Token 绑定；Forgejo 项目查集成 PAT 已
	// 配置（纯 Forgejo 部署没有 GitHub 凭证可绑，绑了对 Forgejo 仓也无访问
	// 效力——凭证判定随集成泛化）。
	if project.CodeIntegrationID != "" {
		tokenReady := forgeRow != nil && len(forgeRow.TokenEncrypted) > 0
		tokenDetail := ""
		if !tokenReady {
			tokenDetail = "请在「设置 → 部署 → 集成」为代码仓库集成配置访问令牌"
		}
		add(api.GithubToken, "代码仓库集成 PAT 已配置（Forgejo）", !tokenReady, tokenDetail)
	} else {
		tokenBound := project.PublicGitHubTokenID != "" || project.CodeGitHubTokenID != ""
		tokenDetail := ""
		if !tokenBound {
			tokenDetail = "请在项目设置中绑定公开或代码仓库 Token"
		}
		add(api.GithubToken, "项目已绑定 GitHub Token", !tokenBound, tokenDetail)
	}

	// 5. 每个组合的环境属于当前用户且已绑定该项目（无组合视为满足）。
	envDetail := ""
	for _, c := range append(append([]api.ReviewCombination{}, codeCombos...), visualCombos...) {
		var env model.T3Environment
		if err := s.db.WithContext(ctx).Where("id = ? AND user_id = ?", c.EnvironmentId, project.UserID).First(&env).Error; err != nil {
			envDetail = fmt.Sprintf("环境 %s 不存在或不属于当前用户", c.EnvironmentId)
			break
		}
		if !t3HasOperateScope(env.BearerScope) {
			envDetail = fmt.Sprintf("环境 %s 是只读会话，不能用于审查", env.Name)
			break
		}
		var n int64
		if err := s.db.WithContext(ctx).Model(&model.ProjectT3Binding{}).
			Where("project_id = ? AND environment_id = ?", project.ID, c.EnvironmentId).
			Count(&n).Error; err != nil || n == 0 {
			envDetail = fmt.Sprintf("环境 %s 未绑定该项目", env.Name)
			break
		}
	}
	add(api.EnvironmentBinding, "组合环境已绑定该项目", envDetail != "", envDetail)

	return out, nil
}

// reviewTakenBy 查同一 (集成, 仓库) 下已启用审查的其他项目，返回其拥有者
// 登录名；无占用返回空串。占用判定只看设置行的 (integration_id,
// repo_full_name) 快照（enabled 行的唯一真相，项目行改仓库/改绑会同事务
// 刷新它们），不再回联 projects。
func (s *ReviewService) reviewTakenBy(ctx context.Context, project *model.Project) (string, error) {
	repoOwner, repoName := project.CodeRepo()
	if repoOwner == "" || repoName == "" {
		return "", nil
	}
	var logins []string
	err := s.db.WithContext(ctx).
		Table("project_review_settings AS s").
		Joins("JOIN users u ON u.id = s.user_id").
		// enabled = 1 同 idx_project_review_settings_repo 的谓词形式（裸列名
		// 真值判定不参与部分索引蕴含分析）。
		Where("s.enabled = 1 AND s.project_id <> ? AND s.integration_id = ? AND s.repo_full_name = ?",
			project.ID, reviewIntegrationID(project.CodeIntegrationID),
			strings.ToLower(repoOwner+"/"+repoName)).
		Limit(1).
		Pluck("u.username", &logins).Error
	if err != nil {
		return "", errs.ErrInternal
	}
	if len(logins) == 0 {
		return "", nil
	}
	return logins[0], nil
}

// parseCombinations 解析落库 JSON；空串/空数组一律给空切片（契约要求数组非 null）。
func parseCombinations(raw string) ([]api.ReviewCombination, error) {
	if strings.TrimSpace(raw) == "" {
		return []api.ReviewCombination{}, nil
	}
	var persisted []persistedCombination
	if err := json.Unmarshal([]byte(raw), &persisted); err != nil {
		return nil, err
	}
	out := make([]api.ReviewCombination, 0, len(persisted))
	for _, p := range persisted {
		c := api.ReviewCombination{
			EnvironmentId: p.EnvironmentID,
			InstanceId:    p.InstanceID,
			Model:         p.Model,
			Options:       p.Options,
		}
		if p.T3ProjectID != "" {
			c.T3ProjectId = api.Ptr(p.T3ProjectID)
		}
		out = append(out, c)
	}
	return out, nil
}

// marshalCombinations 序列化组合落库。
func marshalCombinations(combos []api.ReviewCombination) (string, error) {
	persisted := make([]persistedCombination, 0, len(combos))
	for _, c := range combos {
		p := persistedCombination{
			EnvironmentID: c.EnvironmentId,
			InstanceID:    c.InstanceId,
			Model:         c.Model,
			Options:       c.Options,
		}
		if c.T3ProjectId != nil {
			p.T3ProjectID = *c.T3ProjectId
		}
		persisted = append(persisted, p)
	}
	raw, err := json.Marshal(persisted)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// fillEnvironmentNames 批量补 environment_name（响应字段）。
func (s *ReviewService) fillEnvironmentNames(ctx context.Context, userID string, lists ...[]api.ReviewCombination) {
	ids := map[string]struct{}{}
	for _, list := range lists {
		for _, c := range list {
			if c.EnvironmentId != "" {
				ids[c.EnvironmentId] = struct{}{}
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	idList := make([]string, 0, len(ids))
	for id := range ids {
		idList = append(idList, id)
	}
	var envs []model.T3Environment
	if err := s.db.WithContext(ctx).Where("id IN ?", idList).Find(&envs).Error; err != nil {
		return // 名称是展示字段，查询失败不阻塞读取
	}
	names := map[string]string{}
	for _, e := range envs {
		names[e.ID] = e.Name
	}
	for _, list := range lists {
		for i := range list {
			if name, ok := names[list[i].EnvironmentId]; ok {
				list[i].EnvironmentName = api.Ptr(name)
			}
		}
	}
}

// cancelProjectReviewRunsTx 取消项目下所有非终态审查运行、消费令牌并清掉
// 防抖行。停用审查、项目换仓库、删除项目都用这条路径。
func cancelProjectReviewRunsTx(tx *gorm.DB, projectID, code string, now time.Time) error {
	active := []model.ReviewRunStatus{
		model.ReviewRunQueued, model.ReviewRunDispatched, model.ReviewRunRunning,
	}
	var runIDs []string
	if err := tx.Model(&model.ReviewRun{}).
		Where("project_id = ? AND status IN ?", projectID, active).
		Pluck("id", &runIDs).Error; err != nil {
		return err
	}
	if len(runIDs) > 0 {
		if err := tx.Model(&model.ReviewRun{}).
			Where("id IN ? AND status IN ?", runIDs, active).
			Updates(map[string]any{
				"status": model.ReviewRunCancelled, "error_code": code,
				"finished_at": now, "updated_at": now,
			}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.ReviewRunToken{}).
			Where("run_id IN ? AND consumed_at IS NULL", runIDs).
			Update("consumed_at", now).Error; err != nil {
			return err
		}
	}
	if err := tx.Where("project_id = ?", projectID).Delete(&model.ReviewDebounce{}).Error; err != nil {
		return err
	}
	// 推进 epoch 并清 pending：停用/换仓库时若同步正在进行，旧快照不能在
	// 停用之后继续发布或创建视觉运行。
	return tx.Model(&model.ReviewPullRequest{}).
		Where("project_id = ?", projectID).
		Updates(map[string]any{
			"sync_pending": false,
			"sync_epoch":   gorm.Expr("sync_epoch + 1"),
			"updated_at":   now,
		}).Error
}
