package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	ghclient "github.com/godbobo/fast_ship/server/internal/pkg/github"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"
	"gorm.io/gorm"
)

// 全局批量关闭（INT-246）：JWT 用户跨项目按条指定 issue_id 与关闭原因，供
// 前端「粘贴清单→预览→提交」使用。dry_run 预览与提交共用同一逐条校验函数，
// 保证结论一致。沿用旧项目级批量关闭的预算与失败文案体系（INT-174/INT-185/
// INT-191/INT-198）：30s 关闭阶段预算、并发度 4、单 PATCH 15s 上限、熔断
// 类别与逐字固定文案；熔断改按项目分组生效，不跨项目连坐。

// 逐条结论状态，对应 api.IssueBatchCloseResultItemStatus 的取值域。
const (
	batchCloseStatusReady   = api.IssueBatchCloseResultItemStatusReady
	batchCloseStatusInvalid = api.IssueBatchCloseResultItemStatusInvalid
	batchCloseStatusClosed  = api.IssueBatchCloseResultItemStatusClosed
	batchCloseStatusFailed  = api.IssueBatchCloseResultItemStatusFailed
)

// errBatchCloseInvalidTarget：issue 不存在、项目不存在或无权访问的统一文案
// ——不区分「不存在」与「无权限」以免被用来枚举，也不让整批 4xx。
var errBatchCloseInvalidTarget = errors.New("该问题不存在或无权访问")

// errBatchCloseNotOpen：目标已不是 open（已关闭等），本次无可关闭内容。
var errBatchCloseNotOpen = errors.New("该问题当前不是 open 状态")

// batchCloseWork 批量关闭的单条工作项：校验与提交共用，status 随阶段推进；
// issue/project 为校验通过的行集（查无目标或无权访问时为 nil，结论只回
// issue_id 与统一文案）。
type batchCloseWork struct {
	issueID     string
	stateReason string
	status      api.IssueBatchCloseResultItemStatus
	errText     string
	issue       *model.Issue
	project     *model.Project
}

// BatchCloseIssues 全局批量关闭（INT-246）：items 按 issue_id 去重（同一 id
// 以最后一行为准，顺序与请求一致），去重后超过 batchCloseDoneMaxIssues 返回
// 41201 且一条不关；空 items 或任一 state_reason 非法返回 400。校验读库随
// 请求 ctx 取消（INT-187），关闭阶段沿用 30s 整批预算（INT-185）。
func (s *IssueService) BatchCloseIssues(ctx context.Context, userID string, items []IssueBatchCloseItemInput, dryRun bool) (*IssueBatchCloseResult, error) {
	start := time.Now()
	if len(items) == 0 {
		return nil, errs.ErrInvalidParams
	}
	// state_reason 按原始请求全量校验（任一非法整批 400），再去重——被去重
	// 丢弃的行同样不能带非法值混进来。issue_id 统一去首尾空白并转小写：UUID
	// 大小写不敏感，数据库按 BINARY 比较，直接调 API 的调用方传大写不会查不到，
	// 同一 id 也不会因大小写被当成两条（与前端解析口径一致，INT-246）。
	normalized := make([]string, len(items))
	for i, item := range items {
		normalized[i] = strings.ToLower(strings.TrimSpace(item.IssueId))
		if normalized[i] == "" {
			return nil, errs.ErrInvalidParams
		}
		switch item.StateReason {
		case api.IssueBatchCloseItemStateReasonCompleted, api.IssueBatchCloseItemStateReasonNotPlanned:
		default:
			return nil, errs.ErrInvalidParams
		}
	}

	type dedupItem struct {
		issueID     string
		stateReason string
	}
	seen := make(map[string]int, len(items))
	deduped := make([]dedupItem, 0, len(items))
	for i, item := range items {
		if idx, ok := seen[normalized[i]]; ok {
			// 同一 id 出现多次以最后一行为准；位置保持首次出现序（INT-246）。
			deduped[idx].stateReason = string(item.StateReason)
			continue
		}
		seen[normalized[i]] = len(deduped)
		deduped = append(deduped, dedupItem{issueID: normalized[i], stateReason: string(item.StateReason)})
	}
	if len(deduped) > batchCloseDoneMaxIssues {
		return nil, errs.ErrBatchCloseTooMany
	}

	if ctx == nil {
		ctx = context.Background()
	}
	// 请求已取消时不再逐条校验，整批按读取超时归类（INT-187 口径）。
	if err := ctx.Err(); err != nil {
		return nil, s.loadStoreErr("batch_close_validate", err)
	}
	resolved := s.withRepos(ctx)

	works := make([]*batchCloseWork, len(deduped))
	known := make([]model.Issue, 0, len(deduped))
	validator := &batchCloseValidator{resolved: resolved, userID: userID, githubGate: make(map[string]string)}
	for i, item := range deduped {
		w := &batchCloseWork{
			issueID:     item.issueID,
			stateReason: item.stateReason,
			status:      batchCloseStatusInvalid,
		}
		issue, project, invalidMsg := validator.validate(s, w.issueID)
		if invalidMsg != "" {
			w.errText = invalidMsg
			w.issue, w.project = issue, project
		} else {
			w.issue, w.project, w.status = issue, project, batchCloseStatusReady
			known = append(known, *issue)
		}
		works[i] = w
	}

	// workflow_status 仅展示用：一次 IN 查询带出，失败降级为空，不影响关闭结论。
	metaByIssueID, err := resolved.internalMetaByIssueIDs(known)
	if err != nil {
		s.logger.Warn("batch close: load internal meta failed", zap.Error(err))
		metaByIssueID = nil
	}

	if !dryRun {
		closeCtx, cancel := context.WithTimeout(ctx, batchCloseDoneTimeout)
		defer cancel()
		var internalWorks []*batchCloseWork
		githubByProject := make(map[string][]*batchCloseWork)
		var githubOrder []*model.Project
		for _, w := range works {
			if w.status != batchCloseStatusReady {
				continue
			}
			if w.issue.Source == model.IssueSourceInternal {
				internalWorks = append(internalWorks, w)
				continue
			}
			if _, ok := githubByProject[w.project.ID]; !ok {
				githubOrder = append(githubOrder, w.project)
			}
			githubByProject[w.project.ID] = append(githubByProject[w.project.ID], w)
		}
		s.closeInternalIssues(closeCtx, internalWorks)
		// GitHub 来源按项目并发派发（INT-246）：每个项目组有独立的 trip/probe/client
		// 与组内并发度，共享同一份 30s 关闭预算。串行跑的话，前一组在预算尾部熔断就
		// 会让后一组连一条 PATCH 都发不出去，等于跨项目连坐；并发跑时后一组立刻拿到
		// 自己的派发机会。组内 4 条 × 项目数会放大同时在途的 PATCH，所以再经 globalSem
		// 把整批在途请求压到 batchCloseGitHubGlobalConcurrency 以内。
		if len(githubOrder) > 0 {
			globalSem := semaphore.NewWeighted(batchCloseGitHubGlobalConcurrency)
			var wg sync.WaitGroup
			for _, project := range githubOrder {
				wg.Add(1)
				go func(project *model.Project) {
					defer wg.Done()
					s.closeGitHubProjectIssues(closeCtx, globalSem, project, githubByProject[project.ID])
				}(project)
			}
			wg.Wait()
		}
	}

	resp := buildBatchCloseResult(works, metaByIssueID)
	resp.ElapsedMs = time.Since(start).Milliseconds()
	s.logger.With(zap.String("user_id", userID)).Info("batch close issues",
		zap.Bool("dry_run", dryRun),
		zap.Int("total", resp.Total),
		zap.Int("ready", resp.Ready),
		zap.Int("closed", resp.Closed),
		zap.Int("invalid", resp.Invalid),
		zap.Int("failed", resp.Failed),
		zap.Int64("elapsed_ms", resp.ElapsedMs),
	)
	return resp, nil
}

// batchCloseValidator 逐条校验的上下文：请求 ctx 绑定的仓库视图、当前用户，
// 以及按项目缓存的 GitHub 前置结论（同一项目只解密一次凭证）。
type batchCloseValidator struct {
	resolved   *IssueService
	userID     string
	githubGate map[string]string // projectID -> 不可关闭文案；空串表示凭证与仓库都可用
}

// validate 逐条校验（dry_run 预览与提交共用同一函数，保证预览结论与提交一致，
// INT-246）：issue/项目不存在或无权访问统一 invalid 文案（不泄露存在性）；只读
// 来源（既非 internal 也非 github）、已非 open，以及 GitHub 来源在本地就能判定的
// 关闭前置条件（缺镜像 meta、项目未配仓库或公开仓库 Token）同样逐条 invalid——
// 这些不依赖并发改写或远端状态，预览里显示 ready 却提交必失败会违背「预览与提交
// 结论一致」。远端限流/认证等执行期失败仍归 failed。读库走请求 ctx 视图（INT-187）。
func (v *batchCloseValidator) validate(s *IssueService, issueID string) (*model.Issue, *model.Project, string) {
	issue, err := v.resolved.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, errBatchCloseInvalidTarget.Error()
		}
		return nil, nil, s.loadStoreErr("batch_close_issue_find", err).Error()
	}
	project, err := v.resolved.projectRepo.FindByID(issue.ProjectID, v.userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, errBatchCloseInvalidTarget.Error()
		}
		return nil, nil, s.loadStoreErr("batch_close_project_find", err).Error()
	}
	switch issue.Source {
	case model.IssueSourceInternal:
	case model.IssueSourceGitHub:
		if issue.GitHubMeta == nil {
			return issue, project, errs.ErrIssueReadOnly.Message
		}
		if msg := v.githubPrecondition(s, project); msg != "" {
			return issue, project, msg
		}
	default:
		return issue, project, errs.ErrIssueReadOnly.Message
	}
	if issue.State != model.IssueStateOpen {
		return issue, project, errBatchCloseNotOpen.Error()
	}
	return issue, project, ""
}

// githubPrecondition 返回该项目 GitHub 来源条目「本地就能判定不可关闭」的文案；
// 空串表示可用。凭证解密开销按项目缓存，不随条目数放大。
func (v *batchCloseValidator) githubPrecondition(s *IssueService, project *model.Project) string {
	if msg, ok := v.githubGate[project.ID]; ok {
		return msg
	}
	msg := ""
	if _, appErr := s.credentials.requiredGitHubToken(project); appErr != nil {
		msg = appErr.Message
	}
	v.githubGate[project.ID] = msg
	return msg
}

// buildBatchCloseResult 按请求顺序（去重后）拼装逐条结果与计数。
func buildBatchCloseResult(works []*batchCloseWork, metaByIssueID map[string]*model.IssueInternalMeta) *IssueBatchCloseResult {
	resp := &IssueBatchCloseResult{
		Items: make([]IssueBatchCloseResultItem, 0, len(works)),
		Total: len(works),
	}
	for _, w := range works {
		switch w.status {
		case batchCloseStatusReady:
			resp.Ready++
		case batchCloseStatusClosed:
			resp.Closed++
		case batchCloseStatusInvalid:
			resp.Invalid++
		case batchCloseStatusFailed:
			resp.Failed++
		}
		item := IssueBatchCloseResultItem{
			IssueId:     w.issueID,
			StateReason: api.IssueBatchCloseResultItemStateReason(w.stateReason),
			Status:      w.status,
		}
		if w.issue != nil {
			item.ProjectId = api.Ptr(w.issue.ProjectID)
			item.Reference = api.Ptr(buildIssueReference(*w.issue))
			item.Title = api.Ptr(w.issue.Title)
			source := api.IssueSource(w.issue.Source)
			item.Source = &source
			if meta := metaByIssueID[w.issue.ID]; meta != nil {
				item.WorkflowStatus = api.Ptr(string(meta.WorkflowStatus))
			}
		}
		if w.project != nil {
			item.ProjectName = api.Ptr(w.project.Name)
		}
		if w.errText != "" {
			item.Error = api.Ptr(w.errText)
		}
		resp.Items = append(resp.Items, item)
	}
	return resp
}

func failBatchCloseWorks(works []*batchCloseWork, msg string) {
	for _, w := range works {
		w.status = batchCloseStatusFailed
		w.errText = msg
	}
}

type githubCloseNetResult struct {
	work    *batchCloseWork
	updated *ghclient.Issue
	err     error
}

// batchCloseGitHubAbortReason：整批性失败类别，命中任一类即熔断，剩余项不再
// 派发。限流（INT-185）之外，INT-191 把认证失败（401）与无权限/访问受限
// （非限流 403）纳入——凭证失效或访问被拒时继续逐条 PATCH 只会得到同因重复
// 失败，最多白打 batchCloseDoneMaxIssues 条。INT-198 把仓库级 404/410（token
// 失去可见性、issues 被禁用）也纳入（abortRepoUnavailable）：两者的单条成因
// 状态码重叠（Issue 已转移/删除，GitHub 对已删除的 Issue 同样返回 410），
// 由 batchCloseRepoProbe 探测定案，真单条仍逐条回报（INT-191 验收口径保持）。
// 限流 403 与非限流 403 的区分沿用 ghclient.IsRateLimitError 现有口径。
// INT-246 起熔断按项目分组生效：每组独立 trip/probe，A 组熔断不影响 B 组。
type batchCloseGitHubAbortReason int32

const (
	// abortNone：未熔断。
	abortNone batchCloseGitHubAbortReason = iota
	abortRateLimit
	abortAuth
	abortForbidden
	// abortRepoUnavailable：仓库不可见（token 未授权/仓库改名或删除）或已禁用
	// Issue——整仓级、对全部条目同因复现（INT-198）。404/410 经仓库探测定案后
	// 触发：已删除的 Issue 也返回 410（单条成因），探测证实仓库不可见或禁用
	// Issue 才熔断（见 resolveGitHubClose404Gone）。
	abortRepoUnavailable
)

// itemText：熔断触发项自身的失败文案。逐字固定、不含 URL/Issue 号，前端按
// 文案分组去重才有效（INT-185 R3/R4）。
func (r batchCloseGitHubAbortReason) itemText() string {
	switch r {
	case abortAuth:
		return "更新 GitHub Issue 失败：GitHub 认证失败，请检查凭证"
	case abortRepoUnavailable:
		// 文案固定指向 token 授权与仓库可见性（INT-198）：仓库级 404 的常见
		// 成因是细粒度 token 未授权或仓库改名/删除，410 则是 issues 被禁用。
		return "仓库不可见或已禁用 Issue，请检查 token 授权与仓库可见性"
	case abortForbidden:
		// 403 成因不止仓库权限（企业策略、平台限制、反代/WAF 也返回 403），
		// 文案不写死「无权限」，避免把用户钉死在授权检查上；真实成因看服务端
		// warn 日志（issue_id + 底层 err，INT-191 R1 bot）。
		return "更新 GitHub Issue 失败：GitHub 仓库无权限或访问受限，请检查授权"
	default:
		return batchCloseGitHubRateLimitText
	}
}

// remainingText：熔断后未派发项的失败文案，与触发项文案区分——这些项根本
// 没发过请求，不能写成「结果未确认」。
func (r batchCloseGitHubAbortReason) remainingText() string {
	switch r {
	case abortAuth:
		return "GitHub 认证失败，未尝试关闭"
	case abortRepoUnavailable:
		return "仓库不可见或已禁用 Issue，未尝试关闭"
	case abortForbidden:
		return "GitHub 仓库无权限或访问受限，未尝试关闭"
	default:
		return batchCloseGitHubRateLimitRemainingText
	}
}

// closeOneGitHubIssue 执行单个 GitHub Issue 的关闭：PATCH 开始前先判定整批
// 取消（Acquire 成功不代表 worker 已调度，已取消的批次不得再发新请求），之后
// 经 WithoutCancel + 独立超时与整批取消解耦；结果只经 results 返回，由调用方
// 统一落库与计数。命中整批性失败（限流/认证/权限、仓库不可见/禁用 Issue）时
// 调用 onAbort（可为 nil）上报类别，由调用方熔断剩余派发——这类失败继续派发
// 只会得到同因重复失败；404/410 经仓库探测定案（INT-198）：整仓级熔断，真
// 单条不熔断逐条回报（INT-191）；其余单条错误不熔断，逐条回报。
func closeOneGitHubIssue(batchCtx context.Context, client ghclient.Client, probe *batchCloseRepoProbe, work *batchCloseWork, updateReq ghclient.UpdateIssueRequest, results chan<- githubCloseNetResult, onAbort func(batchCloseGitHubAbortReason), trip *atomic.Int32, guard func(ctx context.Context, id string) (bool, error), warn func(string, ...zap.Field)) {
	issue := work.issue
	if issue == nil || issue.GitHubMeta == nil {
		results <- githubCloseNetResult{work: work, err: errs.ErrIssueReadOnly}
		return
	}
	if err := batchCtx.Err(); err != nil {
		// 归因当场定死（INT-185 R5）：错误产生于派发阶段，按当时的熔断状态
		// 归类；drain 阶段不再重读全局标志，避免时序改写失败原因。
		results <- githubCloseNetResult{work: work, err: batchCloseCancelErr(err, trip)}
		return
	}
	// 行级守卫（INT-185 R7）：发 PATCH 前按 id 复核本地行仍为 open——批量
	// 窗口内被并发方改出 open 的行不发 PATCH、按「已跳过关闭」回报（INT-246
	// 起不再要求 done）；内部来源在事务 WHERE 里钉住同条件，GitHub 来源没有
	// 事务可依托，只能靠这里。
	if guard != nil {
		ok, gerr := guard(batchCtx, issue.ID)
		if gerr != nil {
			// 守卫带 batchCtx：批次被取消/熔断/超时时守卫本身也返回 ctx err，
			// 要按「未开始/限流」当场归因，不能误报为「复核失败」内部故障
			// （INT-185 R9）。驱动/连接池也可能把取消包装成非 ctx 错误，因此
			// 除 ctx err 判定外再回读批次状态：批次已死（ctx done 或已熔断）
			// 一律按取消归因，仅批次仍存活才报内部复核失败（INT-185 R11）。
			if errors.Is(gerr, context.Canceled) || errors.Is(gerr, context.DeadlineExceeded) ||
				batchCtx.Err() != nil || (trip != nil && trip.Load() != int32(abortNone)) {
				// gerr 是 ctx err 时透传；批次 ctx 仍活但已熔断（限流/认证/权限）、
				// 守卫返回非 ctx 包装错误时用 gerr 兜底，保证 err 非 nil。
				src := gerr
				if !errors.Is(gerr, context.Canceled) && !errors.Is(gerr, context.DeadlineExceeded) {
					src = batchCtx.Err()
					if src == nil {
						src = context.Canceled
					}
				}
				results <- githubCloseNetResult{work: work, err: batchCloseCancelErr(src, trip)}
				return
			}
			// 守卫非 ctx 错误（SQLITE_BUSY、连接池/驱动故障）：底层 gerr 先记
			// warn 再返回静态文案——数据库抖动整批变「复核失败」时线上要有
			// 证据定位，与 PATCH/落地失败的日志口径一致（INT-185 R15）。
			if warn != nil {
				warn("batch close github issue: guard failed",
					zap.String("issue_id", issue.ID), zap.Error(gerr))
			}
			results <- githubCloseNetResult{work: work, err: errs.New(errs.ErrInternal.Code, "复核本地状态失败，未关闭该项")}
			return
		}
		if !ok {
			results <- githubCloseNetResult{work: work, err: errBatchCloseSkippedNotOpen}
			return
		}
		// 守卫过后、发 PATCH 前再复核批次状态（INT-185 R8）：守卫本身可能
		// 在连接池里排了一阵，期间批次已被取消/超时的不再开始新 PATCH，
		// 按「未开始」计数。
		if err := batchCtx.Err(); err != nil {
			results <- githubCloseNetResult{work: work, err: batchCloseCancelErr(err, trip)}
			return
		}
	}
	patchCtx, cancel := context.WithTimeout(context.WithoutCancel(batchCtx), batchCloseGitHubPatchTimeout)
	defer cancel()
	updated, err := client.UpdateIssue(patchCtx, issue.GitHubMeta.Number, updateReq)
	if err != nil {
		if warn != nil {
			warn("batch close github issue: PATCH failed",
				zap.String("issue_id", issue.ID), zap.Int("number", issue.GitHubMeta.Number), zap.Error(err))
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// PATCH 自身超时/取消：远端可能已生效，结果未确认，与
			// 「未开始」的取消区分开。
			err = &batchClosePatchUnconfirmedError{err: err}
		} else if reason, fatal := githubBatchCloseAbort(err); fatal {
			// 整批性失败（限流/认证/权限，INT-191）：触发项按类别文案回报并上报
			// 熔断；其余错误走 resolveGitHubClose404Gone 与 classifyGitHubCloseError。
			err = errs.New(errs.ErrGitHubAPI.Code, reason.itemText())
			if onAbort != nil {
				onAbort(reason)
			}
		} else if status, ok := ghclient.ErrorStatus(err); ok && (status == http.StatusNotFound || status == http.StatusGone) {
			// 404/410 的仓库级成因与单条成因状态码重叠（INT-191 留下的两义性），
			// 定案与文案在 resolveGitHubClose404Gone（INT-198）。
			err = resolveGitHubClose404Gone(batchCtx, client, probe, err, onAbort, warn)
		} else {
			err = classifyGitHubCloseError(err)
		}
		results <- githubCloseNetResult{work: work, err: err}
		return
	}
	results <- githubCloseNetResult{work: work, updated: updated}
}

// classifyGitHubCloseError 把剩余的 GitHub 错误收敛成少量固定类别（INT-185
// R3 方向审计）：5xx 与传输层错误在 PATCH 已发出的前提下结果未知，按「结果
// 未确认」处理，宁可多提示刷新确认；其余 ErrorResponse 规范化为「<状态码>
// <Message>」——底层 SDK 的 Error() 带 METHOD 和完整 URL（含 Issue 号），
// 逐条不同会让前端分组去重失效，同一类错误必须逐字相同。
func classifyGitHubCloseError(err error) error {
	if status, msg, ok := ghclient.ErrorStatusMessage(err); ok {
		if status >= http.StatusInternalServerError {
			return &batchClosePatchUnconfirmedError{err: err}
		}
		msg = strings.TrimSpace(msg)
		if msg == "" {
			return errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("更新 GitHub Issue 失败：%d", status))
		}
		return errs.New(errs.ErrGitHubAPI.Code, fmt.Sprintf("更新 GitHub Issue 失败：%d %s", status, msg))
	}
	// 非 ErrorResponse 的传输错误（*url.Error 等）：请求状态未知。
	return &batchClosePatchUnconfirmedError{err: err}
}

// batchCloseGitHubIssueNotFoundText：仓库可见且开启 Issue 时的 404 单条文案
// （INT-198）——Issue 已转移或删除，与整仓级成因区分开，避免歧义文案。
const batchCloseGitHubIssueNotFoundText = "GitHub 上找不到该 Issue（可能已转移或删除）"

// batchCloseRepoProbeOutcome：仓库探测的结论（INT-198）。
type batchCloseRepoProbeOutcome int

const (
	// repoProbeInconclusive：探测失败（超时、5xx、ctx 取消、其他 4xx）——
	// 无法定因，退回 INT-191 现状逐条回报，不熔断。
	repoProbeInconclusive batchCloseRepoProbeOutcome = iota
	// repoProbeRepoGone：仓库 404（token 不可见/仓库已删或改名）或可见但
	// has_issues=false（issues 被禁用）——整仓级，熔断。
	repoProbeRepoGone
	// repoProbeIssueVisible：仓库可见且开启 Issue——404/410 是单条成因
	// （已转移/删除，GitHub 对已删除的 Issue 同样返回 410），逐条回报不熔断
	// （INT-191 验收口径）。
	repoProbeIssueVisible
	// repoProbeRateLimited：探测遇限流——按已有限流类别处理（INT-198）。
	repoProbeRateLimited
)

// batchCloseRepoProbe：批内仓库可见性探测（INT-198）。首个 404/410 触发一次
// FetchRepository（GET /repos/{owner}/{repo}），结论缓存到组结束：并发命中
// 404/410 的 worker 经 sync.Once 共享同一次探测，不重发。探测挂 batchCtx（派发
// 上下文）：整批截止/熔断取消探测，计入 30s 预算；批次已熔断时在途探测被
// 取消后按 repoProbeInconclusive 退回逐条回报，不改写已定熔断类别。
// INT-246 起 probe 按项目分组各持一个。
type batchCloseRepoProbe struct {
	once    sync.Once
	verdict batchCloseRepoProbeOutcome
}

// outcome 返回批内仓库探测结论；probe 为 nil 时按 repoProbeInconclusive（
// 测试直呼 closeOneGitHubIssue 的旧用例无探测可用，保持逐条回报现状）。warn
// 为 nil 时不记日志。
func (p *batchCloseRepoProbe) outcome(batchCtx context.Context, client ghclient.Client, warn func(string, ...zap.Field)) batchCloseRepoProbeOutcome {
	if p == nil {
		return repoProbeInconclusive
	}
	p.once.Do(func() {
		probeCtx, cancel := context.WithTimeout(batchCtx, batchCloseGitHubPatchTimeout)
		defer cancel()
		repo, err := client.FetchRepository(probeCtx)
		if err != nil && warn != nil &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			// 探测失败记 warn：verdict 落 inconclusive 退回逐条回报，线上据此
			// 区分「5xx/凭证异常/限流」与「仓库真不可见被定案」，与 PATCH/守卫
			// 失败的日志口径一致（INT-198 R1/R2 bot）。批次取消/截止（含在途
			// 探测被熔断取消）是预期路径，ctx err 不记避免误导日志。
			warn("batch close github issue: repo probe failed", zap.Error(err))
		}
		switch {
		case err == nil && repo != nil && (repo.HasIssues == nil || repo.GetHasIssues()):
			// 仓库可见；has_issues 缺失视为开启——探测信息不全时退回
			// INT-191 逐条回报的保守口径，不凭缺失字段熔断整批。
			p.verdict = repoProbeIssueVisible
		case err == nil && repo != nil:
			// 仓库可见且明确 has_issues=false：issues 被仓库设置禁用，整仓级。
			p.verdict = repoProbeRepoGone
		case err == nil:
			// 空仓库响应（SDK 成功路径不会返回 nil 仓库，防御分支）：
			// 信息不足定不了因，退回逐条回报，不凭空响应熔断整批。
			p.verdict = repoProbeInconclusive
		case ghclient.IsRateLimitError(err):
			p.verdict = repoProbeRateLimited
		case isGitHubStatusNotFoundError(err):
			p.verdict = repoProbeRepoGone
		default:
			p.verdict = repoProbeInconclusive
		}
	})
	return p.verdict
}

// resolveGitHubClose404Gone 定案 PATCH 404/410 的失败文案与熔断（INT-198）：
// 两者成因两义——仓库不可见（token 失去可见性/仓库已删或改名）与 issues 被
// 禁用是整仓级；Issue 已转移/删除是单条（GitHub 对已删除的 Issue 同样返回
// 410，官方文档口径，INT-198 R1 bot）。批内首个 404/410 探测一次仓库区分——
// 整仓级熔断并回报固定文案，单条成因回报「找不到该 Issue」，探测失败退回
// classifyGitHubCloseError 现状逐条回报，探测遇限流按限流类别熔断。
func resolveGitHubClose404Gone(batchCtx context.Context, client ghclient.Client, probe *batchCloseRepoProbe, patchErr error, onAbort func(batchCloseGitHubAbortReason), warn func(string, ...zap.Field)) error {
	switch probe.outcome(batchCtx, client, warn) {
	case repoProbeRepoGone:
		if onAbort != nil {
			onAbort(abortRepoUnavailable)
		}
		return errs.New(errs.ErrGitHubAPI.Code, abortRepoUnavailable.itemText())
	case repoProbeIssueVisible:
		return errs.New(errs.ErrGitHubAPI.Code, batchCloseGitHubIssueNotFoundText)
	case repoProbeRateLimited:
		if onAbort != nil {
			onAbort(abortRateLimit)
		}
		return errs.New(errs.ErrGitHubAPI.Code, abortRateLimit.itemText())
	default:
		return classifyGitHubCloseError(patchErr)
	}
}

// isGitHubStatusNotFoundError 判定错误是否为 404 ErrorResponse；仓库探测用它
// 区分「token 看不见仓库」（INT-198）。
func isGitHubStatusNotFoundError(err error) bool {
	status, ok := ghclient.ErrorStatus(err)
	return ok && status == http.StatusNotFound
}

// classifyInternalCloseErr 归类内部事务失败（INT-185 R12/R13）：批次 ctx
// 已死（取消/超时）时归 ctx 自身 err——驱动/GORM 可能把取消包装成非 ctx
// 错误（SQLITE_INTERRUPT、SQLITE_BUSY、连接池关闭错误），此时不能误报为
// 「服务器内部错误」让用户重试；批次仍存活时 ctx err 透传、非 ctx 错误归
// ErrInternal 并记 warn。warn 为 nil 时不记。
func classifyInternalCloseErr(ctx context.Context, err error, warn func(string, ...zap.Field)) error {
	if batchErr := ctx.Err(); batchErr != nil {
		return batchErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if warn != nil {
		warn("batch close internal issues failed", zap.Error(err))
	}
	return errs.ErrInternal
}

// closeInternalIssues 内部来源在单事务里批量改 state=closed 并按条写入各自
// 的 state_reason（INT-246）；推荐只随真正关闭的行同事务删除（INT-174/
// INT-185）。行在查询到关闭之间被并发方改出 open（事务未命中）的按 failed
// 逐条回报，不静默吞掉。
func (s *IssueService) closeInternalIssues(ctx context.Context, works []*batchCloseWork) {
	if len(works) == 0 {
		return
	}
	if err := ctx.Err(); err != nil {
		failBatchCloseWorks(works, batchCloseItemError(err))
		return
	}

	items := make([]repository.IssueCloseItem, len(works))
	for i, w := range works {
		items[i] = repository.IssueCloseItem{ID: w.issue.ID, StateReason: w.stateReason}
	}
	now := time.Now().UTC()
	var closedIDs []string
	// runCloseInternalTx 是测试缝（INT-185 R14 Note）：生产为 nil 走真实事务；
	// 测试注入一个返回驱动包装错误的函数，断言事务失败时按批次 ctx 归因。
	runTx := s.runCloseInternalTx
	var err error
	if runTx != nil {
		var closed []string
		closed, err = runTx(items, now)
		closedIDs = closed
	} else {
		err = s.issueRepo.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			closed, err := s.issueRepo.BatchCloseInternalTx(tx, items, now)
			if err != nil {
				return err
			}
			closedIDs = closed
			// 推荐只随真正关闭的行删除：未命中行保持原状，推荐与依赖一并保留。
			return s.recRepo.DeleteByIssueIDsTx(tx, closed)
		})
	}
	if err != nil {
		err = classifyInternalCloseErr(ctx, err, func(msg string, fields ...zap.Field) {
			s.logger.Warn(msg, fields...)
		})
		failBatchCloseWorks(works, batchCloseItemError(err))
		return
	}
	closedSet := make(map[string]struct{}, len(closedIDs))
	for _, id := range closedIDs {
		closedSet[id] = struct{}{}
	}
	for _, w := range works {
		if _, ok := closedSet[w.issue.ID]; ok {
			w.status = batchCloseStatusClosed
			continue
		}
		// 查询到关闭之间被并发方改写（已非 open）：不重复关闭也不删推荐，
		// 按 failed 逐条回报（INT-185）。
		w.status = batchCloseStatusFailed
		w.errText = errBatchCloseSkippedNotOpen.Error()
	}
}

// closeGitHubProjectIssues 关闭单个项目的 GitHub 来源条目（INT-246）：按项目
// 取凭证与客户端，逐条以各自的 state_reason PATCH；限流/认证/权限/仓库不可见的
// 熔断只在项目组内生效，不跨项目连坐——一组熔断不影响其他项目继续派发。本组
// 自建并发度（每个项目最多 batchCloseGitHubConcurrency 条在途），多个项目组由
// 调用方并发启动，保证任何一组都拿得到自己的派发机会；globalSem 是跨项目的
// 整批在途上限，避免组内并发乘以项目数打出上百条同时在途的 PATCH。
func (s *IssueService) closeGitHubProjectIssues(ctx context.Context, globalSem *semaphore.Weighted, project *model.Project, works []*batchCloseWork) {
	if len(works) == 0 {
		return
	}
	if err := ctx.Err(); err != nil {
		failBatchCloseWorks(works, batchCloseItemError(err))
		return
	}

	tokenBytes, appErr := s.credentials.requiredGitHubToken(project)
	if appErr != nil {
		failBatchCloseWorks(works, batchCloseItemError(appErr))
		return
	}
	client := s.newClient(string(tokenBytes), project.GithubOwner, project.GithubRepo)

	closedState := string(model.IssueStateClosed)
	updateReqs := make([]ghclient.UpdateIssueRequest, len(works))
	for i, w := range works {
		reason := w.stateReason
		updateReqs[i] = ghclient.UpdateIssueRequest{
			State:       &closedState,
			StateReason: &reason,
		}
	}

	workers := int64(batchCloseGitHubConcurrency)
	if n := int64(len(works)); n < workers {
		workers = n
	}
	sem := semaphore.NewWeighted(workers)
	results := make(chan githubCloseNetResult, len(works))
	var wg sync.WaitGroup

	// 派发上下文与整批截止分开（INT-185 R2）：命中首个整批性失败（限流/认证/
	// 权限，INT-191；仓库不可见或已禁用 Issue，INT-198）即熔断，剩余项不再向
	// 必然同样失败的 API 发请求；已派发的 PATCH 经 WithoutCancel 与本取消解耦，
	// 仍会走完并落库。槽位释放时序：每个触发 worker 都在释放槽位前幂等 cancel
	// （见下方 onAbort，INT-191 R1），纯触发批次（如整批 401/403）槽位释放后
	// 派发循环的 Acquire 与 worker 顶部的 ctx 复核必然看到已取消，不再有额外
	// PATCH；混合批次中非触发项的槽位释放仍可能落在 trip 落地前的极小窗口内，
	// 至多再发出并发度条请求——有界且可接受。404/410 的定案依赖批内
	// 仓库探测（probe，INT-198）：sync.Once 缓存到组结束，并发命中 404/410 的
	// worker 共享同一次 FetchRepository。
	dispatchCtx, dispatchCancel := context.WithCancel(ctx)
	defer dispatchCancel()
	var trip atomic.Int32 // batchCloseGitHubAbortReason
	probe := &batchCloseRepoProbe{}

	// blocked：组内或全局槽位拿不到时统一落地，归因当场定死（INT-185 R5）：
	// 已熔断按类别文案回报「未尝试」，否则按取消/超时归类。
	blocked := func(w *batchCloseWork, err error) {
		if r := batchCloseGitHubAbortReason(trip.Load()); r != abortNone {
			results <- githubCloseNetResult{work: w, err: errs.New(errs.ErrGitHubAPI.Code, r.remainingText())}
			return
		}
		results <- githubCloseNetResult{work: w, err: batchCloseCancelErr(err, &trip)}
	}

	for i, w := range works {
		// 熔断预检短路（INT-185 R2）：槽位释放后若已熔断，按类别回报「未尝试」，
		// 不再派发——不能让后续项走到 worker 守卫里以「已取消」文案弹回。
		if r := batchCloseGitHubAbortReason(trip.Load()); r != abortNone {
			results <- githubCloseNetResult{work: w, err: errs.New(errs.ErrGitHubAPI.Code, r.remainingText())}
			continue
		}
		if err := sem.Acquire(dispatchCtx, 1); err != nil {
			blocked(w, err)
			continue
		}
		// 全局闸门：跨项目同时在途的 PATCH 不超过 batchCloseGitHubGlobalConcurrency
		if err := globalSem.Acquire(dispatchCtx, 1); err != nil {
			sem.Release(1)
			blocked(w, err)
			continue
		}
		wg.Add(1)
		go func(i int, w *batchCloseWork) {
			defer wg.Done()
			defer sem.Release(1)
			defer globalSem.Release(1)
			closeOneGitHubIssue(dispatchCtx, client, probe, w, updateReqs[i], results, func(r batchCloseGitHubAbortReason) {
				// 首个触发类别 CAS 生效，后续触发项只贡献类别不改写已定类别；
				// dispatchCancel 幂等：每个触发 worker 释放槽位前都确保取消已完成，
				// 否则 CAS 赢家在 cancel 前暂停时，输家先释放的槽位会被派发循环
				// 取走多发一条 PATCH（INT-191 R1 审查）。
				trip.CompareAndSwap(int32(abortNone), int32(r))
				dispatchCancel()
			}, &trip, func(ctx context.Context, id string) (bool, error) {
				return s.issueRepo.IsOpen(ctx, id)
			}, func(msg string, fields ...zap.Field) {
				s.logger.Warn(msg, fields...)
			})
		}(i, w)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	storer := s.batchCloseStorer
	if storer == nil {
		storer = s.mirror
	}
	for res := range results {
		if res.err != nil {
			res.work.status = batchCloseStatusFailed
			res.work.errText = batchCloseItemError(res.err)
			continue
		}
		// PATCH 已成功（res.err==nil 且 updated 有值），本地落地失败——GitHub
		// 侧已关闭而本地可能仍 open，必须按「结果未确认」提示刷新，不能用
		// 普通「服务器内部错误」让用户以为没关成功而重复操作（INT-185 R10）。
		stored, err := storer.upsertGitHubIssue(project.ID, res.updated)
		if err != nil {
			s.logger.Warn("batch close github issue: local upsert failed",
				zap.String("issue_id", res.work.issueID), zap.Error(err))
			res.work.status = batchCloseStatusFailed
			res.work.errText = batchCloseItemError(&batchClosePatchUnconfirmedError{err: err})
			continue
		}
		if err := storer.markCollectionsStaleAfterPush(stored.ID); err != nil {
			s.logger.Warn("batch close github issue: mark stale failed",
				zap.String("issue_id", stored.ID), zap.Error(err))
			res.work.status = batchCloseStatusFailed
			res.work.errText = batchCloseItemError(&batchClosePatchUnconfirmedError{err: err})
			continue
		}
		res.work.status = batchCloseStatusClosed
	}
}

// batchCloseMirrorStorer 抽象「PATCH 成功后本地落地」的两个调用点，便于测试
// 注入失败路径（INT-185 R11 Note）。生产路径由 *issueMirror 实现。
type batchCloseMirrorStorer interface {
	upsertGitHubIssue(projectID string, item *ghclient.Issue) (*model.Issue, error)
	markCollectionsStaleAfterPush(issueID string) error
}

// appendBatchFailureEntry 明细上限内追加；达到上限后，未出现过的新类别样例
// 仍保留（每类至少出现一次，INT-185 R4/R7），同类不重复追加。批量 internal-meta
// 与批量关闭共用，保证共享契约描述对两个端点都成立。
func appendBatchFailureEntry(resp *BatchCloseDoneIssuesResponse, entry BatchCloseDoneIssueFailure) {
	resp.Failed++
	if len(resp.Failures) >= batchCloseDoneMaxFailures {
		for _, f := range resp.Failures {
			if f.Error == entry.Error {
				return
			}
		}
	}
	resp.Failures = append(resp.Failures, entry)
}

// batchCloseCancelErr：派发阶段的 ctx err 按当时的熔断状态当场定死归因——
// 熔断已触发→按触发类别的「未尝试」文案；否则保留原始 ctx err（整批截止/
// 调用方取消）。drain 阶段不再重读全局标志，避免同一批次的归因随 goroutine
// 时序漂移（INT-185 R5）。
func batchCloseCancelErr(err error, trip *atomic.Int32) error {
	if trip != nil {
		if r := batchCloseGitHubAbortReason(trip.Load()); r != abortNone {
			return errs.New(errs.ErrGitHubAPI.Code, r.remainingText())
		}
	}
	return err
}

// batchClosePatchUnconfirmedError 标记「PATCH 已发出但结果未确认」：请求可能
// 已在 GitHub 侧生效（Issue 已被关闭），只是没等到响应。文案必须提示刷新确认，
// 不能与「未开始关闭」的取消混为一谈（INT-185）。
type batchClosePatchUnconfirmedError struct{ err error }

func (e *batchClosePatchUnconfirmedError) Error() string { return e.err.Error() }
func (e *batchClosePatchUnconfirmedError) Unwrap() error { return e.err }

// errBatchCloseSkippedNotOpen：关闭事务内未命中（并发方已把行改出 open），
// 不计入成功，按 failed 逐条回报。
var errBatchCloseSkippedNotOpen = errors.New("该问题已在其他操作中被更新，已跳过关闭")

const batchCloseGitHubRateLimitText = "更新 GitHub Issue 失败：GitHub API 限流，请稍后重试"

// batchCloseGitHubRateLimitRemainingText：限流熔断后未派发项的失败文案（
// INT-185）；认证/权限类别的同位文案见 batchCloseGitHubAbortReason.remainingText。
const batchCloseGitHubRateLimitRemainingText = "GitHub 请求被限流，本次未关闭，可重试"

// githubBatchCloseAbort 判定 PATCH 错误是否为整批性失败并给出类别：限流
// （口径见 ghclient.IsRateLimitError：*RateLimitError、*AbuseRateLimitError、
// 429、含限流文案的 403）、认证失败（401）、无权限（其余 403）。404/410 均不在
// 此判定熔断（INT-191）：两者成因两义，由 closeOneGitHubIssue 的
// resolveGitHubClose404Gone 经仓库探测定案（INT-198；已删除的 Issue 同样
// 返回 410，单条成因）——仓库不可见或禁用 Issue 熔断（abortRepoUnavailable），
// 单条转移/删除逐条回报，探测不可定因时退回逐条回报。
func githubBatchCloseAbort(err error) (batchCloseGitHubAbortReason, bool) {
	if ghclient.IsRateLimitError(err) {
		return abortRateLimit, true
	}
	status, ok := ghclient.ErrorStatus(err)
	if !ok {
		return abortNone, false
	}
	switch status {
	case http.StatusUnauthorized:
		return abortAuth, true
	case http.StatusForbidden:
		// 含限流文案的 403 已在上面归入限流；落到这里的 403 成因不止仓库权限
		//（企业策略、平台限制、反代/WAF 也可能），但同一仓库/凭证下重试只会
		// 同因失败，熔断不变；归为「无权限或访问受限」类别，不写死成因。
		return abortForbidden, true
	}
	return abortNone, false
}

// batchCloseItemError 把逐条失败 error 映射为固定文案（INT-185 R3 审计）：
// 结果未确认类提示刷新，取消/超时类提示未开始，其余按 AppError 文案透传。
func batchCloseItemError(err error) string {
	var unconfirmed *batchClosePatchUnconfirmedError
	if errors.As(err, &unconfirmed) {
		return "关闭结果未确认：GitHub 侧可能已关闭，请刷新查看"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "请求已取消或超时，未继续关闭"
	}
	var appErr *errs.AppError
	if errors.As(err, &appErr) {
		return appErr.Message
	}
	return err.Error()
}
