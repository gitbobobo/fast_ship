package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/godbobo/fast_ship/server/internal/codestats"
	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"go.uber.org/zap"
)

// CodeRepoSyncer 采集器窄接口（*codestats.Collector 实现）：采集轮依赖最小
// 方法面，测试可注入假实现。
type CodeRepoSyncer interface {
	Sync(ctx context.Context, spec codestats.Spec) (codestats.SyncOutcome, error)
	Remove(repoKey string) error
	List() ([]string, error)
}

// CodeSyncKicker 项目写路径的立即重跑出口（CodeRepoCollector 实现）：nil 安
// 全（未接线时静默跳过），避免装配顺序耦合。
type CodeSyncKicker interface {
	Kick()
}

// codeRepoSyncInterval 采集轮间隔；启动先跑一轮，之后每小时一轮。
const codeRepoSyncInterval = time.Hour

// codeRepoPerRepoTimeout 单仓一轮的预算：慢远端、超大展开树或卡住的认证
// 不能占住整轮（后面所有仓库、清理、以及所有 Kick 都在排队）；到点后 git
// 子进程随 ctx 一起被杀，本轮该仓记失败。
const codeRepoPerRepoTimeout = 5 * time.Minute

// installationBearer 安装令牌面（githubapp.Client 实现）：GitHubClient 接口
// 不含 Bearer（安装令牌属认证层，与 hookDeliveryAccess 的断言模式一致取用），
// 断言不到时报确定性错误，不猜。
type installationBearer interface {
	Bearer(ctx context.Context, installationID int64) (string, error)
}

// CodeRepoCollector 代码仓统计采集器（INT-250）：每轮取全部绑定代码仓的
// 项目 → 按 (集成, owner, repo) 去重 → 逐仓 Sync → 落库 → 清理无引用克隆。
// 串行驱动：scc processor 是包级全局状态，且 SQLite 单连接，多 goroutine
// 并发采集没有收益。
type CodeRepoCollector struct {
	stats     *repository.CodeRepoStatsRepository
	syncer    CodeRepoSyncer
	ghClients PRGitHubClients
	forge     *ForgeClientSource
	cfg       *config.Config
	logger    *zap.Logger

	kickCh   chan struct{}
	doneCh   chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	stopOnce sync.Once
}

// NewCodeRepoCollector 组装采集器。ghClients/forge 是凭证来源；forge 为 nil
// 表示部署没有 Forgejo 集成面，绑了 forgejo 的项目按失败落库。
func NewCodeRepoCollector(
	stats *repository.CodeRepoStatsRepository,
	syncer CodeRepoSyncer,
	ghClients PRGitHubClients,
	forge *ForgeClientSource,
	cfg *config.Config,
	logger *zap.Logger,
) *CodeRepoCollector {
	return &CodeRepoCollector{
		stats:     stats,
		syncer:    syncer,
		ghClients: ghClients,
		forge:     forge,
		cfg:       cfg,
		logger:    logger,
		kickCh:    make(chan struct{}, 1),
		doneCh:    make(chan struct{}),
	}
}

// Start 启动后台循环：立即先跑一轮，之后每小时或 Kick 到点各跑一轮。
func (c *CodeRepoCollector) Start() {
	c.ctx, c.cancel = context.WithCancel(context.Background())
	go c.loop(c.ctx)
}

// Stop 停止循环：先取消在跑的一轮（进行中的 git 子进程随 ctx 被杀），
// 再等循环退出（退出前会把本轮清理跑完）。
func (c *CodeRepoCollector) Stop() {
	c.stopOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
	})
	<-c.doneCh
}

// Kick 非阻塞请求立即重跑一轮（缓冲 1，采集中的合并）：项目新建/改绑/
// 删除/搁置恢复后调用，让新绑定尽快出现在仪表盘。绝不阻塞 HTTP 请求路径。
func (c *CodeRepoCollector) Kick() {
	select {
	case c.kickCh <- struct{}{}:
	default:
	}
}

func (c *CodeRepoCollector) loop(ctx context.Context) {
	defer close(c.doneCh)
	c.runRound(ctx)
	ticker := time.NewTicker(codeRepoSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.kickCh:
		case <-ticker.C:
		}
		c.runRound(ctx)
	}
}

// repoTarget 一轮里待采集的仓库（按 repo_key 去重后的集合元素）。
type repoTarget struct {
	key           string
	integrationID string
	owner         string
	repo          string
}

// runRound 一轮完整采集。单仓库失败只影响该行（failed/too_large + 原因），
// 不中断整轮；任何 panic 按日志收敛不让后台循环死亡。
func (c *CodeRepoCollector) runRound(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("代码仓采集轮异常终止", zap.Any("panic", r))
		}
	}()

	projects, err := c.stats.ListBoundProjects()
	if err != nil {
		c.logger.Error("读取绑定代码仓的项目失败，本轮跳过", zap.Error(err))
		return
	}

	// 按仓库去重；共享仓库只采一次。不看搁置状态：搁置项目仍引用克隆。
	targets := make(map[string]repoTarget)
	var order []string
	for _, p := range projects {
		key := repository.CodeRepoKey(p.CodeIntegrationID, p.CodeOwner, p.CodeRepo)
		if _, ok := targets[key]; ok {
			continue
		}
		integrationID := p.CodeIntegrationID
		if integrationID == "" {
			integrationID = model.ForgeIntegrationBuiltinGitHubID
		}
		targets[key] = repoTarget{
			key:           key,
			integrationID: integrationID,
			owner:         p.CodeOwner,
			repo:          p.CodeRepo,
		}
		order = append(order, key)
	}

	now := time.Now().UTC()
	for _, key := range order {
		if ctx.Err() != nil {
			return
		}
		target := targets[key]
		repoCtx, cancel := context.WithTimeout(ctx, codeRepoPerRepoTimeout)
		c.syncRepo(repoCtx, target, now)
		cancel()
	}

	c.cleanupUnreferenced(order)
}

// syncRepo 采集单个仓库并落库：先认领行（新仓库标 cloning），凭证解析失败
// 或采集失败只翻状态不丢统计（旧 ready 数据保留给读侧）。
func (c *CodeRepoCollector) syncRepo(ctx context.Context, target repoTarget, now time.Time) {
	if err := c.stats.EnsureSyncRow(target.key, target.integrationID, target.owner, target.repo, now); err != nil {
		c.logger.Error("认领仓库采集行失败", zap.String("repo_key", target.key), zap.Error(err))
		return
	}

	spec, err := c.buildSpec(ctx, target)
	if err != nil {
		c.logger.Warn("解析采集凭证失败", zap.String("repo_key", target.key), zap.Error(err))
		_ = c.stats.MarkSyncStatus(target.key, model.CodeRepoSyncStatusFailed, err.Error(), now)
		return
	}
	// 只有 ready 行才声张「已落库的统计就是这个提交」：其余情况（failed /
	// too_large / cloning）一律强制重算，让上一轮半途失败或写库失败的仓库
	// 靠下一轮自愈，而不是永远停在「HEAD 没变」分支上。
	if status, statsSHA := c.statsRow(target.key); status == model.CodeRepoSyncStatusReady {
		spec.KnownStatsSHA = statsSHA
	}

	outcome, err := c.syncer.Sync(ctx, spec)
	if err != nil {
		status := model.CodeRepoSyncStatusFailed
		if errors.Is(err, codestats.ErrRepoTooLarge) {
			status = model.CodeRepoSyncStatusTooLarge
		}
		c.logger.Warn("仓库采集失败", zap.String("repo_key", target.key),
			zap.String("status", status), zap.Error(err))
		_ = c.stats.MarkSyncStatus(target.key, status, err.Error(), now)
		return
	}

	if outcome.Result == nil {
		// 真正的未变化：本地 ref 与远端 HEAD 一致，且已落库统计就是它。
		_ = c.stats.MarkSyncedAt(target.key, now)
		return
	}

	result := outcome.Result
	langsJSON, err := marshalLanguages(result.Languages)
	if err != nil {
		c.logger.Warn("序列化语言明细失败", zap.String("repo_key", target.key), zap.Error(err))
		langsJSON = "[]"
	}
	if err := c.stats.SaveSyncResult(target.key, result.DefaultBranch, result.HeadSHA,
		langsJSON, result.CodeLines, result.SizeBytes, dailyRows(target.key, result.Daily), now); err != nil {
		c.logger.Error("落库统计结果失败", zap.String("repo_key", target.key), zap.Error(err))
		_ = c.stats.MarkSyncStatus(target.key, model.CodeRepoSyncStatusFailed,
			"统计结果落库失败", now)
		return
	}
	c.logger.Info("仓库采集完成", zap.String("repo_key", target.key),
		zap.Bool("cloned", outcome.Cloned), zap.Int64("code_lines", result.CodeLines))
}

// cleanupUnreferenced 一轮收尾：删除未被任何项目引用的克隆目录与库行。
// 候选集要同时来自磁盘与采集行：凭证失败、首次克隆就失败的仓库只有行
// 没目录，只看磁盘永远清不掉它们（解绑后这些行会永久留着）。失败只记日
// 志，下一轮还会再清（两边都是现状枚举，幂等）。
func (c *CodeRepoCollector) cleanupUnreferenced(referenced []string) {
	keys, err := c.syncer.List()
	if err != nil {
		c.logger.Error("枚举现存克隆失败，本轮不清理", zap.Error(err))
		return
	}
	dbKeys, err := c.stats.ListAllSyncKeys()
	if err != nil {
		c.logger.Error("枚举采集行失败，本轮不清理", zap.Error(err))
		return
	}
	refSet := make(map[string]bool, len(referenced))
	for _, key := range referenced {
		refSet[key] = true
	}
	seen := make(map[string]bool, len(keys)+len(dbKeys))
	var orphans []string
	for _, list := range [][]string{keys, dbKeys} {
		for _, key := range list {
			if seen[key] || refSet[key] {
				continue
			}
			seen[key] = true
			orphans = append(orphans, key)
		}
	}
	if len(orphans) == 0 {
		return
	}
	for _, key := range orphans {
		if err := c.syncer.Remove(key); err != nil {
			c.logger.Warn("删除无引用克隆失败", zap.String("repo_key", key), zap.Error(err))
		}
	}
	if err := c.stats.DeleteByRepoKeys(orphans); err != nil {
		c.logger.Error("删除无引用仓库的库行失败", zap.Strings("repo_keys", orphans), zap.Error(err))
	} else {
		c.logger.Info("清理无引用克隆", zap.Strings("repo_keys", orphans))
	}
}

// statsRow 读当前行的状态与已落库统计 SHA。读失败按「没有可用统计」处理：
// 重算总比沿用可能过期的快照安全。
func (c *CodeRepoCollector) statsRow(repoKey string) (status, statsSHA string) {
	rows, err := c.stats.ListByRepoKeys([]string{repoKey})
	if err != nil || len(rows) == 0 {
		return "", ""
	}
	return rows[0].Status, rows[0].StatsSHA
}

// buildSpec 按集成类型拼采集目标：内置 github-default 走部署级 GitHub App
// （ResolveInstallation + Bearer），forgejo 走 ForgeClientSource 现取解密 PAT
// （解密只发生在 ForgeClientSource 内）。令牌只进 Spec.HeaderValue，由
// codestats 经 GIT_CONFIG_* 环境变量注入 git。
func (c *CodeRepoCollector) buildSpec(ctx context.Context, target repoTarget) (codestats.Spec, error) {
	ownerRepo := target.owner + "/" + target.repo
	var cloneURL, headerValue, caCertPEM string
	if target.integrationID == model.ForgeIntegrationBuiltinGitHubID {
		if c.ghClients == nil {
			return codestats.Spec{}, errors.New("GitHub App 未配置，无法采集内置 GitHub 仓库")
		}
		client, err := c.ghClients.ClientFor(ctx)
		if err != nil {
			return codestats.Spec{}, fmt.Errorf("GitHub App 访问面不可用: %w", err)
		}
		installation, err := client.ResolveInstallation(ctx, ownerRepo)
		if err != nil {
			return codestats.Spec{}, fmt.Errorf("解析仓库安装失败: %w", err)
		}
		bearerProvider, ok := client.(installationBearer)
		if !ok {
			return codestats.Spec{}, errors.New("当前 GitHub 访问面不支持安装令牌")
		}
		token, err := bearerProvider.Bearer(ctx, installation)
		if err != nil {
			return codestats.Spec{}, fmt.Errorf("获取安装令牌失败: %w", err)
		}
		if token == "" {
			return codestats.Spec{}, errors.New("GitHub App 未返回安装令牌")
		}
		cloneURL = githubWebBase(c.cfg) + "/" + ownerRepo + ".git"
		// 安装令牌走 basic（用户名固定 x-access-token），与 actions/checkout
		// 的 git 凭证形态一致。
		headerValue = "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	} else {
		if c.forge == nil {
			return codestats.Spec{}, errors.New("Forgejo 集成不可用，无法采集该仓库")
		}
		webBase, pat, caPEM, err := c.forge.GitSyncCredentials(ctx, target.integrationID)
		if err != nil {
			return codestats.Spec{}, err
		}
		if webBase == "" || pat == "" {
			return codestats.Spec{}, errors.New("Forgejo 集成缺少实例地址或访问令牌")
		}
		cloneURL = webBase + "/" + ownerRepo + ".git"
		headerValue = "Basic " + base64.StdEncoding.EncodeToString([]byte("git:"+pat))
		caCertPEM = strings.TrimSpace(caPEM)
	}
	return codestats.Spec{
		RepoKey:     target.key,
		CloneURL:    cloneURL,
		HeaderName:  "Authorization",
		HeaderValue: headerValue,
		CACertPEM:   caCertPEM,
	}, nil
}

// marshalLanguages 语言明细按 codestats.Language 的 JSON 形状原样落库。
func marshalLanguages(langs []codestats.Language) (string, error) {
	if len(langs) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(langs)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// dailyRows 采集产出转逐日行（窗口固定 30 条已由采集器保证）。
func dailyRows(repoKey string, daily []codestats.DailyChange) []model.CodeRepoDailyChange {
	rows := make([]model.CodeRepoDailyChange, 0, len(daily))
	for _, d := range daily {
		rows = append(rows, model.CodeRepoDailyChange{
			RepoKey:   repoKey,
			Date:      d.Date,
			Additions: d.Additions,
			Deletions: d.Deletions,
		})
	}
	return rows
}
