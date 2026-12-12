package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/forge"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GitHub 产出（INT-135）：sync_pending 的 PR 总账逐行同步到 GitHub——
// commit status（代码审查/视觉审查两个固定 context）、一条合并顶层评论、
// 每组合一条行内 review、视觉衔接。失败只写 sync_error 下轮重试；
// 成功后按起始 epoch 条件清 sync_pending。

// errReviewSyncDeferred 表示本轮同步主动让路（例如远端 head 已前进、等 webhook
// 推进账本）：不改写 sync_error，也不清 sync_pending。
var errReviewSyncDeferred = errors.New("review: sync deferred")

// errReviewDiffTooLarge GitHub 判定 PR diff 超出上限（确定性失败，重试不可能
// 成功）：行内阶段按「本轮无行内 review」降级收尾，不再保持 sync_pending。
var errReviewDiffTooLarge = errors.New("review: diff too large")

const (
	// reviewSyncRetryBackoff 同一 epoch 同步失败后的退避间隔：调度 tick 是 10s，
	// 持续性失败（SubmitReview 固定 422、评论接口 403）不该每 tick 重放整条
	// 同步——否则读 diff、写评论、写 commit status 都被放大 360 倍/小时，还会
	// 把同一 SHA 的 status 写满 GitHub 的 1000 条上限。超大 diff（4xx + too_large）不在此列：重试不可能成功，走降级收尾、不入退避（见
	// errReviewDiffTooLarge）。新事件（webhook/重跑/超时）会推进 sync_epoch，
	// 立即重新入队，不受退避影响。
	reviewSyncRetryBackoff    = 5 * time.Minute
	reviewCodeStatusContext   = "代码审查"
	reviewVisualStatusContext = "视觉审查"
	reviewCodeCommentMarker   = "<!-- fast-ship-code-review -->"
	reviewVisualCommentMarker = "<!-- fast-ship-visual-review -->"
	// reviewInlineCommentMarker 行内意见体的隐藏标记：历史讨论节靠它把机器人
	// 自己的行内意见挡在外面（Forgejo 重启后 selfLogin 未习得时 Self 为空）。
	reviewInlineCommentMarker = "<!-- fast-ship-inline -->"
)

// reviewRoundTag 顶层评论第二行的轮次标记（INT-233）：评论按「marker + 轮次
// 标记」两行合并前缀找回，同一 marker 的历史轮评论不会被认成本轮的——评论
// 因此每轮新发、发出后不再改写。sha 用完整 head SHA，避免短 SHA 碰撞。
// suffix 区分评论角色：终态结论（代码评论、视觉结论）无后缀；视觉沿用占位
// 带 ":carry"、截图不可用占位带 ":screens"——视觉评论一律不按账本 id 短路、
// 只认本角色前缀找回，角色互翻互不认领，终态也不会被占位评论短路。
func reviewRoundTag(meta reviewCommentMeta, suffix string) string {
	return fmt.Sprintf("<!-- fast-ship-round:%s:%d%s -->", meta.HeadSHA, meta.RoundNumber, suffix)
}

// roundCommentPrefix 找回用两行合并前缀（ledger 快照口径，postRoundComment
// 与各调用点共用；格式只此一处，复用 reviewRoundTag 保证与正文一字不差）。
func roundCommentPrefix(marker string, ledger *model.ReviewPullRequest, suffix string) string {
	return marker + "\n" + reviewRoundTag(reviewCommentMeta{
		RepoFullName: ledger.RepoFullName,
		HeadSHA:      ledger.HeadSHA,
		RoundNumber:  ledger.RoundNumber,
	}, suffix)
}

// 顶层评论角色后缀：终态结论无后缀；沿用与「截图不可用」是两种占位角色，
// 各占独立前缀——同轮角色互翻时互不认领，找回也只认本角色。
const (
	roundTagConclusion  = ""
	roundTagCarryNote   = ":carry"
	roundTagScreensNote = ":screens"
)

// statusDesc commit status 的 description 截断（GitHub 上限 140 字节）：
// 按 rune 边界累计到 ≤137 字节再加 "..."——按字节下标切会劈断中文等
// 多字节 UTF-8 序列，产出非法字符串被 GitHub 拒收。
func statusDesc(s string) string {
	const max = 140
	if len(s) <= max {
		return s
	}
	cut := 0
	for i := range s { // i 是各 rune 的起始字节下标；s[:i] 恒在字符边界
		if i > max-3 {
			break
		}
		cut = i
	}
	return s[:cut] + "..."
}

// errReviewSyncAbandoned 同步期间目标已不是本轮的活（账本 epoch 被推进，或项目
// 停用审查/换走审查仓库）：静默放弃本轮，不发 GitHub 产出、不写 sync_error——
// 与「让路」（errReviewSyncDeferred）不同，本行不再属于这次同步。
var errReviewSyncAbandoned = errors.New("review sync abandoned: target changed")

// syncTargetStillCurrent 同步中途复核本轮仍有效：账本 epoch 未被推进，且项目
// enabled 设置行的 (集成, 仓库) 快照仍是本账本的键（项目改仓库/改绑集成/停用
// 审查会同事务改这两处）。
func (s *ReviewService) syncTargetStillCurrent(ledger *model.ReviewPullRequest, epoch int) error {
	current, err := s.ledgerEpochCurrent(ledger, epoch)
	if err != nil {
		return err
	}
	if !current {
		return errReviewSyncAbandoned
	}
	var settings model.ProjectReviewSettings
	// enabled 写成 enabled = 1：gorm bool 列落库就是 0/1，等值形式让谓词能被
	// idx_project_review_settings_repo 的部分索引 WHERE 子句蕴含（裸列名的
	// 真值判定不参与蕴含分析，下同）。
	err = s.db.Select("repo_full_name", "integration_id").
		Where("project_id = ? AND enabled = 1", ledger.ProjectID).First(&settings).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		// 设置行没了（项目被删/从未启用）：不再属于本轮。
		return errReviewSyncAbandoned
	case err != nil:
		// DB 故障不是「目标失效」：与上面的 epoch 复核同口径往外抛，让同步
		// 记 sync_error 下轮重试，不要静默吞掉一个真正的错误。
		return err
	}
	if settings.RepoFullName != ledger.RepoFullName || settings.IntegrationID != ledger.IntegrationID {
		return errReviewSyncAbandoned
	}
	return nil
}

// guardedSyncClient 在每次平台写之前复核本轮仍有效：远端副作用无法回滚，
// 复核只能放在写之前。读操作原样透传（Embedding 提供），只有会改变远端
// 状态的四个方法被拦。
type guardedSyncClient struct {
	forge.ReviewClient
	check func() error
}

func (c guardedSyncClient) CreateCommitStatus(ctx context.Context, repoFullName, sha, state, statusContext, description, targetURL string) error {
	if err := c.check(); err != nil {
		return err
	}
	return c.ReviewClient.CreateCommitStatus(ctx, repoFullName, sha, state, statusContext, description, targetURL)
}

func (c guardedSyncClient) CreatePullRequestComment(ctx context.Context, repoFullName string, number int, body string) (int64, error) {
	if err := c.check(); err != nil {
		return 0, err
	}
	return c.ReviewClient.CreatePullRequestComment(ctx, repoFullName, number, body)
}

func (c guardedSyncClient) SubmitReview(ctx context.Context, repoFullName string, number int, in forge.ReviewInput) (int64, error) {
	if err := c.check(); err != nil {
		return 0, err
	}
	return c.ReviewClient.SubmitReview(ctx, repoFullName, number, in)
}

// lockForPR 每 PR 一把进程内锁：键含集成 + 项目 + 仓库 + PR——ledger 按
// (integration_id, project_id, repo, pr) 分区，跨集成/跨项目的同名 PR
// 互不串行（GitHub 镜像仓与 Forgejo 源仓同名时不再互相排队）。
func (s *ReviewService) lockForPR(integrationID, projectID, repo string, prNumber int) *sync.Mutex {
	key := integrationID + "\x00" + projectID + "\x00" + repo + "#" + strconv.Itoa(prNumber)
	s.prLocksMu.Lock()
	defer s.prLocksMu.Unlock()
	lock, ok := s.prLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		s.prLocks[key] = lock
	}
	return lock
}

// syncPendingPRs 逐行处理 sync_pending 的 PR 总账。只处理项目设置仍 enabled
// 的账本行：被接管/停用项目的残留行不再发 GitHub 产出——同一仓库的
// 状态与评论由当前 enabled 项目独占。
func (s *ReviewService) syncPendingPRs(now time.Time) {
	var rows []model.ReviewPullRequest
	// 三重要求：pending、所属项目仍启用、且账本的 (集成, 仓库) 键就是该项目
	// enabled 设置行的归一快照（审查对象的唯一真相）。项目换过仓库或改绑集成
	// 后旧键的 ledger 可能因旧运行收尾再次置 pending，不能在新键的项目上把它
	// 同步出去；公开仓库 ≠ 代码仓库时，公开仓库的账本行同样不再同步。
	// 退避：同一 epoch 最近失败过的行等 reviewSyncRetryBackoff 再试（新事件
	// 推进 epoch 后立即入队，见常量注释）。
	if err := s.db.Where(`sync_pending = 1
		AND (sync_failed_epoch <> sync_epoch OR updated_at <= ?)
		AND EXISTS (
			SELECT 1 FROM project_review_settings s
			WHERE s.project_id = review_pull_requests.project_id
			  AND s.enabled = 1
			  AND s.integration_id = review_pull_requests.integration_id
			  AND s.repo_full_name = review_pull_requests.repo_full_name
		)`, now.Add(-reviewSyncRetryBackoff)).
		Order("updated_at ASC").Limit(reviewStageBatch).
		Find(&rows).Error; err != nil {
		s.logger.Error("查询待同步 PR 失败", zap.Error(err))
		return
	}
	for i := range rows {
		s.syncOnePR(&rows[i])
	}
}

// syncOnePR 一个 PR 的 GitHub 同步（同 PR 串行）。重读账本后先做准入复核
// （pending 未清、epoch 未推进、项目 enabled 设置行的快照仍是本仓库）：从
// syncPendingPRs 选出到执行之间项目可能已换审查仓库或停用审查，不再属于
// 本轮的活直接放弃，不发任何 GitHub 请求也不写库；通过后 epoch 即重读值，
// 失败写 sync_error（epoch 守卫），成功按 epoch 清 pending。
func (s *ReviewService) syncOnePR(ledger *model.ReviewPullRequest) {
	key := ledger.IntegrationID + "\x00" + ledger.ProjectID + "\x00" +
		ledger.RepoFullName + "#" + strconv.Itoa(ledger.PRNumber)
	lock := s.lockForPR(ledger.IntegrationID, ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber)
	lock.Lock()
	defer func() {
		// 摘除锁条目：syncOnePR 只被单进程调度循环串行调用，不存在等在同
		// 一把锁上的并发 goroutine——本轮处理完即摘除，prLocks 大小只随
		// "正在同步的 PR"增长而不是随历史 PR 数无界增长。
		s.prLocksMu.Lock()
		if s.prLocks[key] == lock {
			delete(s.prLocks, key)
		}
		s.prLocksMu.Unlock()
		lock.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var cur model.ReviewPullRequest
	if err := s.db.Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ?",
		ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID).First(&cur).Error; err != nil {
		return
	}
	// 准入复核：项目换仓库/改绑集成/停用审查会同事务清 pending、推进 epoch、
	// 刷新设置行快照，任一不成立说明本行已被移出本轮，直接放弃（这是放弃，
	// 不是让路）。
	var settings model.ProjectReviewSettings
	if err := s.db.Select("repo_full_name", "integration_id").
		Where("project_id = ? AND enabled = 1", cur.ProjectID).
		First(&settings).Error; err != nil {
		return
	}
	if !cur.SyncPending || cur.SyncEpoch != ledger.SyncEpoch ||
		settings.RepoFullName != cur.RepoFullName || settings.IntegrationID != cur.IntegrationID {
		return
	}
	epoch := cur.SyncEpoch
	now := time.Now().UTC()

	syncErr := s.doSyncPR(ctx, &cur, epoch, now)
	if errors.Is(syncErr, errReviewSyncDeferred) {
		// 主动让路（远端 head 已前进、等 webhook）：不算同步失败，不清 pending。
		return
	}
	if errors.Is(syncErr, errReviewSyncAbandoned) {
		// 同步中途目标失效：静默放弃，不写 sync_error（本行已不属这次同步）。
		return
	}
	if syncErr != nil {
		s.db.Model(&model.ReviewPullRequest{}).
			Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND sync_epoch = ?",
				cur.ProjectID, cur.RepoFullName, cur.PRNumber, cur.IntegrationID, epoch).
			Updates(map[string]any{
				"sync_error":        syncErr.Error(),
				"sync_failed_epoch": epoch,
				"updated_at":        now,
			})
		s.logger.Warn("PR 审查同步失败（退避后重试）",
			zap.String("repo", cur.RepoFullName), zap.Int("pr", cur.PRNumber), zap.Error(syncErr))
		return
	}
	s.db.Model(&model.ReviewPullRequest{}).
		Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND sync_epoch = ?",
			cur.ProjectID, cur.RepoFullName, cur.PRNumber, cur.IntegrationID, epoch).
		Updates(map[string]any{
			"sync_pending":      false,
			"sync_error":        "",
			"sync_failed_epoch": 0,
			"updated_at":        now,
		})
}

// doSyncPR 同步主体：读 PR 实时数据 → 代码汇总状态/评论/行内 → 视觉衔接。
// epoch 为进入 syncOnePR 时捕获的总账快照；所有中段写库带 sync_epoch 条件
// ——同步期间总账被推进（新 webhook/重跑/取消）时条件不命中，立即放弃本
// 轮落库，陈旧快照的结论不得写回（sync_pending 留给新 epoch 的下轮重试）。
func (s *ReviewService) doSyncPR(ctx context.Context, ledger *model.ReviewPullRequest, epoch int, now time.Time) error {
	if ledger.HeadSHA == "" {
		return nil
	}
	rawClient, err := s.reviewClient(ctx, ledger.IntegrationID, ledger.RepoFullName)
	if err != nil {
		return err
	}
	// 每次平台写之前复核本轮仍有效（账本 epoch 未推进、项目审查仓库仍是
	// 本仓库）：同步可能持续数十秒，期间项目改仓库/停用审查不该把产出写到
	// 已切换掉的旧仓库，而远端副作用发出去就收不回来。
	client := guardedSyncClient{
		ReviewClient: rawClient,
		check:        func() error { return s.syncTargetStillCurrent(ledger, epoch) },
	}
	pr, err := client.GetPullRequest(ctx, ledger.RepoFullName, ledger.PRNumber)
	if err != nil {
		return errs.New(errs.ErrGitHubAPI.Code, "读取 PR 失败: "+err.Error())
	}
	// 首次远端写之前的复核（读 PR 是只读，不算产出）。
	if err := s.syncTargetStillCurrent(ledger, epoch); err != nil {
		return err
	}
	// 链接身份随运行起始快照钉死：本轮的账本与 client 都指向进入时的
	// GitHub PR，同步中途项目改绑 Forgejo 会推进 epoch（写前复核会中止
	// 本轮），但复核与取用之间仍有窗口——每次都现读会把 Forgejo blob
	// 链接写进 GitHub 评论。快照一次让链接与本轮实际发布目标同源。
	links := forgeLinksForProject(ctx, s.db, ledger.ProjectID, githubWebBase(s.cfg))
	// PR 已关闭/合并：不写任何 GitHub 产出（合并后 head 不再变化，下面的
	// SHA 让路判断不会拦住写入，必须先判关闭）。同一事务清 pending、推进
	// epoch 并取消在途运行——与 webhook closed 分支同口径；ledger 更新带
	// epoch 守卫：同步期间账本被新事件推进（如 reopened 已开新轮）时不动，
	// 交给新 epoch 的下一轮。
	if !prReviewable(pr) {
		var done bool
		err := s.db.Transaction(func(tx *gorm.DB) error {
			res := tx.Model(&model.ReviewPullRequest{}).
				Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND sync_epoch = ?",
					ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, epoch).
				Updates(map[string]any{
					"sync_pending": false,
					"sync_epoch":   gorm.Expr("sync_epoch + 1"),
					// sync_error 一并清：外层成功收尾按进入时的旧 epoch 更新，
					// 条件对不上，不清就会把上一次的失败文案永久留在账本上。
					"sync_error": "",
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil
			}
			done = true
			return s.supersedePRRunsTx(tx, ledger.IntegrationID, ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, now)
		})
		if err != nil {
			return errs.New(errs.ErrInternal.Code, "PR 关闭收尾失败: "+err.Error())
		}
		if !done {
			return errReviewSyncAbandoned
		}
		return nil
	}
	// GitHub 上已经前进、但 webhook 还没处理时，账本与运行仍是旧 SHA：此时
	// 不能拿新 PR 描述/SHA 去发布旧轮结论或建视觉运行。保留 pending 等 webhook
	// 推进（webhook 会清 pending 并推进 head）。
	if ledger.HeadSHA != "" && pr.HeadSHA != "" && !strings.EqualFold(pr.HeadSHA, ledger.HeadSHA) {
		s.logger.Info("PR head 已前进但 webhook 未处理，跳过本次同步",
			zap.String("repo", ledger.RepoFullName), zap.Int("pr", ledger.PRNumber),
			zap.String("ledger", ledger.HeadSHA), zap.String("remote", pr.HeadSHA))
		return errReviewSyncDeferred
	}
	targetURL := pr.HTMLURL
	if targetURL == "" {
		targetURL = ledger.RepoFullName + "/pull/" + strconv.Itoa(ledger.PRNumber)
	}

	var codeRuns, visualRuns []model.ReviewRun
	if err := s.db.Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND head_sha = ? AND round_number = ? AND kind = ?",
		ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, ledger.HeadSHA, ledger.RoundNumber, model.ReviewKindCode).
		Order("created_at ASC").Find(&codeRuns).Error; err != nil {
		return errs.ErrInternal
	}
	if err := s.db.Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND head_sha = ? AND round_number = ? AND kind = ?",
		ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, ledger.HeadSHA, ledger.RoundNumber, model.ReviewKindVisual).
		Order("created_at ASC").Find(&visualRuns).Error; err != nil {
		return errs.ErrInternal
	}

	// 项目轮次上限（INT-204）：评论、状态描述与行内的超限口径按设置行的
	// round_cap 判。读取失败按默认 3 兜底记 Warn——同步不该因一次设置读取
	// 失败而中断；无行（项目被删/停用竞态）同属兜底，后续的 guarded 写前
	// 复核会拦截失效目标。必须在步骤 1 之前算好：commit status 描述也按
	// 超限口径省略 P2，否则状态文案与顶层评论红绿口径不一致（审查 R2）。
	roundCap := reviewDefaultRoundCap
	var capRow model.ProjectReviewSettings
	if err := s.db.Select("round_cap").
		Where("project_id = ? AND enabled = 1", ledger.ProjectID).First(&capRow).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			s.logger.Warn("读取项目轮次上限失败，按默认值处理",
				zap.String("project", ledger.ProjectID), zap.Error(err))
		}
	} else {
		roundCap = normalizeRoundCap(capRow.RoundCap)
	}
	// 超限判定按受审 head 数而非轮次号：manual/comment 同 head 重跑不消耗
	// 额度（INT-204 审查 R1）。这里一次算好，状态/评论/行内/diff 读取共用。
	reviewedHeads := s.reviewedHeadCount(ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, ledger.RoundNumber)
	overCap := roundCap > 0 && reviewedHeads > roundCap

	// 1. 代码 commit status（状态变化才写）。
	codeState, codeDesc := summarizeCodeRuns(codeRuns, overCap)
	if codeState != ledger.CodeStatus {
		if err := client.CreateCommitStatus(ctx, ledger.RepoFullName,
			ledger.HeadSHA, codeState, reviewCodeStatusContext, statusDesc(codeDesc), targetURL); err != nil {
			return errs.New(errs.ErrGitHubAPI.Code, "写代码审查状态失败: "+err.Error())
		}
		ok, err := s.updateLedgerEpoch(ledger, epoch, map[string]any{"code_status": codeState})
		if err != nil {
			return errs.New(errs.ErrInternal.Code, "更新代码审查状态失败: "+err.Error())
		}
		if !ok {
			return nil
		}
		ledger.CodeStatus = codeState
	}

	// 2. 视觉衔接决策（仅当全部代码运行终态后才有意义；视觉运行已建时走汇总）。
	// retrying 同一快照的失败重试（sync_failed_epoch 已记当前 epoch）：视觉
	// commit status 已经写成功、只是后续写评论失败时，退避重试不再每轮追加
	// 一条相同 context 的 status（GitHub 同一 SHA + context 有 1000 条上限）。
	retrying := ledger.SyncFailedEpoch == epoch
	visualCarry := false
	if len(visualRuns) == 0 {
		outcome, decErr := s.decideVisualForPR(ctx, ledger, pr, codeRuns, rawClient)
		if decErr != nil {
			return decErr
		}
		switch outcome.Decision {
		case visualWait:
			// 代码审查还有在途运行：本轮同步只发布代码侧产出，不写视觉状态、
			// 不发视觉评论、不动截图指纹——代码结论还没落定，任何视觉判断
			// （沿用/开轮/截图不可用）都可能建立在即将被推翻的输入上。等代码
			// 全部终态后的下一次同步事件再做决策。
		case visualScreensUnavailable:
			// 截图全部下载失败：不建视觉运行，给「视觉审查」写一条明确的
			// failure。指纹不入账——重试发生在下一次同步事件（新推送产生
			// 新 SHA、或手动重跑；reopened 对同一 SHA 不会再次进入同步，
			// webhook 把已有运行的事件一律忽略），系统不为「截图不可用」
			// 单独排定时重试。每次事件都写当前原因（与 visualCarryFailure
			// 分支一致）：沿用上一轮的旧描述会保留语义不同的文案。
			// 上一轮视觉意见尚未处理时，代码顶层评论同样要带「截图复核意见
			// 尚未处理」——与 visualCarryFailure 分支口径一致；上一轮通过或
			// 没有上一轮时不置真（不能拿不存在的遗留去催复核者）。
			visualCarry = priorVisualFailure(outcome.PriorRuns)
			reason := outcome.ScreensUnavailableReason
			if reason == "" {
				reason = "截图全部下载失败"
			}
			desc := "截图无法下载，未做视觉审查：" + reason
			if !(retrying && ledger.VisualStatus == "failure") {
				if err := client.CreateCommitStatus(ctx, ledger.RepoFullName,
					ledger.HeadSHA, "failure", reviewVisualStatusContext, statusDesc(desc), targetURL); err != nil {
					return errs.New(errs.ErrGitHubAPI.Code, "写视觉审查状态失败: "+err.Error())
				}
			}
			ok, err := s.updateLedgerEpoch(ledger, epoch, map[string]any{"visual_status": "failure"})
			if err != nil {
				return errs.ErrInternal
			}
			if !ok {
				return nil
			}
			ledger.VisualStatus = "failure"
			// 上一轮有视觉运行就说明 PR 上应有视觉评论（上一轮结论/carry 分支
			// 发过）：本轮照常新发一条（INT-233，每轮新发不改写）——新 head 的
			// 截图集合已换且全部下不来，「截图未变化」的说法不再成立；找回按
			// 「marker + 本轮轮次标记」前缀，找不到才创建。没有上一轮视觉运行时
			// 不新发——从未做过视觉审查的 head 不值得多一条只有说明的评论
			//（status 已表达结论）。
			if len(outcome.PriorRuns) > 0 {
				if ok, err := s.ledgerEpochCurrent(ledger, epoch); err != nil {
					return errs.New(errs.ErrInternal.Code, "复核同步 epoch 失败: "+err.Error())
				} else if !ok {
					return nil
				}
				body := buildScreensUnavailableComment(reviewCommentMeta{
					RepoFullName: ledger.RepoFullName,
					HeadSHA:      ledger.HeadSHA,
					RoundNumber:  ledger.RoundNumber,
					links:        links,
				}, outcome.PriorRuns)
				if err := s.postRoundComment(ctx, client, ledger,
					roundCommentPrefix(reviewVisualCommentMarker, ledger, roundTagScreensNote),
					body, "visual_comment_id", 0); err != nil {
					return err
				}
			}
		case visualStart:
			// 指纹随运行同一事务落账：GitHub pending 写失败时账本指纹也已推进，
			// 重试走汇总分支不会留下「账本描述更早轮材料」的错配。
			created, aborted, createErr := s.createVisualRuns(ledger, pr, codeRuns, now, outcome.FingerprintToStore)
			if createErr != nil {
				return createErr
			}
			if aborted {
				return nil // 快照已被推进（新 webhook/重跑/取消），放弃本轮同步
			}
			if len(created) == 0 {
				// 没有真正建出视觉运行（例如同步期间被停用/组合为空）：
				// 不能发「视觉审查中」，交给下一轮重新决策。
				break
			}
			visualRuns = created
			if err := client.CreateCommitStatus(ctx, ledger.RepoFullName,
				ledger.HeadSHA, "pending", reviewVisualStatusContext, statusDesc("视觉审查中"), targetURL); err != nil {
				return errs.New(errs.ErrGitHubAPI.Code, "写视觉审查状态失败: "+err.Error())
			}
			ok, err := s.updateLedgerEpoch(ledger, epoch, map[string]any{"visual_status": "pending"})
			if err != nil {
				return errs.ErrInternal
			}
			if !ok {
				return nil
			}
			ledger.VisualStatus = "pending"
			if outcome.FingerprintToStore != "" {
				ledger.VisualScreensFingerprint = outcome.FingerprintToStore
			}
		case visualCarryFailure:
			visualCarry = true
			desc := visualCarryDescription(outcome.PriorRuns)
			if !(retrying && ledger.VisualStatus == "failure") {
				if err := client.CreateCommitStatus(ctx, ledger.RepoFullName,
					ledger.HeadSHA, "failure", reviewVisualStatusContext, statusDesc(desc), targetURL); err != nil {
					return errs.New(errs.ErrGitHubAPI.Code, "写视觉审查状态失败: "+err.Error())
				}
			}
			fields := map[string]any{"visual_status": "failure"}
			// 内容指纹是本次探测刚拿到的新知识（如作者换了 URL 但图没变）：
			// 一并落账，否则内容相同的判定没存住，后续同步事件会反复重探。
			if outcome.FingerprintToStore != "" {
				fields["visual_screens_fingerprint"] = outcome.FingerprintToStore
			}
			ok, err := s.updateLedgerEpoch(ledger, epoch, fields)
			if err != nil {
				return errs.ErrInternal
			}
			if !ok {
				return nil
			}
			ledger.VisualStatus = "failure"
			if outcome.FingerprintToStore != "" {
				ledger.VisualScreensFingerprint = outcome.FingerprintToStore
			}
			if err := s.postVisualComment(ctx, client, ledger, nil, outcome.PriorRuns, visualCarryTextPending, now, links); err != nil {
				return err
			}
		case visualCarrySuccess:
			// 截图内容未变且上轮视觉后无 UI 改动：上一轮的通过就是本 head 的
			// 结论，把 success 带过来（开轮清空了 visual_status），否则新提交
			// 会没有视觉结论。走到这里的 ScreensChanged 必为 false。
			// 沿用上一轮通过：账本已经是 success 就不再写（开轮已清空
			// visual_status，首次照常写；同一快照的失败重试不重复写同一状态）。
			if ledger.VisualStatus != "success" {
				desc := "审查通过（沿用上一轮）"
				if outcome.HasScreenshots && !outcome.ScreensChanged {
					desc = "审查通过（沿用上一轮，截图未变化）"
				}
				if err := client.CreateCommitStatus(ctx, ledger.RepoFullName,
					ledger.HeadSHA, "success", reviewVisualStatusContext,
					statusDesc(desc), targetURL); err != nil {
					return errs.New(errs.ErrGitHubAPI.Code, "写视觉审查状态失败: "+err.Error())
				}
			}
			fields := map[string]any{"visual_status": "success"}
			if outcome.FingerprintToStore != "" {
				fields["visual_screens_fingerprint"] = outcome.FingerprintToStore
			}
			ok, err := s.updateLedgerEpoch(ledger, epoch, fields)
			if err != nil {
				return errs.ErrInternal
			}
			if !ok {
				return nil
			}
			ledger.VisualStatus = "success"
			if outcome.FingerprintToStore != "" {
				ledger.VisualScreensFingerprint = outcome.FingerprintToStore
			}
			// 「沿用上一轮」的视觉评论每轮照常新发一条（INT-233）：留痕——
			// 上一轮的评论保持原样，复核者在本 head 也能看到沿用关系。
			if err := s.postVisualComment(ctx, client, ledger, nil, outcome.PriorRuns, visualCarryTextPassed, now, links); err != nil {
				return err
			}
		case visualNone:
			// 截图集合已判定「没有可服务的截图」（描述里没有引用、或全部「不
			// 是图」）：结清态指纹入账，同一集合后续同步事件不再重探。不写视
			// 觉状态——上一轮的结论不是本 head 的结论，不能冒充（尤其不能在
			// 上一轮失败时冒充通过，musiver PR #563 的红绿反复正源于此）。
			if outcome.ScreensSettled {
				stored := encodeScreensFingerprint(screensFingerprint{urlFP: outcome.Fingerprint, settledNone: true})
				ok, err := s.updateLedgerEpoch(ledger, epoch, map[string]any{"visual_screens_fingerprint": stored})
				if err != nil {
					return errs.ErrInternal
				}
				if !ok {
					return nil
				}
				ledger.VisualScreensFingerprint = stored
			}
		default:
			// 决策枚举已全覆盖，不应到达。保持什么都不写：这里凭空补一条
			// success（旧实现的行为）正是状态红绿反复的来源之一。
		}
	}

	// 3. 代码顶层评论。写之前复核 epoch：同步期间有新 SHA 进来时，旧快照的
	// 评论与行内 review 都不应再发。
	if ok, err := s.ledgerEpochCurrent(ledger, epoch); err != nil {
		return errs.New(errs.ErrInternal.Code, "复核同步 epoch 失败: "+err.Error())
	} else if !ok {
		return nil
	}
	// 只发结论、不发进行中（INT-233）：还有在途组合时本轮不发顶层评论，
	// 进行中状态只由 pending 的 commit status 表达；被新推送取代的半截轮次
	// 因此不会留下评论。
	codeAllTerminal := true
	for i := range codeRuns {
		if !codeRuns[i].Status.Terminal() {
			codeAllTerminal = false
			break
		}
	}
	// diff 在 step 3 前读一次：顶层评论的「未行内标注」注记与 step 4 的行内
	// review 共用同一份解析结果，不再两处各读一遍。暂时性读失败时先不发代码
	// 评论（INT-233：不发按「本轮没读 diff」口径的半截评论）：commit status
	// 已写完，退避重试读到 diff 后再发完整口径的评论；只有行内 review 依赖
	// diff，推迟的错误在 step 5 之后统一上报，账本保持 sync_pending。diff
	// 超限的确定性失败按「本轮无行内行」降级收尾，评论按首次口径一次写定
	// （见 step 4 的 inlineDeferred 与 postRoundComment）。
	// 项目轮次上限已在步骤 1 前算好（roundCap/reviewedHeads/overCap）。
	inlineLines, inlineErr := s.fetchInlineLines(ctx, client, ledger, codeRuns, overCap)
	diffUnavailable := errors.Is(inlineErr, errReviewDiffTooLarge)
	switch {
	case diffUnavailable:
		// 确定性失败：不是「本 tick 重试」的暂时态，Info 记录降级决策即可。
		s.logger.Info("PR diff 超出 GitHub 上限，本轮按无行内标注降级收尾",
			zap.String("repo", ledger.RepoFullName), zap.Int("pr", ledger.PRNumber), zap.Error(inlineErr))
	case inlineErr != nil:
		// 这是「本 tick 重试」的暂时态：真正的失败由同步收尾的 Warn 与账本
		// sync_error 记录，不必每 10 秒多一条 Warn。顶层评论本轮不发，重试
		// 读到 diff 后再发，不留「没读 diff」口径的中间态评论。
		s.logger.Info("读取 PR diff 失败，本轮跳过顶层评论与行内 review",
			zap.String("repo", ledger.RepoFullName), zap.Int("pr", ledger.PRNumber), zap.Error(inlineErr))
	}
	if codeAllTerminal && (inlineErr == nil || diffUnavailable) {
		codeBody := buildCodeComment(reviewCommentMeta{
			RepoFullName:    ledger.RepoFullName,
			HeadSHA:         ledger.HeadSHA,
			RoundNumber:     ledger.RoundNumber,
			DiffUnavailable: diffUnavailable,
			RoundCap:        roundCap,
			ReviewedHeads:   reviewedHeads,
			links:           links,
		}, codeRuns, inlineLines, visualCarry)
		// postRoundComment 每轮只建不改：本轮已发过就跳过，同轮重试不产生
		// 重复评论；diff 超限轮的评论按首次口径一次写定，后续自愈只补行内
		// review，不改评论注记。
		if err := s.postRoundComment(ctx, client, ledger,
			roundCommentPrefix(reviewCodeCommentMarker, ledger, roundTagConclusion),
			codeBody, "code_comment_id", ledger.CodeCommentID); err != nil {
			return err
		}
	}

	// 4. 行内 review：每个 completed 且未 posted 的代码运行，有效行发 review。
	// diff 读不到时本轮推迟这一步（不标记已发布，下一轮重试），但不打断后面
	// 与 diff 无关的视觉收尾——推迟的错误在 step 5 之后统一上报，账本保持
	// sync_pending。diff 超限（errReviewDiffTooLarge）是确定性失败，退避重试
	// 永远撞同一堵墙，不推迟：按「本轮无行内 review」降级收尾——评论已注明
	// 原因、P0–P2 仍在评论里，本轮正常清 pending 与 sync_error；行内运行保持
	// posted_at 为空、不留任何「已降级」持久标记，同一 (head, round) 的下一次
	// 同步事件（同轮其他组合完成/失败、超时收尾）diff 读得到时自动补发行内
	// review 与注记（自愈）。手动重跑恒开新轮，由新轮运行重新审查，不是补发
	// 旧轮的降级运行。
	inlineDeferred := inlineErr != nil && !diffUnavailable
	if ok, err := s.ledgerEpochCurrent(ledger, epoch); err != nil {
		return errs.New(errs.ErrInternal.Code, "复核同步 epoch 失败: "+err.Error())
	} else if !ok {
		return nil
	}
	// 只有 diff 真读到（inlineErr == nil）才发行内 review：暂时态推迟、超限降级
	// 都不进这里——降级时若进了本函数，空 inlineLines 不会提交任何 review，却会
	// 把 posted_at 写上，下一次同步事件就不再补发，自愈通道随之关闭。
	if inlineErr == nil {
		if err := s.postInlineReviews(ctx, client, ledger, codeRuns, inlineLines, epoch, now, overCap); err != nil {
			return err
		}
	}

	// 5. 视觉运行存在时的状态与评论。
	if len(visualRuns) > 0 {
		if ok, err := s.ledgerEpochCurrent(ledger, epoch); err != nil {
			return errs.ErrInternal
		} else if !ok {
			return nil
		}
		vs, vdesc := summarizeVisualRuns(visualRuns)
		if vs != ledger.VisualStatus {
			if err := client.CreateCommitStatus(ctx, ledger.RepoFullName,
				ledger.HeadSHA, vs, reviewVisualStatusContext, statusDesc(vdesc), targetURL); err != nil {
				return errs.New(errs.ErrGitHubAPI.Code, "写视觉审查状态失败: "+err.Error())
			}
			ok, err := s.updateLedgerEpoch(ledger, epoch, map[string]any{"visual_status": vs})
			if err != nil {
				return errs.ErrInternal
			}
			if !ok {
				return nil
			}
			ledger.VisualStatus = vs
		}
		if vs != "pending" {
			if err := s.postVisualComment(ctx, client, ledger, visualRuns, nil, "", now, links); err != nil {
				return err
			}
		}
	}
	if inlineDeferred {
		return inlineErr // 行内 review 推迟：保持 pending，下一轮 diff 读得到时补发
	}
	return nil
}

// updateLedgerEpoch 同步中段的总账写回：sync_epoch 守卫——命中返回 true；
// 不命中说明同步期间总账被推进（epoch 已变），本次快照作废，调用方应中止。
// ledgerEpochCurrent 同步中途复核总账 epoch：新 webhook 推进过就停止本次
// 剩余的 GitHub 写（评论/行内 review/视觉状态），避免把被取代 SHA 的结论
// 继续写出去。
func (s *ReviewService) ledgerEpochCurrent(ledger *model.ReviewPullRequest, epoch int) (bool, error) {
	var cur int
	if err := s.db.Model(&model.ReviewPullRequest{}).
		Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ?",
			ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID).
		Select("sync_epoch").Scan(&cur).Error; err != nil {
		return false, err
	}
	return cur == epoch, nil
}

func (s *ReviewService) updateLedgerEpoch(ledger *model.ReviewPullRequest, epoch int, fields map[string]any) (bool, error) {
	res := s.db.Model(&model.ReviewPullRequest{}).
		Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND sync_epoch = ?",
			ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, epoch).
		Updates(fields)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// postRoundComment 顶层评论的唯一写入口，每轮新发、只建不改（INT-233）：
// 本轮评论已存在（优先看账本记的 comment id；id 缺失——写回失败/进程重启——
// 时按「marker + 轮次标记」两行合并前缀找回，与 FindPullRequestComment 同
// 口径）就跳过，不存在才新建并写回 id。没有 PATCH、没有 404 回退、没有
// 正文比对去重：同一轮的评论发出后不再改写，历史轮的评论永不触碰；找回后
// 顺手把 id 补记回账本（写回失败只记日志，下一轮多一次列表读而已）。账本
// id 命中时不复核远端：评论被人为删除就留到下一轮新事件再说，不做轮内
// 重建——重建会让「只发一次」变成难以推断的多状态机。
func (s *ReviewService) postRoundComment(ctx context.Context, client forge.ReviewClient,
	ledger *model.ReviewPullRequest, prefix, body, idColumn string, savedID int64) error {
	if savedID != 0 {
		return nil
	}
	commentID, found, err := client.FindPullRequestComment(ctx, ledger.RepoFullName, ledger.PRNumber, prefix)
	if err != nil {
		return errs.New(errs.ErrGitHubAPI.Code, "查找顶层评论失败: "+err.Error())
	}
	if found {
		s.recordCommentID(ledger, idColumn, commentID)
		return nil
	}
	newID, err := client.CreatePullRequestComment(ctx, ledger.RepoFullName, ledger.PRNumber, body)
	if err != nil {
		return errs.New(errs.ErrGitHubAPI.Code, "创建顶层评论失败: "+err.Error())
	}
	s.recordCommentID(ledger, idColumn, newID)
	return nil
}

// recordCommentID 把顶层评论 id 写回账本。带 head+round 守卫：Create 请求
// 在途时可能手动重跑/评论唤醒开新轮（openRoundTx 清零了评论 id），旧响应
// 返回后不得把旧轮 id 写进新轮账本——否则新轮 postRoundComment 按 id 短路
// 跳过发布，本轮结论永久漏发。命中失败只记日志：本轮按 id 缺失走前缀找回
// 重建幂等，新轮按自己的口径发布。
func (s *ReviewService) recordCommentID(ledger *model.ReviewPullRequest, idColumn string, id int64) {
	if err := s.db.Model(&model.ReviewPullRequest{}).
		Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND head_sha = ? AND round_number = ?",
			ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, ledger.HeadSHA, ledger.RoundNumber).
		Update(idColumn, id).Error; err != nil {
		s.logger.Warn("写回顶层评论 id 失败",
			zap.String("column", idColumn), zap.Int64("comment", id), zap.Error(err))
	}
}

// postVisualComment 视觉顶层评论：本 head 的视觉运行结论或沿用提醒。每轮
// 新发、只建不改（postRoundComment）；carryText 非空表示沿用分支，决定开场
// 白与「仍未解决」渲染口径。
func (s *ReviewService) postVisualComment(ctx context.Context, client forge.ReviewClient,
	ledger *model.ReviewPullRequest, visualRuns []model.ReviewRun, priorRuns []model.ReviewRun, carryText string, now time.Time,
	links forgeLinks) error {
	meta := reviewCommentMeta{
		RepoFullName: ledger.RepoFullName,
		HeadSHA:      ledger.HeadSHA,
		RoundNumber:  ledger.RoundNumber,
		links:        links,
	}
	body := buildVisualComment(meta, visualRuns, priorRuns, carryText)
	// 视觉评论一律不按 visual_comment_id 短路、只认本角色前缀找回
	// （INT-233 审查 R2/R3）：列里可能残留任一占位角色的 id（占位与建视觉
	// 运行非原子、角色互翻），按 savedID 短路会静默吞掉本轮对应角色的评论。
	// 角色前缀互不相同，找回幂等，代价只是每 tick 一次列表读；列只作记录。
	tagSuffix := roundTagConclusion
	if carryText != "" {
		tagSuffix = roundTagCarryNote
	}
	return s.postRoundComment(ctx, client, ledger,
		roundCommentPrefix(reviewVisualCommentMarker, ledger, tagSuffix),
		body, "visual_comment_id", 0)
}

// codeOpenPriorBlocks 结论里仍未解决（status=open）且会阻断的 prior 条目数
// （审查 R5）：增量提示词要求把未解决项逐条标 prior 处置，若平台只看
// findings，未修完的 P0/P1 会从所有用户可见面消失、PR 绿灯合并。原则对齐
// 视觉侧 priorOpenBlocks：级别缺失或未知一律视为阻断（模型显式标了「仍未
// 解决」却漏写级别时不能让结论变绿），P0/P1 阻断，P2/Note 不阻断。
func codeOpenPriorBlocks(prior []api.ReviewPriorDecision) int {
	n := 0
	for _, p := range prior {
		if priorBlocks(p) {
			n++
		}
	}
	return n
}

// priorBlocks 单条 prior 处置是否阻断（审查 R5）：open 且按 priorOpenBlocks
// 阻塞——级别缺失/未知或 P0/P1 阻断，P2/Note/Minor 非阻断；fixed/rejected
// 已了结不阻断。判定函数与视觉侧共用 priorOpenBlocks，单一口径（审查 R6）。
func priorBlocks(p api.ReviewPriorDecision) bool {
	if p.Status != api.ReviewPriorDecisionStatusOpen {
		return false
	}
	return priorOpenBlocks(p.Level)
}

// codePriorDedupeKey 跨运行去重键（INT-207）：级别+定位+正文，与 codeHistory
// 渲染历史遗留的 seenPrior 键同一构造（审查 R5）——同一把尺判断「同一条遗留」。
func codePriorDedupeKey(p api.ReviewPriorDecision) string {
	return fmt.Sprintf("%s|%s|%s", priorLevelText(p.Level), priorLoc(p), p.Body)
}

// codeOpenPriorBlocksAcrossRuns 跨运行去重后的 prior(open) 阻塞遗留计数
// （INT-207）：多组合增量轮里同一历史遗留项会被每个组合各自标 open（各自的
// 复核结论都真实），逐运行求和会把 1 条遗留显示成 N 条。这里按 codeHistory
// 同款键「首个报告的运行计数，其余跳过」——单运行时与 codeOpenPriorBlocks
// 相等，多组合时等于实际遗留条目数。result_json 不可解析的运行照旧跳过。
func codeOpenPriorBlocksAcrossRuns(runs []model.ReviewRun) int {
	seen := map[string]bool{}
	n := 0
	for i := range runs {
		var result api.ReviewCodeResult
		if json.Unmarshal([]byte(runs[i].ResultJSON), &result) != nil {
			continue
		}
		for _, p := range result.Prior {
			if !priorBlocks(p) {
				continue
			}
			key := codePriorDedupeKey(p)
			if seen[key] {
				continue
			}
			seen[key] = true
			n++
		}
	}
	return n
}

// summarizeCodeRuns 代码审查汇总状态（status 描述 ≤140 字符由调用方截断）。
// 状态数两处（审查 R5）：result.findings 的 P0/P1/P2 + prior(open) 的遗留
// 阻断项——增量提示词要求把未解决项标 prior 处置，只看 findings 的话未修
// 完的 P0/P1 会绿灯合并；prior 的 fixed/rejected 是已了结的处置，不计入
// （INT-204，有单测钉死）。
// 判红口径（INT-204）：只有 P0/P1 才 failure——P2 是修法局部的边界建议，
// 全量重审下每轮都可能有，判红会让小 PR 永远挂红；只有 P2 时 success 且
// 描述带条数，复核者仍能看到建议量。overCap（审查 R2）：超限轮的描述也
// 按「只报告 P0/P1」收敛——failure 只列 P0/P1，P2-only 直接「审查通过」，
// 与顶层评论「无阻断问题。」的红绿口径一致，不然状态文案把超限口径又
// 破坏了。
func summarizeCodeRuns(runs []model.ReviewRun, overCap bool) (state, description string) {
	if len(runs) == 0 {
		return "pending", "审查中"
	}
	for _, r := range runs {
		if !r.Status.Terminal() {
			return "pending", "审查中"
		}
	}
	for _, r := range runs {
		if r.Status != model.ReviewRunCompleted {
			return "error", "审查未完成：" + runCombinationLabel(&r) + " 失败"
		}
	}
	counts := map[string]int{"P0": 0, "P1": 0, "P2": 0}
	// openBlocks 是 prior(open) 里的遗留阻断项（审查 R5）：增量轮未修完的
	// P0/P1 被标 prior(open) 时同样计入判红，不能绿灯合并。多组合按
	// （级别+定位+正文）跨运行去重（INT-207），同一条遗留不被算 N 次。
	openBlocks := codeOpenPriorBlocksAcrossRuns(runs)
	for _, r := range runs {
		var result api.ReviewCodeResult
		if json.Unmarshal([]byte(r.ResultJSON), &result) != nil {
			continue
		}
		for _, f := range result.Findings {
			switch f.Level {
			case api.P0:
				counts["P0"]++
			case api.P1:
				counts["P1"]++
			case api.P2:
				counts["P2"]++
			}
		}
	}
	// 阻断口径（审查 R5）：findings 的 P0/P1 + prior(open) 遗留阻断项。
	if counts["P0"]+counts["P1"]+openBlocks > 0 {
		levels := []string{"P0", "P1"}
		if !overCap {
			levels = append(levels, "P2")
		}
		var parts []string
		for _, lvl := range levels {
			if counts[lvl] > 0 {
				parts = append(parts, fmt.Sprintf("%s %d 条", lvl, counts[lvl]))
			}
		}
		if openBlocks > 0 {
			parts = append(parts, fmt.Sprintf("遗留未解决 %d 条", openBlocks))
		}
		return "failure", "发现问题：" + strings.Join(parts, "，")
	}
	if counts["P2"] > 0 && !overCap {
		return "success", fmt.Sprintf("审查通过（P2 建议 %d 条）", counts["P2"])
	}
	return "success", "审查通过"
}

// summarizeVisualRuns 视觉审查汇总：active → pending；未完成的运行 → error；
// blocker/worth_fixing（含 prior 里仍未解决的）→ failure；否则 success。计数
// 走 visualFailureTotals（findings 逐运行求和 + prior(open) 遗留跨运行去重，
// INT-207），与状态判定、评论渲染、Web 计数同一口径。
func summarizeVisualRuns(runs []model.ReviewRun) (state, description string) {
	for _, r := range runs {
		if !r.Status.Terminal() {
			return "pending", "视觉审查中"
		}
	}
	for _, r := range runs {
		if r.Status != model.ReviewRunCompleted {
			return "error", "视觉审查未完成：" + runCombinationLabel(&r) + " 失败"
		}
	}
	n := visualFailureTotals(runs)
	if n > 0 {
		return "failure", fmt.Sprintf("发现 %d 条问题", n)
	}
	return "success", "审查通过"
}

// reviewCommentMeta 顶层评论的定位信息：标题带短 SHA 与轮次，发现链接指向
// head blob 的行锚点（按项目代码仓集成构造，links）。DiffUnavailable 表示
// GitHub 拒绝返回 diff（超限，确定性失败），本轮无行内 review，评论按此注明
// 原因。
type reviewCommentMeta struct {
	RepoFullName    string
	HeadSHA         string
	RoundNumber     int
	DiffUnavailable bool
	// RoundCap 项目轮次上限（INT-204）：与 ReviewedHeads 一起定超限口径
	// ——ReviewedHeads 超过 RoundCap 即超限：一句话结论与计数只看 P0/P1、
	// 表格下注明超限、分节不渲染 P2/Note、行内跳过 P2。上限按受审 head 数计
	// （manual/comment 同 head 重跑不消耗额度，审查 R1）。0 = 不限（仅测试
	// 手写 meta 出现；生产路径必须填设置值，读取失败按默认 3 兜底）。
	RoundCap int
	// ReviewedHeads 本 PR 截至本轮受审的 head 数（同 RoundCap，INT-204；
	// 0 仅测试手写 meta）。
	ReviewedHeads int
	// links 行锚链接的集成构造面（INT-166）：零值 = 内置 github-default 口径
	// （forgeBase 对空串去尾后为空，仅测试手写 meta 时出现；生产路径一律经
	// forgeLinksForProject 解析并自带兜底）。
	links forgeLinks
}

// reviewRunStatusText 总览表的状态列文案：非终态一律「审查中」。
func reviewRunStatusText(s model.ReviewRunStatus) string {
	switch s {
	case model.ReviewRunCompleted:
		return "完成"
	case model.ReviewRunFailed:
		return "失败"
	case model.ReviewRunTimedOut:
		return "超时"
	case model.ReviewRunCancelled:
		return "已取消"
	}
	return "审查中"
}

// reviewBlobURL 指向 head 提交中文件行锚点的链接（INT-166 起按项目代码仓
// 集成的 base_url 构造，GitHub 形态与旧硬编码逐字一致；分段 PathEscape 规则
// 见 forgeLinks.BlobLineURL）。
func reviewBlobURL(meta reviewCommentMeta, file string, line int) string {
	return meta.links.BlobLineURL(meta.RepoFullName, meta.HeadSHA, file, line)
}

// markdownLinkText 转义 Markdown 链接文本里的结构性字符：`[`、`]` 会截断
// `[file:line](url)` 的文本段，反斜杠本身也要转义。
func markdownLinkText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `[`, `\[`)
	s = strings.ReplaceAll(s, `]`, `\]`)
	return s
}

// markdownTableCell 把任意值放进 Markdown 表格单元格：换行会拆行破坏表格，
// 先换成空格；`|` 会拆列，转义之。反斜杠必须先转义——否则输入里的 `\|`
// 会变成 `\\|`，GFM 把 `\\` 当字面反斜杠、后面的 `|` 仍是裸分隔符。
func markdownTableCell(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "|", "\\|")
}

// writeCodeFinding 输出一条 P0–P2 发现：级别加粗开头，位置用指向 head blob
// 行锚点的链接；行号缺失或不在 diff 右侧有效行内时注明「未行内标注」——
// 该条没有对应的行内 review，作者只在顶层评论能看到。正文另起一行原样输出。
func writeCodeFinding(b *strings.Builder, meta reviewCommentMeta, f api.ReviewCodeFinding, inlineLines map[string]map[int]bool) {
	head := "**" + string(f.Level) + "** "
	switch {
	case f.Line != nil && *f.Line > 0:
		if blobURL := reviewBlobURL(meta, f.File, *f.Line); blobURL != "" {
			head += fmt.Sprintf("[%s:%d](%s)", markdownLinkText(f.File), *f.Line, blobURL)
		} else {
			// 集成行解析失败（改绑竞态窗口）拼不出链接：纯文本位置，不发
			// []() 形态的空链接。
			head += f.File + ":" + strconv.Itoa(*f.Line)
		}
		// inlineLines == nil 表示本轮没读 diff（例如没有可标注的行内发现），
		// 无从判断行号是否有效，不臆断加注。
		if inlineLines != nil && !inlineLines[f.File][*f.Line] {
			head += "（未行内标注）"
		}
	default:
		head += f.File + "（未行内标注）"
	}
	fmt.Fprintf(b, "%s\n%s\n\n", head, f.Body)
}

// buildCodeComment 代码审查顶层评论正文：marker + 标题（短 SHA + 轮次）+
// 一句话结论 + 组合总览表 + 按组合分节（模型 · 实例、选项小字、引用块摘要、
// 按级别排序的发现、Note 折叠）+ 视觉待办/遗留提示 + 复审说明。
// inlineLines 是 PR diff 右侧有效行（nil 表示本轮没读 diff）：有行号的
// P0–P2 若不在其中，注明「未行内标注」提示作者该条只在评论里。
// 超限轮次（meta.RoundCap > 0 且 RoundNumber 超过它，INT-204）：一句话结论
// 与计数只看 P0/P1，分节不渲染 P2、Note 折叠整段不出现，表格下注明超限。
func buildCodeComment(meta reviewCommentMeta, codeRuns []model.ReviewRun, inlineLines map[string]map[int]bool, visualCarryFailure bool) string {
	// 超限判定：按受审 head 数而非轮次号（同 head 重跑不消耗额度，审查 R1）；
	// RoundCap<=0 = 不限（仅测试手写 meta），生产路径总填设置值。
	overCap := meta.RoundCap > 0 && meta.ReviewedHeads > meta.RoundCap
	// 状态与计数先算一次：一句话结论与总览表共用，避免两处各解析一遍 result_json。
	type comboStat struct {
		status string         // 总览表状态列文案
		counts map[string]int // nil = 未完成或 result_json 不可解析，总览表填 –
		// openPrior 本组合结论里仍未解决（status=open）的 prior 条目（审查
		// R5）：分节渲染「仍未解决」，超限轮只留阻断级别。
		openPrior []api.ReviewPriorDecision
	}
	stats := make([]comboStat, len(codeRuns))
	completed, unfinished := 0, 0
	totals := map[string]int{"P0": 0, "P1": 0, "P2": 0}
	// totalsOpenBlocks 汇总 prior(open) 的遗留阻断项（审查 R5）：与
	// summarizeCodeRuns 同口径，未修完的 P0/P1 标 prior(open) 也计入判红，
	// 不让它在任何用户可见面上消失。多组合按（级别+定位+正文）跨运行去重
	// （INT-207），同一条遗留不被算 N 次；各组合分节仍完整渲染自己的遗留。
	totalsOpenBlocks := codeOpenPriorBlocksAcrossRuns(codeRuns)
	for i := range codeRuns {
		r := &codeRuns[i]
		st := comboStat{status: reviewRunStatusText(r.Status)}
		switch {
		case r.Status == model.ReviewRunCompleted:
			completed++
			var result api.ReviewCodeResult
			if json.Unmarshal([]byte(r.ResultJSON), &result) == nil {
				c := map[string]int{"P0": 0, "P1": 0, "P2": 0, "Note": 0}
				for _, f := range result.Findings {
					switch f.Level {
					case api.P0:
						c["P0"]++
					case api.P1:
						c["P1"]++
					case api.P2:
						c["P2"]++
					case api.Note:
						c["Note"]++
					}
				}
				st.counts = c
				for _, lvl := range []string{"P0", "P1", "P2"} {
					totals[lvl] += c[lvl]
				}
				st.openPrior = openPriorDecisions(result.Prior)
			}
		case r.Status.Terminal():
			unfinished++
		}
		stats[i] = st
	}

	var b strings.Builder
	b.WriteString(reviewCodeCommentMarker + "\n")
	b.WriteString(reviewRoundTag(meta, roundTagConclusion) + "\n")
	fmt.Fprintf(&b, "## 代码审查 · %s · 第 %d 轮\n\n", reviewShortSHA(meta.HeadSHA), meta.RoundNumber)

	// 一句话结论：优先级 在途 → 未完成 → 全净 → 按级别计数（只列非零级别）。
	// 超限轮（INT-204）只看阻断问题：P0/P1>0 时计数也只列 P0/P1（P2 已被
	// 口径省略）；无阻断但有 P2 时明说建议量；全净措辞从「P0–P2」换成「阻断
	// 问题」，与超限口径一致。
	// 阻断口径（审查 R5）：findings 的 P0/P1 + prior(open) 遗留阻断项，
	// 与 summarizeCodeRuns 同口径——增量轮未修完的 P0/P1 标 prior(open)
	// 也判红，不在任何面上消失。
	blocking := totals["P0"] + totals["P1"] + totalsOpenBlocks
	// appendBlockingParts 组一句话结论的级别计数，两个分支共用遗留段。
	appendBlockingParts := func(levels []string) string {
		var parts []string
		for _, lvl := range levels {
			if totals[lvl] > 0 {
				parts = append(parts, fmt.Sprintf("%s %d 条", lvl, totals[lvl]))
			}
		}
		if totalsOpenBlocks > 0 {
			parts = append(parts, fmt.Sprintf("遗留未解决 %d 条", totalsOpenBlocks))
		}
		return strings.Join(parts, "、")
	}
	switch {
	case completed+unfinished < len(codeRuns):
		fmt.Fprintf(&b, "审查进行中：%d/%d 个组合已完成。\n\n", completed, len(codeRuns))
	case unfinished > 0:
		fmt.Fprintf(&b, "%d 个组合未完成。\n\n", unfinished)
	case blocking+totals["P2"] == 0:
		cleanText := "全部组合通过，未发现 P0–P2 问题。"
		if overCap {
			cleanText = "全部组合通过，未发现阻断问题。"
		}
		b.WriteString(cleanText + "\n\n")
	case blocking == 0:
		// P2 不是阻断问题（INT-204）：状态已是 success，结论措辞与之一致，
		// 不写「发现」制造红感。超限轮更严：P2/Note 一律省略，连建议数也不
		// 出现在结论里（契约「超限后只报告 P0/P1」）。
		if overCap {
			b.WriteString("无阻断问题。\n\n")
		} else {
			fmt.Fprintf(&b, "无阻断问题，另有 P2 建议 %d 条。\n\n", totals["P2"])
		}
	case overCap:
		// 超限轮有阻断问题时计数只列 P0/P1：P2/Note 已被口径省略，不该再
		// 出现在结论里。
		fmt.Fprintf(&b, "发现 %s。\n\n", appendBlockingParts([]string{"P0", "P1"}))
	default:
		fmt.Fprintf(&b, "发现 %s。\n\n", appendBlockingParts([]string{"P0", "P1", "P2"}))
	}

	// 总览表：每组合一行；计数列只对 completed 且可解析的组合统计。
	// 超限轮（INT-204）P2/Note 计数列也省略（填 –）：口径是「只报告 P0/P1」，
	// 计数可见而正文隐藏会自相矛盾；省略行为由表格下的注明行解释。
	b.WriteString("| 组合 | 状态 | P0 | P1 | P2 | Note |\n| --- | --- | --- | --- | --- | --- |\n")
	for i := range codeRuns {
		// 未完成或不可解析的组合四个计数列各填一个 –。
		cell := "– | – | – | –"
		if c := stats[i].counts; c != nil {
			if overCap {
				cell = fmt.Sprintf("%d | %d | – | –", c["P0"], c["P1"])
			} else {
				cell = fmt.Sprintf("%d | %d | %d | %d", c["P0"], c["P1"], c["P2"], c["Note"])
			}
		}
		// 组合名进表格：换行拆行、竖线拆列，都要处理。
		fmt.Fprintf(&b, "| %s | %s | %s |\n",
			markdownTableCell(runCombinationLabel(&codeRuns[i])), stats[i].status, cell)
	}
	b.WriteString("\n")
	// 超限轮注明（INT-204）：表格下紧跟一行，说明本轮只列阻断问题——P2/Note
	// 不在分节里出现是口径决定，不是结果丢失。
	if overCap {
		fmt.Fprintf(&b, "已过轮次上限 %d（按受审 head 计），仅报告阻断问题。\n\n", meta.RoundCap)
	}

	if visualCarryFailure {
		b.WriteString("截图复核意见尚未处理\n\n")
	}
	// GitHub 拒绝返回 diff（超限）时的降级提示：固定文案、不带动态错误文本
	// ——意见仍完整列在下面的分节里，不能静默丢，作者也要知道为什么没有行内
	// review。本轮没读 diff 就不加「未行内标注」注记（writeCodeFinding 的
	// inlineLines == nil 分支已天然满足，不改它）；posted_at 留空且无持久降级
	// 标记，同一 (head, round) 后续同步事件 diff 读得到时照常补发行内 review
	//（自愈只补行内，评论每轮只建不改，本提示按首次口径一次写定、不随后续
	// 事件改写）。
	if meta.DiffUnavailable {
		b.WriteString("本轮 GitHub 拒绝读取 PR diff（超出上限），未发行内 review：以下问题仍完整列出。\n\n")
	}

	for i := range codeRuns {
		r := &codeRuns[i]
		fmt.Fprintf(&b, "### %s\n", runCombinationLabel(r))
		if opts := runCombinationOptions(r); opts != "" {
			// 选项串整体 HTML 转义：值来自项目配置，含 `<`/`&` 会破坏 <sub> 标签。
			fmt.Fprintf(&b, "\n<sub>%s</sub>\n", html.EscapeString(opts))
		}
		b.WriteString("\n")
		switch {
		case r.Status == model.ReviewRunCompleted:
			var result api.ReviewCodeResult
			if json.Unmarshal([]byte(r.ResultJSON), &result) == nil {
				if result.Summary != "" {
					// 摘要用引用块：与发现的正文在视觉上分开，一眼可辨。
					for _, line := range strings.Split(result.Summary, "\n") {
						b.WriteString("> " + line + "\n")
					}
					b.WriteString("\n")
				}
				sort.SliceStable(result.Findings, func(i, j int) bool {
					return codeLevelRank(result.Findings[i].Level) < codeLevelRank(result.Findings[j].Level)
				})
				var notes []api.ReviewCodeFinding
				for _, f := range result.Findings {
					if f.Level == api.Note {
						// 超限轮 Note 一律省略（提示词已要求不提交，这里是防御
						// 历史轮结论在超限同步事件里重渲染）。
						if !overCap {
							notes = append(notes, f)
						}
						continue
					}
					if overCap && f.Level == api.P2 {
						continue
					}
					writeCodeFinding(&b, meta, f, inlineLines)
				}
				if len(notes) > 0 {
					// Note 不阻塞合并，折叠收起，让 P0–P2 保持一屏可见。
					fmt.Fprintf(&b, "<details><summary>Note（%d 条）</summary>\n\n", len(notes))
					for _, n := range notes {
						if n.Line != nil && *n.Line > 0 {
							fmt.Fprintf(&b, "- [%s:%d](%s) %s\n", markdownLinkText(n.File), *n.Line, reviewBlobURL(meta, n.File, *n.Line), n.Body)
						} else {
							fmt.Fprintf(&b, "- %s %s\n", n.File, n.Body)
						}
					}
					b.WriteString("\n</details>\n")
				}
				// 仍未解决（审查 R5）：prior(open) 是上一轮遗留的未了结项，
				// 不渲染就会从评论里消失。超限轮只留阻断级别，P2/Note 遗留
				// 与 findings 里的口径一致被省略；未超限全列，非阻断条目
				// 带「（非阻断）」标记。
				var shown bool
				for _, pr := range stats[i].openPrior {
					blocks := priorBlocks(pr)
					if overCap && !blocks {
						continue
					}
					if !shown {
						b.WriteString("**仍未解决**\n")
						shown = true
					}
					loc := ""
					if pr.File != nil {
						loc = *pr.File
						if pr.Line != nil && *pr.Line > 0 {
							loc = fmt.Sprintf("%s:%d", *pr.File, *pr.Line)
						}
					}
					tag := ""
					if !blocks {
						tag = "（非阻断）"
					}
					fmt.Fprintf(&b, "- 仍未解决 · %s %s%s：%s\n", priorLevelText(pr.Level), loc, tag, pr.Body)
				}
				if shown {
					b.WriteString("\n")
				}
			}
		case r.Status.Terminal():
			// 上游错误文本可能含换行：压成单行，别让它拆开评论结构。
			fmt.Fprintf(&b, "本组合未完成（%s）：%s\n", stats[i].status, singleLine(r.ErrorMessage))
		default:
			b.WriteString("审查中…\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("复审说明：推送新提交后会自动重新审查。")
	return b.String()
}

// fetchInlineLines 读取 PR diff 并解析右侧有效行：顶层评论的「未行内标注」
// 注记与行内 review 的行判定共用同一份结果，diff 只读一次。本轮没有已完成的
// 带行号 P0–P2 发现时返回 nil、不读 diff——此时行内 review 也发不出任何
// 意见，评论注记口径随之放宽（有行号的不加注，因为无从判断）。超限轮次
// （overCap，按受审 head 数判定，INT-204）只认 P0/P1：P2 行内已被口径跳过，
// 不再为它读 diff。
// 读 diff 失败时返回的 err 可能是 errReviewDiffTooLarge（GitHub 判定 diff
// 超出上限的确定性失败，调用方据此降级收尾）；其余为可重试错误。
// 扫描范围刻意不收窄到「尚未行内标注过」的发现（PostedAt == nil）：每次
// resync 都要重算整份注记（已发过的行内 review 不会撤销，注记必须随之保持
// 准确），轻微多一次 diff 读取可接受。
func (s *ReviewService) fetchInlineLines(ctx context.Context, client forge.ReviewClient,
	ledger *model.ReviewPullRequest, codeRuns []model.ReviewRun, overCap bool) (map[string]map[int]bool, error) {
	need := false
	for i := range codeRuns {
		if codeRuns[i].Status != model.ReviewRunCompleted {
			continue
		}
		var result api.ReviewCodeResult
		if json.Unmarshal([]byte(codeRuns[i].ResultJSON), &result) != nil {
			continue
		}
		for _, f := range result.Findings {
			if f.Line != nil && *f.Line > 0 {
				switch f.Level {
				case api.P0, api.P1:
					need = true
				case api.P2:
					if !overCap {
						need = true
					}
				}
			}
		}
		if need {
			break
		}
	}
	if !need {
		return nil, nil
	}
	diff, err := client.GetPullRequestDiff(ctx, ledger.RepoFullName, ledger.PRNumber)
	if err != nil {
		// 先分类：diff 超出 GitHub 上限（4xx + too_large，实测 406）是确定性
		// 失败，退避重试永远撞同一堵墙——包装成哨兵错误让调用方按「本轮无行内
		// 行」降级收尾，而不是把行内意见挂在永远清不掉的 sync_pending 上。
		// 其余照旧按可重试的平台错误上报。原错误保留在链上（%w），日志与
		// 后续分类都能拿到状态码。
		if forge.IsDiffTooLarge(err) {
			return nil, fmt.Errorf("%w: %w", errReviewDiffTooLarge, err)
		}
		return nil, errs.New(errs.ErrGitHubAPI.Code, "读取 diff 失败: "+err.Error())
	}
	return parseDiffRightLines(diff), nil
}

func codeLevelRank(level api.ReviewCodeFindingLevel) int {
	switch level {
	case api.P0:
		return 0
	case api.P1:
		return 1
	case api.P2:
		return 2
	}
	return 3
}

// openPriorDecisions 取结论里仍未解决（status=open）的 prior 条目。fixed /
// rejected 已经了结，只有 open 还挂在复核者头上。
func openPriorDecisions(prior []api.ReviewPriorDecision) []api.ReviewPriorDecision {
	var out []api.ReviewPriorDecision
	for _, p := range prior {
		if p.Status == api.ReviewPriorDecisionStatusOpen {
			out = append(out, p)
		}
	}
	return out
}

// priorLevelText prior 条目的级别展示文本：级别缺失（模型没写）时标注「未分
// 级」，别让列表行变成「- ·：正文」这种残缺形态。
func priorLevelText(level *string) string {
	if level == nil || strings.TrimSpace(*level) == "" {
		return "未分级"
	}
	return *level
}

// appendVisualFindings 把视觉运行的意见条目渲染进正文：按严重度排序，带截图
// 标签/维度/改法；每个组合先「本轮新发现」（findings + unmeasurable，提示词
// 契约约定 findings 只写本轮新问题）再「仍未解决」（prior 里 status=open 的
// 条目——按契约未解决项只标 prior，这里不渲染就会从评论里消失，状态红绿判
// 定也同口径计数）。
// carried=true 表示渲染的是被沿用的上一轮运行：那些 findings 本身就是未解决
// 项，统一归入「仍未解决」，不冒充本轮新发现。buildVisualComment 与
// buildScreensUnavailableComment 共用这段渲染，不复制两份。
func appendVisualFindings(b *strings.Builder, runs []model.ReviewRun, carried bool) {
	rank := func(s api.ReviewVisualFindingSeverity) int {
		switch s {
		case api.Blocker:
			return 0
		case api.WorthFixing:
			return 1
		}
		return 2
	}
	for _, r := range runs {
		var result api.ReviewVisualResult
		if json.Unmarshal([]byte(r.ResultJSON), &result) != nil {
			continue
		}
		fmt.Fprintf(b, "### %s\n", runCombinationLabel(&r))
		if result.Summary != "" {
			b.WriteString(result.Summary + "\n")
		}
		sort.SliceStable(result.Findings, func(i, j int) bool {
			return rank(result.Findings[i].Severity) < rank(result.Findings[j].Severity)
		})
		openPrior := openPriorDecisions(result.Prior)
		hasNew := len(result.Findings) > 0 || len(result.Unmeasurable) > 0
		if carried {
			// 被沿用的上一轮发现全是未解决项：与 prior(open) 合在同一段。
			if hasNew || len(openPrior) > 0 {
				b.WriteString("**仍未解决**\n")
			}
		} else if hasNew {
			b.WriteString("**本轮新发现**\n")
		}
		for _, f := range result.Findings {
			fmt.Fprintf(b, "- %s · %s · %s：%s\n  改法：%s\n", f.Severity, f.Screenshot, f.Dimension, f.Body, f.Fix)
		}
		for _, u := range result.Unmeasurable {
			fmt.Fprintf(b, "- 无法判断 · %s：%s\n", u.Screenshot, u.Reason)
		}
		if !carried && len(openPrior) > 0 {
			b.WriteString("**仍未解决**\n")
		}
		for _, p := range openPrior {
			fmt.Fprintf(b, "- 仍未解决 · %s：%s\n", priorLevelText(p.Level), p.Body)
		}
		b.WriteString("\n")
	}
}

// visualCarryTextPending/Passed 沿用评论的开场白（INT-233 审查 R2）：与沿用
// 分支判定同源——carryFailure（上一轮有 blocker/worth_fixing/prior(open)
// 阻断）写「意见尚未处理」，carrySuccess（沿用通过）写「上一轮审查通过」。
// 不从 findings 再推导一套谓词，避免与 priorVisualFailure/Passed 口径漂移。
const (
	visualCarryTextPending = "截图未变化，意见尚未处理"
	visualCarryTextPassed  = "截图未变化，上一轮审查通过"
)

// buildVisualComment 视觉审查顶层评论：标题带短 SHA 与轮次（与代码评论同一
// 定位口径），按组合分节（summary → 本轮新发现 → 仍未解决）；carryText 非空
// 时（沿用分支）正文开头说明沿用原因并指向上轮的轮次与 head——复核者要能
// 知道意见是哪轮留下的，不能只看到一句「未变化」。
func buildVisualComment(meta reviewCommentMeta, visualRuns, priorRuns []model.ReviewRun, carryText string) string {
	carried := carryText != ""
	tagSuffix := roundTagConclusion
	if carried {
		tagSuffix = roundTagCarryNote
	}
	var b strings.Builder
	b.WriteString(reviewVisualCommentMarker + "\n")
	b.WriteString(reviewRoundTag(meta, tagSuffix) + "\n")
	fmt.Fprintf(&b, "## 视觉审查 · %s · 第 %d 轮\n\n", reviewShortSHA(meta.HeadSHA), meta.RoundNumber)
	if carried && len(priorRuns) > 0 {
		fmt.Fprintf(&b, "沿用上一轮视觉审查结论（第 %d 轮 · head %s）：%s。\n\n",
			priorRuns[0].RoundNumber, reviewShortSHA(priorRuns[0].HeadSHA), carryText)
	}
	source := visualRuns
	if carried {
		source = priorRuns
	}
	appendVisualFindings(&b, source, carried)
	return strings.TrimRight(b.String(), "\n")
}

// buildScreensUnavailableComment 截图全部无法下载时的视觉评论正文：沿用同一
// marker 与标题口径，说明本轮未做视觉审查的原因，并保留上一轮的视觉意见条
// 目。每轮新发一条（INT-233 只建不改）：同轮内截图集合再变时本评论保持首次
// 口径，上一轮/更早占位评论原样留作决策轨迹，新结论由视觉 status 表达。
func buildScreensUnavailableComment(meta reviewCommentMeta, priorRuns []model.ReviewRun) string {
	var b strings.Builder
	b.WriteString(reviewVisualCommentMarker + "\n")
	b.WriteString(reviewRoundTag(meta, roundTagScreensNote) + "\n")
	fmt.Fprintf(&b, "## 视觉审查 · %s · 第 %d 轮\n\n", reviewShortSHA(meta.HeadSHA), meta.RoundNumber)
	b.WriteString("本轮 PR 描述里的截图全部无法下载，未做视觉审查。以下为上一轮的视觉审查意见：\n\n")
	appendVisualFindings(&b, priorRuns, true)
	return strings.TrimRight(b.String(), "\n")
}

// postInlineReviews 每个 completed 且 posted_at IS NULL 的代码运行：
// P0–P2 且行号落在 diff 右侧有效行内 → SubmitReview；posted_at=now。
// inlineLines 由调用方传入（fetchInlineLines 的结果），本函数不再自己读 diff
// ——它与顶层评论的「未行内标注」注记同源，保证两处判定一致。overCap 是
// 超限轮标记（按受审 head 数判定，INT-204）：超限轮行内只发 P0/P1，P2 与
// Note 一样跳过。
func (s *ReviewService) postInlineReviews(ctx context.Context, client forge.ReviewClient,
	ledger *model.ReviewPullRequest, codeRuns []model.ReviewRun, inlineLines map[string]map[int]bool,
	epoch int, now time.Time, overCap bool) error {
	var pending []model.ReviewRun
	for _, r := range codeRuns {
		if r.Status == model.ReviewRunCompleted && r.PostedAt == nil {
			pending = append(pending, r)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	// 对账：上一轮可能已经成功提交 review、但响应丢失（posted_at 没写回）。
	// 先拉一次已有 review，命中「同 commit + 同 summary」就认领为已发布，
	// 避免同一批行内意见每轮重复提交。
	existing, err := client.ListReviews(ctx, ledger.RepoFullName, ledger.PRNumber)
	if err != nil {
		return errs.New(errs.ErrGitHubAPI.Code, "读取 review 列表失败: "+err.Error())
	}
	posted := map[string][]int64{} // summary -> review ids（旧评论没有运行标记时的兜底）
	postedByRun := map[string]int64{}
	for _, rev := range existing {
		// 只认已提交态：未提交的 PENDING 草稿及其行内评论对其他用户不可见，
		// 认领其内容会把 pending 运行的 findings 误判已投递而静默漏投。
		if strings.EqualFold(rev.State, "PENDING") {
			continue
		}
		if !strings.EqualFold(rev.CommitID, ledger.HeadSHA) {
			continue
		}
		if id := reviewRunMarkerID(rev.Body); id != "" {
			postedByRun[id] = rev.ID
		}
		if rev.Body != "" {
			posted[rev.Body] = append(posted[rev.Body], rev.ID)
		}
	}
	// nil map 与空结果同义：取不到有效行就不发任何行内意见（与原逻辑一致）。
	valid := inlineLines
	for _, r := range pending {
		// 复核运行仍是 completed：同步期间新 SHA 会把旧运行置 cancelled，
		// 内存里的 codeRuns 是快照，不能据此继续发旧结论。
		var status model.ReviewRunStatus
		if err := s.db.Model(&model.ReviewRun{}).Where("id = ?", r.ID).
			Select("status").Scan(&status).Error; err != nil {
			return errs.New(errs.ErrInternal.Code, "复核运行状态失败: "+err.Error())
		}
		if status != model.ReviewRunCompleted {
			continue
		}
		var result api.ReviewCodeResult
		_ = json.Unmarshal([]byte(r.ResultJSON), &result)
		var comments []forge.ReviewInlineComment
		for _, f := range result.Findings {
			if f.Level == api.Note || f.Line == nil || *f.Line < 1 {
				continue
			}
			if overCap && f.Level == api.P2 {
				continue
			}
			if lines, ok := valid[f.File]; ok && lines[*f.Line] {
				comments = append(comments, forge.ReviewInlineComment{
					Path: f.File, Line: *f.Line, Side: "RIGHT",
					Body: reviewInlineCommentMarker + "\n" + fmt.Sprintf("%s：%s", f.Level, f.Body),
				})
			}
		}
		if id, ok := postedByRun[r.ID]; ok {
			s.db.Model(&model.ReviewRun{}).Where("id = ?", r.ID).
				Updates(map[string]any{"posted_at": now, "review_id": id, "updated_at": now})
			continue
		}
		// 兼容没有运行标记的旧 review：同一 summary 只对应一条待发运行时才认领，
		// 否则无法区分是哪个组合的（宁可重发也不吞掉另一个组合的意见）。
		if ids := posted[r.Summary]; r.Summary != "" && len(ids) == 1 {
			pendingWithSummary := 0
			for _, other := range pending {
				if other.Summary == r.Summary {
					pendingWithSummary++
				}
			}
			if pendingWithSummary == 1 {
				s.db.Model(&model.ReviewRun{}).Where("id = ?", r.ID).
					Updates(map[string]any{"posted_at": now, "review_id": ids[0], "updated_at": now})
				continue
			}
		}
		var reviewID int64
		if len(comments) > 0 {
			// 读 diff 是慢调用：提交前再复核一次 epoch，避免把旧 SHA 的
			// 发现作为新 review 发出去（supersede 不会把已完成的运行改状态）。
			if ok, err := s.ledgerEpochCurrent(ledger, epoch); err != nil {
				return errs.ErrInternal
			} else if !ok {
				return nil
			}
			id, err := client.SubmitReview(ctx, ledger.RepoFullName, ledger.PRNumber,
				forge.ReviewInput{
					Event: "COMMENT", CommitID: ledger.HeadSHA, Comments: comments,
					Body: r.Summary + reviewRunMarker(r.ID),
				})
			if err != nil {
				return errs.New(errs.ErrGitHubAPI.Code, "提交行内 review 失败: "+err.Error())
			}
			reviewID = id
		}
		s.db.Model(&model.ReviewRun{}).Where("id = ?", r.ID).
			Updates(map[string]any{"posted_at": now, "review_id": reviewID, "updated_at": now})
	}
	return nil
}

// reviewRunMarker 行内 review 的运行标记：响应丢失后下一轮按运行 id 对账，
// 避免同 summary 的多个组合互相吞掉。
func reviewRunMarker(runID string) string {
	return "\n\n<!-- fast-ship-review-run:" + runID + " -->"
}

// reviewRunMarkerID 从 review 正文里取运行 id；没有标记返回空串。
func reviewRunMarkerID(body string) string {
	const prefix = "<!-- fast-ship-review-run:"
	start := strings.Index(body, prefix)
	if start < 0 {
		return ""
	}
	rest := body[start+len(prefix):]
	end := strings.Index(rest, " -->")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// parseDiffRightLines 解析 unified diff：返回每个文件在 HEAD 右侧可被行内
// 评论的有效行号集合（hunk 内的 context 与 + 行）。
func parseDiffRightLines(diff string) map[string]map[int]bool {
	valid := map[string]map[int]bool{}
	var curFile string
	var newLine int
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "+++ "):
			curFile = strings.TrimPrefix(strings.TrimSpace(line), "+++ ")
			curFile = strings.TrimPrefix(curFile, "b/")
			if curFile == "/dev/null" {
				curFile = ""
			}
		case strings.HasPrefix(line, "@@ "):
			// @@ -a,b +c,d @@ — 取 +c 为新侧起始行。
			if idx := strings.Index(line, "+"); idx >= 0 {
				rest := line[idx+1:]
				num := rest
				if cut := strings.IndexAny(rest, ", "); cut >= 0 {
					num = rest[:cut]
				}
				newLine, _ = strconv.Atoi(strings.TrimSpace(num))
				newLine-- // hunk 首行自身先预减，循环里 ++ 后即 c
			}
		case curFile != "" && strings.HasPrefix(line, "+"):
			newLine++
			if valid[curFile] == nil {
				valid[curFile] = map[int]bool{}
			}
			valid[curFile][newLine] = true
		case curFile != "" && strings.HasPrefix(line, "-"):
			// 删除行不占新侧行号
		case curFile != "" && strings.HasPrefix(line, " "):
			// context 行才占新侧行号；diff 末尾的空行（结尾 \n 分裂出的
			// 空串）不是右侧有效行，不能计数。
			newLine++
			if valid[curFile] == nil {
				valid[curFile] = map[int]bool{}
			}
			valid[curFile][newLine] = true
		}
	}
	return valid
}

// ------ 视觉衔接 ------

type visualDecision int

const (
	visualNone               visualDecision = iota // 不启动
	visualStart                                    // 建视觉运行
	visualCarryFailure                             // 不新建，沿用旧 failure 到新 head
	visualScreensUnavailable                       // 截图全部下载失败，未启动视觉运行
	visualWait                                     // 代码审查未终态：本轮不做任何视觉产出
	visualCarrySuccess                             // 不新建，沿用旧 success 到新 head
)

// visualDecisionInput decideVisual 的纯输入（便于单测）。
type visualDecisionInput struct {
	// CodeAllTerminal 所有代码运行都已终态（completed/failed/超时/取消）。
	// 未终态时视觉决策整体悬置（visualWait）——代码结论未落定，任何视觉
	// 判断都可能建立在即将被推翻的输入上。
	CodeAllTerminal             bool
	CodeAllTerminalOK           bool // 全部代码运行 completed 且无 P0/P1（INT-204 起 P2 不再阻断视觉衔接）
	HasVisualCombos             bool
	HasScreenshots              bool
	AnyUIChanged                bool
	ScreensChanged              bool // 本次截图指纹 ≠ 总账 fingerprint
	AnyUIChangedSinceLastVisual bool
	PriorVisualFailed           bool // 上一轮视觉含 blocker/worth_fixing
	PriorVisualPassed           bool // 上一轮视觉全部完成且无未处理问题
	// ScreensUnavailable 截图探测「拉不到」（probeUnavailable；全部「不是图」
	// 走 probeNone，在 decideVisualForPR 里改判 HasScreenshots=false）。探测
	// 只在 ScreensChanged || AnyUIChangedSinceLastVisual 成立（本轮真的要开
	// 视觉）时发生，所以它只会把 visualStart 改判成 visualScreensUnavailable，
	// 不是独立短路——截图未变时为假，沿用/带过上一轮结论的路径照常。
	ScreensUnavailable       bool
	ScreensUnavailableReason string
}

// decideVisual 视觉衔接判定（顺序即优先级）：
// 代码审查未全终态 → 等待（不写任何视觉产出）；
// 代码未全净、无视觉组合、无截图（含全部「不是图」）→ 不启动；
// 截图变了或上轮视觉后又有 UI 改动（本轮真的要开视觉）→ 代码没全净/无 UI
// 改动就不开，探测拉不到则报「截图无法下载」（不走沿用旧 failure 的分支
// ——那会拿上一轮不相关的结论解释这次的失败），否则启动；
// 截图未变且上一轮视觉有遗留 → 沿用 failure 到新 head；
// 截图未变且上一轮视觉通过且本轮无事可做 → 沿用 success（截图变了或有新
// UI 改动时绝不沿用通过——那会盖住真正需要复审的信号）。
func decideVisual(in visualDecisionInput) visualDecision {
	if !in.CodeAllTerminal {
		return visualWait
	}
	if !in.HasVisualCombos || !in.HasScreenshots {
		return visualNone
	}
	if in.ScreensChanged || in.AnyUIChangedSinceLastVisual {
		if !in.CodeAllTerminalOK || !in.AnyUIChanged {
			return visualNone
		}
		if in.ScreensUnavailable {
			return visualScreensUnavailable
		}
		return visualStart
	}
	if in.PriorVisualFailed {
		return visualCarryFailure
	}
	if in.PriorVisualPassed {
		return visualCarrySuccess
	}
	return visualNone
}

// visualDecisionOutcome decideVisualForPR 的输出：决策本身 + 沿用分支需要的
// 两个事实（本轮是否仍有截图引用、截图集合是否变化）。
type visualDecisionOutcome struct {
	Decision    visualDecision
	Fingerprint string // 本次截图 URL 集合指纹（ScreensSettled 结清态入账时用）
	// FingerprintToStore 待落账的完整指纹（含内容指纹，c: 前缀形态）。只在
	// 真正得到新内容指纹时非空（开轮/沿用且探测全部成功）——没有新知识就不
	// 覆盖账本，别把已知的内容指纹冲成未知。
	FingerprintToStore       string
	ScreensUnavailableReason string
	HasScreenshots           bool // 规整/准入/探测后仍成立的截图引用
	ScreensChanged           bool
	// ScreensSettled 本截图集合已判定「没有可服务的截图」（描述里没有可准入
	// 引用、或探测全部「不是图」）——指纹入账收敛：同一集合不再重探。
	// 「拉不到」不置位（探测就为重试存在）。
	ScreensSettled bool
	PriorRuns      []model.ReviewRun // 最近一轮视觉运行（沿用场景用）
}

// codeRunsVisualInputs 从代码运行行汇总视觉衔接输入（INT-204 抽出便于单测）：
// 是否全部终态、是否全净（completed 且无 P0/P1——P2 不是阻断问题，不再阻断
// 视觉衔接，否则只有 P2 的 UI PR 会绿灯合入却从未做过视觉审查；prior(open)
// 的遗留阻断同样阻断全净，审查 R6）、是否有 UI 改动与上轮视觉后 UI 改动。
func codeRunsVisualInputs(codeRuns []model.ReviewRun) (allTerminal, allOK, anyUI, anySinceLast bool) {
	allTerminal, allOK = true, true
	for _, r := range codeRuns {
		if !r.Status.Terminal() {
			allTerminal = false
		}
		if r.Status != model.ReviewRunCompleted {
			allOK = false
			continue
		}
		var result api.ReviewCodeResult
		if json.Unmarshal([]byte(r.ResultJSON), &result) != nil {
			allOK = false
			continue
		}
		for _, f := range result.Findings {
			if f.Level == api.P0 || f.Level == api.P1 {
				allOK = false
			}
		}
		// 遗留阻断（审查 R6）：prior(open) 的 P0/P1 与 summarizeCodeRuns
		// 同口径计入全净判定——否则增量轮把未修完的 P1 只标 prior(open)
		// 时，代码状态红、视觉衔接却当全净启动，违背「代码未全净不开视觉」。
		if codeOpenPriorBlocks(result.Prior) > 0 {
			allOK = false
		}
		anyUI = anyUI || result.UiChanged
		anySinceLast = anySinceLast || result.UiChangedSinceLastVisual
	}
	return
}

// decideVisualForPR 组装真实输入并调 decideVisual。
func (s *ReviewService) decideVisualForPR(ctx context.Context, ledger *model.ReviewPullRequest,
	pr *forge.PullRequest, codeRuns []model.ReviewRun, client forge.ReviewClient) (visualDecisionOutcome, error) {
	allTerminal, allOK, anyUI, anySinceLast := codeRunsVisualInputs(codeRuns)
	in := visualDecisionInput{
		CodeAllTerminal:             allTerminal,
		CodeAllTerminalOK:           allOK,
		AnyUIChanged:                anyUI,
		AnyUIChangedSinceLastVisual: anySinceLast,
	}

	// 视觉组合是否配置。
	var settings model.ProjectReviewSettings
	if err := s.db.Where("project_id = ?", ledger.ProjectID).First(&settings).Error; err != nil {
		return visualDecisionOutcome{}, errs.ErrInternal
	}
	visualCombos, err := parseCombinations(settings.VisualCombinationsJSON)
	if err != nil {
		return visualDecisionOutcome{}, errs.ErrInternal
	}
	in.HasVisualCombos = len(visualCombos) > 0

	refs := collectScreenshotURLsAt(pr.Body, s.githubWebHost())
	in.HasScreenshots = len(refs) > 0
	urlFP := screenshotFingerprint(refs)
	// 账本指纹带内容维度（c:<urlFP>:<contentFP>）后，比较分两层：URL 集合
	// 相同直接判未变（不下载、不探测，保留「不每次同步拉图」的便宜路径）；
	// 集合换了才探测，用下载内容的指纹比对——作者重新上传截图、URL 全换但
	// 像素相同不算变化（musiver PR #563 第 4→5 轮的红绿反复正源于此）。
	storedFP := parseScreensFingerprint(ledger.VisualScreensFingerprint)
	sameSet := storedFP.urlFP != "" && storedFP.urlFP == urlFP
	in.ScreensChanged = !sameSet
	screensSettled := !in.HasScreenshots
	// 已结清的「没有可服务截图」集合：同一集合（指纹相同）后续同步事件直接
	// 判无截图、不再重探；集合变化自动恢复探测。
	judgedNone := storedFP.settledNone && !in.ScreensChanged
	if judgedNone {
		in.HasScreenshots = false
		screensSettled = true
	}

	// 截图能否下载只在「本轮真的要开视觉」时才探测（ScreensChanged 或
	// AnyUIChangedSinceLastVisual 成立，决策才可能走到 visualStart）：指纹
	// 未变时不拉图——那走的是沿用/带过上一轮结论的路径，探测失败只会把
	// 上一轮的 failure 带过分支误写成「截图不可用」。探测后按内容指纹收敛
	// ScreensChanged：账本没有内容指纹（旧格式/上次部分失败）或本次只成功
	// 一部分（内容未知）时保守视为变化——视觉轮照常开，ensureAssets 会在
	// 运行时补齐。全部「不是图」（probeNone）把 HasScreenshots 改判为 false，
	// 与「描述里没有截图」同收敛（visualNone，不刷「截图无法下载」）；拉不
	// 到时不建视觉运行（决策改报 visualScreensUnavailable），且指纹不入账
	// ——下次同步事件指纹仍不同，会重新尝试下载。
	newContentFP := ""
	if !judgedNone && in.CodeAllTerminalOK && in.HasVisualCombos && in.AnyUIChanged && in.HasScreenshots &&
		(in.ScreensChanged || in.AnyUIChangedSinceLastVisual) {
		// 探测 + 落账（INT-184）：成功下载的引用当场写资产行，探测字节从落盘
		// 起就有行引用；没有视觉运行时按行保留策略退役，不再依赖目录推断。
		// 探测只读媒体不写平台：用未包守卫的客户端（INT-230 后 bearer 也随
		// 客户端适配器走，守卫包装器不透传 BearerSource 断言）。
		probe := s.probeAndRecordScreenshots(ctx, ledger.IntegrationID, ledger.RepoFullName, ledger.PRNumber, ledger.HeadSHA, client, pr.Body)
		switch probe.result {
		case probeReady:
			newContentFP = probe.contentFP
			// 内容可比对且相同 → 改判未变（URL 全换但像素相同的重传不算变化）；
			// 任一侧内容未知或不同 → 按变化保守处理。
			in.ScreensChanged = storedFP.contentFP == "" || probe.contentFP == "" ||
				probe.contentFP != storedFP.contentFP
		case probeNone:
			in.HasScreenshots = false
			screensSettled = true
		case probeUnavailable:
			in.ScreensUnavailable = true
			in.ScreensUnavailableReason = probe.reason
		}
	}

	// 上一轮（更早 round）视觉运行的结论。历史只看本 (项目, 集成) 账本——
	// 其他项目/其他集成的同仓库残留运行不构成「上一轮」。
	var allPrior []model.ReviewRun
	if err := s.db.Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND kind = ? AND round_number < ?",
		ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, model.ReviewKindVisual, ledger.RoundNumber).
		Order("round_number DESC, created_at ASC").Find(&allPrior).Error; err != nil {
		return visualDecisionOutcome{}, errs.ErrInternal
	}
	lastRound := 0
	var priorRuns []model.ReviewRun
	for _, r := range allPrior {
		if lastRound == 0 {
			lastRound = r.RoundNumber
		}
		if r.RoundNumber != lastRound {
			break // 只看最近一轮
		}
		priorRuns = append(priorRuns, r)
	}
	in.PriorVisualFailed = priorVisualFailure(priorRuns)
	in.PriorVisualPassed = priorVisualPassed(priorRuns)

	decision := decideVisual(in)
	// 待落账指纹：开轮/沿用的三个决策都要让账本描述「最近一次视觉轮的材料」，
	// 否则会与更早轮次的结论错配——例如某轮部分下载成功开轮但内容指纹未知，
	// 账本还留着更早集合的指纹，之后截图换回那个集合时被误判「未变化」，把
	// 本轮（不同截图）的 success 沿用给旧截图。分三档：
	//   - 拿到内容指纹 → c:<urlFP>:<contentFP>（现有行为）；
	//   - 没拿到但 URL 集合变了 → 至少推进 URL 维度（裸 urlFP），旧指纹不再
	//     能命中本轮材料。副作用一并解决：描述里混着「正常图 + 恒失败引用」
	//     时内容指纹永远未知，首轮把 URL 指纹落账后同一集合不再反复重探；
	//   - URL 集合没变 → 不写，沿用账本已有的内容指纹（没有新知识就别把已
	//     知冲成未知）。
	store := ""
	switch decision {
	case visualStart, visualCarryFailure, visualCarrySuccess:
		switch {
		case newContentFP != "":
			store = encodeScreensFingerprint(screensFingerprint{urlFP: urlFP, contentFP: newContentFP})
		case !sameSet:
			store = encodeScreensFingerprint(screensFingerprint{urlFP: urlFP})
		}
	}
	return visualDecisionOutcome{
		Decision:                 decision,
		Fingerprint:              urlFP,
		FingerprintToStore:       store,
		ScreensUnavailableReason: in.ScreensUnavailableReason,
		HasScreenshots:           in.HasScreenshots,
		ScreensChanged:           in.ScreensChanged,
		ScreensSettled:           screensSettled,
		PriorRuns:                priorRuns,
	}, nil
}

// priorVisualPassed 上一轮视觉运行是否全部成功完成且无 blocker/worth_fixing
// ——只有这种结果才能沿用到新 head；失败/超时/取消的轮次不能当通过。
func priorVisualPassed(runs []model.ReviewRun) bool {
	for i := range runs {
		if runs[i].Status != model.ReviewRunCompleted {
			return false
		}
		if visualResultHasFailure(runs[i].ResultJSON) {
			return false
		}
	}
	return len(runs) > 0
}

// priorVisualFailure 上一轮视觉运行是否含 blocker/worth_fixing。
func priorVisualFailure(runs []model.ReviewRun) bool {
	for i := range runs {
		if runs[i].Status == model.ReviewRunCompleted && visualResultHasFailure(runs[i].ResultJSON) {
			return true
		}
	}
	return false
}

// priorOpenBlocks prior 里 status=open 的条目是否阻塞合并：minor（以及从代码
// 审查分级误带过来的 P2/Note）不阻塞；nil 与未知级别按阻塞兜底——显式标了
// 「仍未解决」就不该让结论变绿。nil/未知兜底是对旧数据的防御（历史轮次模型
// 漏写 level 或写错分级时仍按阻塞计，不放过遗留项），新提交由
// validateVisualResult 拦掉 open 缺 level / 非法 level，兜底只服务存量数据。
func priorOpenBlocks(level *string) bool {
	if level == nil {
		return true
	}
	switch *level {
	case string(api.Minor), string(api.P2), string(api.Note):
		return false
	}
	return true
}

// visualFailureCount 单个视觉结论的失败计数（findings 的
// blocker/worth_fixing + prior 里 status=open 且按 priorOpenBlocks 阻塞的条目
// ——提示词契约让未解决项只标 prior(open)，未解决与否的真相就在这一段；兼容
// 旧轮次「重写进 findings」的结论，两条路径都计）。跨运行聚合不走它：多组合
// 各自标 open 的同一历史遗留会被逐运行重复计数，聚合用 visualFailureTotals
// （INT-207）；它现在只服务 visualResultHasFailure 这类单结论布尔判定。
func visualFailureCount(result *api.ReviewVisualResult) int {
	if result == nil {
		return 0
	}
	n := 0
	for _, f := range result.Findings {
		if f.Severity == api.Blocker || f.Severity == api.WorthFixing {
			n++
		}
	}
	for _, p := range result.Prior {
		if p.Status != api.ReviewPriorDecisionStatusOpen {
			continue
		}
		if priorOpenBlocks(p.Level) {
			n++
		}
	}
	return n
}

// visualFailureTotals 视觉段跨运行的失败计数聚合（INT-207）：findings 的
// blocker/worth_fixing 逐运行求和（各组合本轮新发现本就互不相同），prior(open)
// 阻塞遗留按 codePriorDedupeKey（级别+定位+正文；视觉遗留通常无定位，退化为
// 级别+正文）跨运行去重——同一历史遗留被每个视觉组合各自标 open 时只算一条，
// 与代码侧 codeOpenPriorBlocksAcrossRuns、Web 活动计数同一把尺。
// result_json 不可解析的运行照旧跳过。
func visualFailureTotals(runs []model.ReviewRun) int {
	n := 0
	seenPrior := map[string]bool{}
	for i := range runs {
		var result api.ReviewVisualResult
		if json.Unmarshal([]byte(runs[i].ResultJSON), &result) != nil {
			continue
		}
		for _, f := range result.Findings {
			if f.Severity == api.Blocker || f.Severity == api.WorthFixing {
				n++
			}
		}
		for _, p := range result.Prior {
			if p.Status != api.ReviewPriorDecisionStatusOpen || !priorOpenBlocks(p.Level) {
				continue
			}
			key := codePriorDedupeKey(p)
			if seenPrior[key] {
				continue
			}
			seenPrior[key] = true
			n++
		}
	}
	return n
}

// visualResultHasFailure 视觉结论是否含未处理问题（findings 与 prior(open)
// 合并口径，见 visualFailureCount）。
func visualResultHasFailure(raw string) bool {
	var result api.ReviewVisualResult
	if json.Unmarshal([]byte(raw), &result) != nil {
		return false
	}
	return visualFailureCount(&result) > 0
}

// visualCarryDescription 沿用旧视觉 failure 时的 status 描述。只聚合最近
// 一轮（priorRuns 按 round DESC 排序，取首个同轮前缀），计数走
// visualFailureTotals：同一遗留被多个视觉组合各自标 open 时只算一条（INT-207）。
func visualCarryDescription(priorRuns []model.ReviewRun) string {
	if len(priorRuns) == 0 {
		return "截图复核意见尚未处理"
	}
	lastRound := priorRuns
	for i, r := range priorRuns {
		if r.RoundNumber != priorRuns[0].RoundNumber {
			lastRound = priorRuns[:i]
			break
		}
	}
	n := visualFailureTotals(lastRound)
	if n == 0 {
		return "截图复核意见尚未处理"
	}
	return fmt.Sprintf("截图复核意见尚未处理（上轮 %d 条）", n)
}

// createVisualRuns 为当前 round 建视觉运行（每组合一行，queued 等提升）。
// fingerprintToStore 是本轮待落账的截图指纹（decideVisualForPR 算出），与
// 运行在同一事务写入——若靠运行建好之后的 GitHub pending 写成功才落账，那
// 一步失败（5xx/网络）时账本会停留在更早轮的指纹上，而重试因该 head/round
// 已有视觉运行直接走汇总分支、不再补指纹，之后换回旧 URL 集合的 head 会被
// 误判「截图未变化」。事务内先复核快照：同步期间总账被推进（新 webhook、
// 手动重跑）或该 head 的代码运行被取消时，建出来的是陈旧视觉运行——
// aborted=true 让调用方放弃本轮同步（新 sync_pending 会重试），指纹也不写
// （新快照会用它自己的材料重新决策）。
func (s *ReviewService) createVisualRuns(ledger *model.ReviewPullRequest,
	pr *forge.PullRequest, codeRuns []model.ReviewRun, now time.Time,
	fingerprintToStore string) ([]model.ReviewRun, bool, error) {
	var settings model.ProjectReviewSettings
	if err := s.db.Where("project_id = ?", ledger.ProjectID).First(&settings).Error; err != nil {
		return nil, false, errs.ErrInternal
	}
	combos, err := parseCombinations(settings.VisualCombinationsJSON)
	if err != nil {
		return nil, false, errs.ErrInternal
	}
	var runs []model.ReviewRun
	aborted := false
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var cur model.ReviewPullRequest
		if err := tx.Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ?",
			ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID).
			First(&cur).Error; err != nil {
			return err
		}
		if cur.HeadSHA != ledger.HeadSHA || cur.RoundNumber != ledger.RoundNumber ||
			cur.SyncEpoch != ledger.SyncEpoch {
			aborted = true
			return nil
		}
		var cancelled int64
		if err := tx.Model(&model.ReviewRun{}).
			Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ? AND head_sha = ? AND kind = ? AND status = ?",
				ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID, ledger.HeadSHA,
				model.ReviewKindCode, model.ReviewRunCancelled).
			Count(&cancelled).Error; err != nil {
			return err
		}
		if cancelled > 0 {
			aborted = true
			return nil
		}
		for i := range combos {
			c := &combos[i]
			t3ProjectID := ""
			if c.T3ProjectId != nil {
				t3ProjectID = *c.T3ProjectId
			}
			run := &model.ReviewRun{
				ID:               uuid.NewString(),
				UserID:           ledger.UserID,
				ProjectID:        ledger.ProjectID,
				Kind:             model.ReviewKindVisual,
				RepoFullName:     ledger.RepoFullName,
				PRNumber:         ledger.PRNumber,
				HeadSHA:          ledger.HeadSHA,
				RoundNumber:      ledger.RoundNumber,
				InstallationID:   ledger.InstallationID,
				IntegrationID:    ledger.IntegrationID,
				TriggerAction:    "visual",
				PRTitle:          pr.Title,
				PRURL:            pr.HTMLURL,
				BaseRef:          pr.BaseRef,
				HeadRef:          pr.HeadRef,
				EnvironmentID:    c.EnvironmentId,
				T3ProjectID:      t3ProjectID,
				InstanceID:       c.InstanceId,
				Model:            c.Model,
				ModelOptionsJSON: canonicalOptionsJSON(c.Options),
				ThreadID:         uuid.NewString(),
				LaunchCommandID:  uuid.NewString(),
				InitialMessageID: uuid.NewString(),
				Status:           model.ReviewRunQueued,
				DeadlineAt:       now,
				WorktreeState:    model.ReviewWorktreeNone,
				CreatedAt:        now,
				UpdatedAt:        now,
			}
			res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(run)
			if res.Error != nil {
				return res.Error
			}
			runs = append(runs, *run)
		}
		// 指纹在确认真的建出运行之后才落账（同一事务）：决策时读到的组合可能在
		// 探测期间被用户清空（启用状态下允许 0 个视觉组合，保存设置不推进账本
		// epoch），此时只写指纹会让账本指向一次从未发生的审查——之后用同一批
		// 截图的新 head 会因指纹相同被判「未变化」，把更早一轮的通过沿用过去。
		if len(runs) > 0 && fingerprintToStore != "" {
			if err := tx.Model(&model.ReviewPullRequest{}).
				Where("project_id = ? AND repo_full_name = ? AND pr_number = ? AND integration_id = ?",
					ledger.ProjectID, ledger.RepoFullName, ledger.PRNumber, ledger.IntegrationID).
				Update("visual_screens_fingerprint", fingerprintToStore).Error; err != nil {
				return err
			}
		}
		return s.promoteQueuedRunsTx(tx, ledger.UserID, now)
	})
	if err != nil {
		return nil, false, errs.ErrInternal
	}
	return runs, aborted, nil
}

// 截图指纹的两个维度与历史形态。账本 visual_screens_fingerprint 列的取值：
//   - c:<urlFP>:<contentFP>  URL 集合指纹 + 内容指纹（contentFP 可为空串，
//     表示只知道 URL 集合）
//   - u:<urlFP>              已结清「没有可服务截图」的集合（现行前缀）
//   - none:<urlFP>           同上的旧版前缀（只兼容解析，不再新写）
//   - <urlFP>                最早的纯 URL 指纹（无前缀，按只有 urlFP 兼容）
const (
	settledNonePrefix        = "none:" // 旧版结清前缀
	settledNonePrefixV2      = "u:"    // 现行结清前缀
	contentFingerprintPrefix = "c:"    // URL+内容指纹前缀
)

// screensFingerprint 账本指纹的解析结果。
type screensFingerprint struct {
	urlFP       string // URL 集合指纹；空串=账本还没有可用指纹
	contentFP   string // 内容指纹；空串=未知（旧格式、或上次只成功下载了一部分）
	settledNone bool   // 已结清「没有可服务截图」
}

// parseScreensFingerprint 解析账本里的截图指纹，兼容上述全部历史形态。前缀
// 都带冒号（urlFP/contentFP 是 hex，不含冒号），不会误咬裸指纹。
func parseScreensFingerprint(stored string) screensFingerprint {
	switch {
	case strings.HasPrefix(stored, settledNonePrefixV2):
		return screensFingerprint{urlFP: strings.TrimPrefix(stored, settledNonePrefixV2), settledNone: true}
	case strings.HasPrefix(stored, settledNonePrefix):
		return screensFingerprint{urlFP: strings.TrimPrefix(stored, settledNonePrefix), settledNone: true}
	case strings.HasPrefix(stored, contentFingerprintPrefix):
		urlFP, contentFP, _ := strings.Cut(strings.TrimPrefix(stored, contentFingerprintPrefix), ":")
		return screensFingerprint{urlFP: urlFP, contentFP: contentFP}
	}
	return screensFingerprint{urlFP: stored}
}

// encodeScreensFingerprint 编码回账本存储形态：内容未知时退回裸 urlFP（与最
// 早格式兼容），已知时带 c: 前缀；结清态一律用 u: 前缀。
func encodeScreensFingerprint(fp screensFingerprint) string {
	if fp.settledNone {
		return settledNonePrefixV2 + fp.urlFP
	}
	if fp.contentFP != "" {
		return contentFingerprintPrefix + fp.urlFP + ":" + fp.contentFP
	}
	return fp.urlFP
}

// screenshotFingerprint 排序后 URL 列表的 SHA-256 前 16 位（hex）。
func screenshotFingerprint(refs []screenshotRef) string {
	urls := make([]string, 0, len(refs))
	for _, r := range refs {
		urls = append(urls, r.URL)
	}
	sort.Strings(urls)
	sum := sha256.Sum256([]byte(strings.Join(urls, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

// screenshotContentFingerprintFromHashes 由各文件哈希合成内容指纹：哈希排序
// 后 join 再整体 SHA-256，取前 16 位。排序保证与引用顺序无关——同一批图无论
// 以什么顺序出现在描述里，都判「未变化」。哈希由探测在下载当场逐张算好传入
// （hashFileSHA256 流式读取），这里不再按路径读盘。
func screenshotContentFingerprintFromHashes(hashes []string) string {
	sorted := append([]string(nil), hashes...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}
