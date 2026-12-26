package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/forge"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 派发（INT-135）：签发运行令牌 → 渲染系统提示词 → launchThread。全部网络
// 调用在事务外；dispatch_started_at 认领保证单次派发，launchSent 语义决定
// 失败处置（未发出=明确失败，发出未确认=等超时）。

// reviewTokenGrace 运行令牌在运行 deadline 之后的缓冲（回报可能踩点到达）。
const reviewTokenGrace = 5 * time.Minute

// issueRunToken 生成 fsr_ 令牌并把 SHA-256 落库。调度认领面已保证同一运行
// 只走到一次签发点（已签发的运行不再被重认领，见 dispatchRuns 的
// NOT EXISTS 条件）；这里的 upsert 只作兜底——真发生重复派发时旧令牌失效，
// 由超时兜底，绝不静默放行两套令牌。
func (s *ReviewService) issueRunToken(run *model.ReviewRun, now time.Time) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := "fsr_" + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	row := &model.ReviewRunToken{
		RunID:     run.ID,
		TokenHash: hex.EncodeToString(sum[:]),
		CreatedAt: now,
		ExpiresAt: run.DeadlineAt.Add(reviewTokenGrace),
	}
	if err := s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "run_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"token_hash", "created_at", "expires_at", "consumed_at"}),
	}).Create(row).Error; err != nil {
		return "", err
	}
	return token, nil
}

// launchRun 一次运行的事务外派发。任何先决失败都把运行落成
// failed/dispatch_failed + 通知；RPC 发出但结果未达保持 dispatched 等超时。
func (s *ReviewService) launchRun(ctx context.Context, runID string, now time.Time) {
	// 与删除项目的清理互斥：删除会先取消非终态运行并停线程，启动不能在
	// 清理之后才把线程建成（那时运行行已被 CASCADE 删掉）。
	unlock := s.lockProject(projectIDForRun(s.db, runID))
	defer unlock()
	var run model.ReviewRun
	if err := s.db.Where("id = ?", runID).First(&run).Error; err != nil {
		return
	}
	if run.Status != model.ReviewRunDispatched {
		return
	}
	fail := func(msg string) {
		s.failRunDispatch(run.ID, "dispatch_failed", msg, now)
	}

	// 项目绑定：t3_project_id 以绑定表真值为准（组合里快照值只做展示）。
	var binding model.ProjectT3Binding
	if err := s.db.Where("project_id = ? AND environment_id = ?", run.ProjectID, run.EnvironmentID).
		First(&binding).Error; err != nil {
		fail("环境未绑定该项目或绑定缺失")
		return
	}
	if s.t3 == nil {
		fail("T3 访问面未配置")
		return
	}
	publicURL := ""
	if s.publicURL != nil {
		publicURL = s.publicURL.PublicURL(ctx)
	}
	if publicURL == "" {
		fail("public_url 未配置")
		return
	}

	// 建线程前最后一道关卡：PR 实况必须还是 open（覆盖「排队期间 PR 被关、
	// closed 投递丢失」——closed 有意不进重投，对账不会补）。已关闭/合并
	// 直接落 cancelled/pr_closed 终态，不建线程。检查必须在签发令牌之前：
	// 只有从未签发的运行才会被 dispatchRuns 的认领超窗重新认领——读 PR 失败
	// 时同样不落终态、不签令牌，留给下一轮。确定性失败（仓库/PR 已删、凭证
	// 被拒/吊销、集成行缺失、密文损坏）每轮重认领结果相同：按消费防抖/轮询
	// 的同一口径直接落终态报真实原因，不空转到 deadline 误报超时。
	prCtx, prCancel := context.WithTimeout(ctx, 30*time.Second)
	client, clientErr := s.reviewClient(prCtx, run.IntegrationID, run.RepoFullName)
	var pr *forge.PullRequest
	if clientErr == nil {
		pr, clientErr = client.GetPullRequest(prCtx, run.RepoFullName, run.PRNumber)
	}
	prCancel()
	if clientErr != nil {
		switch {
		case forge.IsNotFound(clientErr):
			// GitHub/Forgejo 对无权限资源也回 404（凭证吊销、仓库转私有、
			// 安装被卸）——仓库级复核消歧：仓库可读而 PR 404 = PR 真已删，
			// 同「PR 已关」终局不另发通知；仓库同样确定性读不到 = 访问权
			// 丧失，报 access_denied 真实原因；探测本身瞬时失败不证明任何
			// 一边，等重认领。
			var probeErr error
			if client != nil {
				repoCtx, repoCancel := context.WithTimeout(ctx, 10*time.Second)
				probeErr = client.GetRepository(repoCtx, run.RepoFullName)
				repoCancel()
			}
			switch {
			case probeErr == nil:
				s.cancelRunPRClosed(&run, now)
			case deterministicReviewAccessErr(probeErr):
				s.failRunDispatch(run.ID, "access_denied", clientErr.Error(), now)
			default:
				s.logger.Warn("派发前仓库级复核失败，运行等待重新认领",
					zap.String("run", run.ID), zap.Error(probeErr))
			}
		case deterministicReviewAccessErr(clientErr):
			s.failRunDispatch(run.ID, "access_denied", clientErr.Error(), now)
		default:
			s.logger.Warn("派发前读取 PR 失败，运行等待重新认领",
				zap.String("run", run.ID), zap.Error(clientErr))
		}
		return
	}
	if !prReviewable(pr) {
		s.cancelRunPRClosed(&run, now)
		return
	}

	if run.Kind == model.ReviewKindCode {
		if pr.HeadSHA != run.HeadSHA || pr.BaseRef != run.BaseRef || !reviewObjectID(run.HeadSHA) || !reviewObjectID(pr.BaseSHA) {
			fail("审查目标已变化或缺少有效的提交 SHA，请重新发起审查")
			return
		}
		// launchRun 持有项目锁。同轮多个模型沿用首次派发的基线，主线推进也不漂移。
		// 只标记本次派发，升级前已启动的同轮工作树仍要正常回收。
		var pinned string
		if err := s.db.Model(&model.ReviewRun{}).
			Where("project_id = ? AND integration_id = ? AND repo_full_name = ? AND pr_number = ? AND round_number = ? AND head_sha = ? AND kind = 'code' AND base_sha <> ''", run.ProjectID, run.IntegrationID, run.RepoFullName, run.PRNumber, run.RoundNumber, run.HeadSHA).
			Limit(1).Pluck("base_sha", &pinned).Error; err != nil {
			fail("读取审查基线失败")
			return
		}
		if pinned == "" {
			pinned = pr.BaseSHA
		}
		run.BaseSHA = pinned
		// 与基线一同标记无工作树待回收，使终态行不进入定时回收的部分索引。
		result := s.db.Model(&model.ReviewRun{}).
			Where("id = ? AND status = ?", run.ID, model.ReviewRunDispatched).
			Updates(map[string]any{"base_sha": pinned, "worktree_state": model.ReviewWorktreeRemoved})
		if result.Error != nil {
			fail("保存审查基线失败")
			return
		}
		if result.RowsAffected == 0 {
			return
		}
	}
	token, err := s.issueRunToken(&run, now)
	if err != nil {
		fail("签发运行令牌失败")
		return
	}
	// 增量复核基线与轮次上限（INT-204）：都只在令牌签发之后、渲染提示词之前
	// 现查一次，查询失败分别回退全量/默认 3，不让派发失败。上限按受审 head
	// 数计（reviewedHeadCount），同 head 重跑不消耗额度。
	prev := s.prevReviewedHeadSHA(ctx, &run)
	if !reviewObjectID(prev) {
		prev = ""
	}
	prompt := renderReviewPrompt(&run, publicURL, token, prev,
		s.reviewedHeadCount(run.ProjectID, run.RepoFullName, run.PRNumber, run.IntegrationID, run.RoundNumber),
		s.reviewRoundCap(run.ProjectID))

	// 模型选择：options 按 id 排序映射成 T3 [{id,value}]。
	selection := &api.T3ModelSelection{InstanceId: run.InstanceID, Model: run.Model}
	var opts []api.ReviewModelOption
	if run.ModelOptionsJSON != "" {
		_ = json.Unmarshal([]byte(run.ModelOptionsJSON), &opts)
	}
	for _, o := range opts {
		selection.Options = append(selection.Options, api.T3ModelOption{Id: o.Id, Value: o.Value})
	}

	workspace := &api.T3ThreadWorkspace{Type: "root"}

	req := &T3CreateThreadRequest{
		ProjectId:      binding.T3ProjectID,
		ThreadId:       &run.ThreadID,
		CommandId:      &run.LaunchCommandID,
		Title:          api.Ptr(reviewThreadTitle(&run)),
		ModelSelection: selection,
		RuntimeMode:    api.Ptr(api.FullAccess),
		Workspace:      workspace,
		Message: api.CreateT3ThreadRequest_Message{
			MessageId: &run.InitialMessageID,
			Text:      prompt,
		},
	}
	result, launchSent, err := s.t3.CreateThreadForAgent(ctx, run.UserID, run.EnvironmentID, req)
	if err != nil {
		if !launchSent {
			s.failRunDispatch(run.ID, "dispatch_failed", err.Error(), now)
			return
		}
		// 已发出未确认：保留 dispatched 等 deadline 超时兜底。
		s.logger.Warn("审查线程启动结果未确认", zap.String("run", run.ID), zap.Error(err))
		return
	}

	// 线程确实建成了：不论运行是否在启动准备期间被新 SHA 取消/超时，都要把
	// launch 目标与工作区根目录落库——归档与工作区回收都以「线程已确认」为
	// 前提。Agent 可能先鉴权把 dispatched_at 写上了，所以元数据按「字段仍为
	// 空」单独更新，dispatched_at 只在为空时补。
	if err := s.db.Model(&model.ReviewRun{}).
		Where("id = ? AND workspace_root = ''", run.ID).
		Updates(map[string]any{
			"t3_project_id":  binding.T3ProjectID,
			"thread_id":      result.ThreadId,
			"workspace_root": binding.WorkspaceRoot,
			"updated_at":     now,
		}).Error; err != nil {
		s.logger.Error("更新审查运行 launch 快照失败", zap.String("run", run.ID), zap.Error(err))
		return
	}
	if err := s.db.Model(&model.ReviewRun{}).
		Where("id = ? AND dispatched_at IS NULL", run.ID).
		Updates(map[string]any{"dispatched_at": now, "updated_at": now}).Error; err != nil {
		s.logger.Error("更新审查运行派发状态失败", zap.String("run", run.ID), zap.Error(err))
		return
	}
}

// projectIDForRun 读运行所属项目（读取失败返回空串，锁退化为按空串串行）。
func projectIDForRun(db *gorm.DB, runID string) string {
	var projectID string
	_ = db.Model(&model.ReviewRun{}).Where("id = ?", runID).Select("project_id").Scan(&projectID).Error
	return projectID
}

// prevReviewedHeadSHA 增量复核的上一轮受审 head（INT-204）：取上一轮
// （round_number-1）同 (project, repo, pr, integration) 的代码运行作基线，
// 四个条件全部满足才可增量：①上一轮所有代码组合都 completed——快推时上一
// 轮会被 supersede 置 cancelled（或 failed/timed_out），未完成的组合对
// 历史代码的覆盖从未发生，只能靠全量兜住（审查 R2：多组合的 any 语义会
// 漏覆盖）；②本轮组合在上一轮有同组合的 completed 运行——项目中途新增/
// 更换组合时，新组合对 base...prev 的覆盖从未发生，没有同组合历史结论就
// 回退全量（审查 R3，身份按环境+harness+模型+规范化 options 全比）；
// ③上一轮 head 与本轮不同（manual/comment 同 head 重跑恒开新轮，
// diff X...X 为空，重审必须是全量）；④base_ref 精确一致（分支名大小写敏
// 感；base 变了整体 diff 的对照面已换，增量口径不成立）。返回空串 = 回退
// 全量；查询失败只记 Warn 回退全量，派发不该因一次读库失败而失败。
func (s *ReviewService) prevReviewedHeadSHA(ctx context.Context, run *model.ReviewRun) string {
	prevRuns, err := s.runsAtRound(ctx, run, run.RoundNumber-1, model.ReviewKindCode)
	if err != nil {
		s.logger.Warn("查询上一轮代码运行失败，回退全量审查",
			zap.String("run", run.ID), zap.Error(err))
		return ""
	}
	if len(prevRuns) == 0 || prevRuns[0].BaseRef != run.BaseRef {
		return ""
	}
	// 上一轮必须每个代码组合都 completed（审查 R2）：any 语义下多组合项目
	// 里部分组合 failed/timed_out/cancelled 时，这些组合对 prev 之前代码的
	// 覆盖从未发生，增量口径又会把未改动代码上的新问题压到 P0/P1——历史
	// 侧的 P2/Note 就永久丢了；有缺口就回退全量。
	for i := range prevRuns {
		if prevRuns[i].Status != model.ReviewRunCompleted {
			return ""
		}
	}
	// 本轮组合必须在上一轮有自己的 completed 覆盖（审查 R3）：项目中途新增
	// 或更换组合时，新组合在上一轮根本没有运行，增量口径会让它漏审
	// base...prev 的 P2/Note——没有同组合的历史结论就回退全量。组合身份按
	// 环境+harness+模型+规范化的 options 全比（与组合唯一索引同口径），
	// 任何一项不同都视为新组合。
	covered := false
	for i := range prevRuns {
		p := &prevRuns[i]
		if p.EnvironmentID == run.EnvironmentID && p.InstanceID == run.InstanceID &&
			p.Model == run.Model && p.ModelOptionsJSON == run.ModelOptionsJSON {
			covered = true
			break
		}
	}
	if !covered {
		return ""
	}
	if strings.EqualFold(prevRuns[0].HeadSHA, run.HeadSHA) {
		return ""
	}
	return prevRuns[0].HeadSHA
}

// reviewRoundCap 项目轮次上限（INT-204）：无设置行或查询失败都按默认 3 兜底
// 并记 Warn——超限口径只是减速阈值，读取失败不该阻断开轮；无行只会出现在
// 排队窗口内项目被停用/删除的竞态里，同样值得留痕。
func (s *ReviewService) reviewRoundCap(projectID string) int {
	var row model.ProjectReviewSettings
	if err := s.db.Select("round_cap").Where("project_id = ?", projectID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			s.logger.Warn("项目无审查设置行，轮次上限按默认值处理",
				zap.String("project", projectID))
		} else {
			s.logger.Warn("读取项目轮次上限失败，按默认值处理",
				zap.String("project", projectID), zap.Error(err))
		}
		return reviewDefaultRoundCap
	}
	return normalizeRoundCap(row.RoundCap)
}

// reviewedHeadCount 本 PR 截至某轮（含）受审的 head 数（INT-204）：manual/
// comment 同 head 重跑恒开新轮但不引入新审查对象，不消耗轮次上限额度，所以
// 上限按 distinct head_sha 计而非轮次号。历史轮（round_number < upTo）只
// 计真正派发过的 head（dispatched_at 非空）——排队后从未派发就被 supersede
// 的 head 没消耗过任何审查，连快推 3–4 次也不会把第一次真正复审提前推进
// 超限口径（审查 R2）；当前轮（round_number = upTo）按运行行存在即计，不
// 看 dispatched_at——首个组合渲染提示词时本轮还没派发，不这样算的话同轮
// 各组合与同步侧会拿到不同的受审 head 数，同一个 head 有一半组合全量、一
// 半超限（审查 R3）。查询失败按 0 兜底（fail-open，审查 R5）：上限口径会隐去 P2/Note，一次瞬
// 时 DB 抖动就让未超限的 PR 静默变严是错误方向——宁可多审一轮；只记
// Warn，不让派发/同步失败。
func (s *ReviewService) reviewedHeadCount(projectID, repoFullName string, prNumber int, integrationID string, upToRound int) int {
	var n int64
	if err := s.db.Model(&model.ReviewRun{}).
		Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND kind = ? AND round_number <= ? AND (round_number = ? OR dispatched_at IS NOT NULL)",
			projectID, repoFullName, prNumber, integrationID, model.ReviewKindCode, upToRound, upToRound).
		Distinct("head_sha").Count(&n).Error; err != nil {
		s.logger.Warn("统计受审 head 数失败，本轮按不超限处理",
			zap.String("project", projectID), zap.String("repo", repoFullName),
			zap.Int("pr", prNumber), zap.Error(err))
		return 0
	}
	return int(n)
}

// failRunDispatch 派发失败终态：failed + 消费令牌 + 置 PR sync_pending + 通知。
func (s *ReviewService) failRunDispatch(runID, code, msg string, now time.Time) error {
	var run model.ReviewRun
	err := s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.ReviewRun{}).
			Where("id = ? AND status IN ?", runID,
				[]model.ReviewRunStatus{model.ReviewRunQueued, model.ReviewRunDispatched, model.ReviewRunRunning}).
			Updates(map[string]any{
				"status":        model.ReviewRunFailed,
				"error_code":    code,
				"error_message": msg,
				"finished_at":   now,
				"updated_at":    now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		if err := tx.Where("id = ?", runID).First(&run).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.ReviewRunToken{}).
			Where("run_id = ? AND consumed_at IS NULL", runID).
			Update("consumed_at", now).Error; err != nil {
			return err
		}
		return s.markPRSyncPendingByRepoTx(tx, run.IntegrationID, run.ProjectID, run.RepoFullName, run.PRNumber, now)
	})
	if err != nil {
		return errs.ErrInternal
	}
	if run.ID == "" {
		// 同一失败回报并发重放可幂等，其余终态不可覆盖。
		var current model.ReviewRun
		if s.db.First(&current, "id = ?", runID).Error == nil && current.Status == model.ReviewRunFailed && current.ErrorCode == code {
			return nil
		}
		return errs.ErrRunTokenInvalid
	}
	s.publishReviewNotification(&run, model.NotificationReviewDispatchFailed, msg, now)
	return nil
}

// cancelRunPRClosed PR 已关闭时把运行落终态：cancelled + error_code=pr_closed
// + 消费令牌 + 置 PR sync_pending。与 failRunDispatch 同构但不是派发失败——
// PR 关闭是正常终局，不发 dispatch_failed 通知。
func (s *ReviewService) cancelRunPRClosed(run *model.ReviewRun, now time.Time) {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.ReviewRun{}).
			Where("id = ? AND status IN ?", run.ID,
				[]model.ReviewRunStatus{model.ReviewRunQueued, model.ReviewRunDispatched, model.ReviewRunRunning}).
			Updates(map[string]any{
				"status":      model.ReviewRunCancelled,
				"error_code":  "pr_closed",
				"finished_at": now,
				"updated_at":  now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		if err := tx.Model(&model.ReviewRunToken{}).
			Where("run_id = ? AND consumed_at IS NULL", run.ID).
			Update("consumed_at", now).Error; err != nil {
			return err
		}
		return s.markPRSyncPendingByRepoTx(tx, run.IntegrationID, run.ProjectID, run.RepoFullName, run.PRNumber, now)
	})
	if err != nil {
		s.logger.Error("PR 关闭收尾运行失败", zap.String("run", run.ID), zap.Error(err))
	}
}

// markPRSyncPendingByRepoTx 本 (项目, 集成) 总账置 sync_pending（不重取项目
// ——行已存在）。主键含 project_id 与 integration_id：其他键的同仓库账本不置。
func (s *ReviewService) markPRSyncPendingByRepoTx(tx *gorm.DB, integrationID, projectID, repo string, prNumber int, now time.Time) error {
	return tx.Model(&model.ReviewPullRequest{}).
		Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ?",
			projectID, repo, prNumber, integrationID).
		Updates(map[string]any{
			"sync_pending": true,
			"sync_epoch":   gorm.Expr("sync_epoch + 1"),
			"updated_at":   now,
		}).Error
}

// publishReviewNotification 审查故障通知（dedup 按 run+kind；无运行时不发）。
func (s *ReviewService) publishReviewNotification(run *model.ReviewRun, kind model.NotificationKind, problem string, now time.Time) {
	if s.sink == nil || run.ID == "" {
		return
	}
	prURL := run.PRURL
	if prURL == "" {
		prURL = run.RepoFullName + " PR #" + strconv.Itoa(run.PRNumber)
	}
	err := s.sink.Publish(NotificationInput{
		UserID:        run.UserID,
		Kind:          kind,
		Title:         reviewNotificationTitle(kind, prURL),
		Body:          problem,
		EnvironmentID: run.EnvironmentID,
		ThreadID:      run.ThreadID,
		ProblemKey:    run.ID,
	})
	if err != nil {
		s.logger.Warn("写审查通知失败", zap.String("run", run.ID), zap.Error(err))
	}
}

// reviewNotificationTitle 逐 run 通知的标题（INT-170 起逐 run 只剩派发失败
// 与超时；回收问题走 publishCleanupAggregate 按（环境, 仓库, 原因）聚合）。
func reviewNotificationTitle(kind model.NotificationKind, prURL string) string {
	switch kind {
	case model.NotificationReviewRunTimeout:
		return "PR 审查超时：" + prURL
	case model.NotificationReviewDispatchFailed:
		return "PR 审查派发失败：" + prURL
	}
	return "PR 审查：" + prURL
}

// 只有完整对象 ID 可以嵌入审查命令，不能让 ref 或参数参与解析。
func reviewObjectID(id string) bool {
	if len(id) != 40 && len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.Trim(id, "0") != ""
}
