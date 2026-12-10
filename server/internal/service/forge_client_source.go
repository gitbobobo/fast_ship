package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/crypto"
	"github.com/godbobo/fast_ship/server/internal/pkg/forges"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// Forgejo 集成的凭证面（INT-167 任务 3）：审查 resolver 的 Forgejo 分支与
// Forgejo webhook 验签共用一个按集成行现取的来源。明文只在单次调用内存在，
// 不缓存、不进日志、不进响应——缓存会把轮换后的 PAT/密钥钉死在旧值上。

// forgeIntegrationLookup 集成行读取面：生产接 repository.ForgeIntegrationRepository，
// 测试可注入桩。
type forgeIntegrationLookup interface {
	FindByID(id string) (*model.ForgeIntegration, error)
}

// ForgeClientSource 按 forge_integrations 行现取 Forgejo 访问三件套与 webhook
// 验签密钥。实现 forge.ForgejoSource（resolver 的 Forgejo 分支）与 handler 的
// ForgeWebhookSecretSource（forge_webhook.go）。
type ForgeClientSource struct {
	repo   forgeIntegrationLookup
	key    []byte
	logger *zap.Logger
	// httpClients 传输层按「集成 × 影响 Transport 的配置指纹」缓存复用：
	// 一轮审查的分页/写评论/提交 review 共用一副连接池。PAT/密钥不入指纹
	// （随每次调用重新解密、不进常驻内存键值）；行被删或 kind 不符时逐出。
	clients sync.Map // integrationID -> cachedForgeClient
}

// cachedForgeClient 缓存槽：fingerprint 变（基址/CA/私网开关被编辑）即重建。
type cachedForgeClient struct {
	fingerprint string
	client      *http.Client
}

// NewForgeClientSource 组装来源；cfg.Encryption.Key 与集成行写入同一密钥。
func NewForgeClientSource(repo forgeIntegrationLookup, cfg *config.Config, logger *zap.Logger) *ForgeClientSource {
	key := []byte(nil)
	if cfg != nil {
		key = []byte(cfg.Encryption.Key)
	}
	return &ForgeClientSource{repo: repo, key: key, logger: logger}
}

// forgeReviewClientTimeout 审查链路单请求预算：`.diff` 生成与大 diff 下载、
// 慢实例分页列表都走它——forges.DefaultTimeout(10s) 是给连接检测同步等待
// 设计的兜底，不是数据传输预算；GitHub 共享 client 是 30s，自托管实例的
// diff 生成再宽一档。
const forgeReviewClientTimeout = 60 * time.Second

// ForgejoClient 集成行必须存在且 kind=forgejo：解密 PAT 后按集成配置取
// SSRF 安全 client（allow_private_network / 自定义 CA / 基址主机名单透传，
// 与连接检测 Test 同一套构建入口，不另起第二套防护）。传输层按配置指纹
// 缓存：基址/CA/私网开关任一变化重建，否则同集成共享连接池。
func (s *ForgeClientSource) ForgejoClient(_ context.Context, integrationID string) (*http.Client, string, string, error) {
	row, err := s.findForgejoRow(integrationID)
	if err != nil {
		// 行被删或 kind 不符：同步逐出传输层缓存槽（重建同 id 集成时按新
		// 配置重造，旧 Transport 不滞留）。
		s.clients.Delete(integrationID)
		return nil, "", "", err
	}
	return s.ForgejoClientFor(context.Background(), row)
}

// ForgejoClientFor 与 ForgejoClient 同口径，但接受调用方已读出的集成行：
// host 校验与取数用同一份行数据（INT-181 R8），消除「校验读一次、构建再读
// 一次」之间集成被改指的竞态窗口。
func (s *ForgeClientSource) ForgejoClientFor(_ context.Context, row *model.ForgeIntegration) (*http.Client, string, string, error) {
	if row.Kind != model.ForgeIntegrationKindForgejo {
		return nil, "", "", fmt.Errorf("代码仓库集成 %s 不是 Forgejo 类型: %w", row.ID, gorm.ErrRecordNotFound)
	}
	token, err := crypto.Decrypt(row.TokenEncrypted, s.key)
	if err != nil {
		return nil, "", "", errForgeIntegrationDecrypt
	}
	apiBase := forgeAPIBaseURL(row)
	fingerprint := forgeTransportFingerprint(row, apiBase)
	if cached, ok := s.clients.Load(row.ID); ok {
		if entry := cached.(cachedForgeClient); entry.fingerprint == fingerprint {
			return entry.client, apiBase, string(token), nil
		}
	}
	httpClient, err := forges.NewClient(forges.Config{
		AllowedHosts:        forges.AllowedHosts(row.BaseURL, apiBase),
		CACertPEM:           row.CACertPEM,
		AllowPrivateNetwork: row.AllowPrivateNetwork,
		AuthPathPrefix:      apiPathPrefix(apiBase),
		Timeout:             forgeReviewClientTimeout,
	})
	if err != nil {
		s.logger.Error("构建 Forgejo 集成 client 失败", zap.String("integration", row.ID), zap.Error(err))
		return nil, "", "", errors.New("构建 Forgejo 集成访问 client 失败")
	}
	s.clients.Store(row.ID, cachedForgeClient{fingerprint: fingerprint, client: httpClient})
	return httpClient, apiBase, string(token), nil
}

// forgeTransportFingerprint 影响 Transport 行为的配置摘要：任一变化都必须
// 换新 client（旧 Transport 的 DialContext/TLS 池已按旧配置固化）。PAT 与
// webhook 密钥不影响传输层、不进指纹——随调用现解密，不常驻内存键值。
func forgeTransportFingerprint(row *model.ForgeIntegration, apiBase string) string {
	sum := sha256.Sum256([]byte(
		row.BaseURL + "\x00" + apiBase + "\x00" + row.CACertPEM + "\x00" +
			strconv.FormatBool(row.AllowPrivateNetwork)))
	return hex.EncodeToString(sum[:])
}

// WebhookSecret Forgejo webhook 验签密钥：found=false 表示集成不存在（handler
// 404）；found=true 且 secret 为空表示行存在但密钥未配置（handler 503 拒收）。
// 解密失败按 errForgeIntegrationDecrypt（50000）透出，不回落任何兜底密钥。
func (s *ForgeClientSource) WebhookSecret(_ context.Context, integrationID string) (secret string, found bool, err error) {
	row, err := s.repo.FindByID(integrationID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("读取代码仓库集成失败: %w", err)
	}
	// 端点只受理 Forgejo 投递：kind 不符的行按「不存在」404——当前 Create
	// 恒写 forgejo，属防御；未来新增 kind 时其 secret 不能用于此验签。
	if row.Kind != model.ForgeIntegrationKindForgejo {
		return "", false, nil
	}
	if len(row.WebhookSecretEncrypted) == 0 {
		return "", true, nil
	}
	raw, err := crypto.Decrypt(row.WebhookSecretEncrypted, s.key)
	if err != nil {
		return "", true, errForgeIntegrationDecrypt
	}
	return strings.TrimSpace(string(raw)), true, nil
}

// GitSyncCredentials 为代码统计采集（INT-250）返回 Forgejo 集成的 git 访问
// 凭证：webBase 是实例网页基址（克隆 URL 前缀），pat 是解密后的明文 PAT，
// caCertPEM 是集成配的自定义 CA（自签实例的 git 传输要用它，空串 = 用系统
// CA）。解密只发生在本方法内，不缓存、不进日志、不进仓库配置；调用方拿到后
// 只经 GIT_CONFIG_* / GIT_SSL_CAINFO 环境变量喂给 git 进程。行不存在或 kind
// 不符按确定性失败报错。
func (s *ForgeClientSource) GitSyncCredentials(_ context.Context, integrationID string) (webBase, pat, caCertPEM string, err error) {
	row, err := s.findForgejoRow(integrationID)
	if err != nil {
		return "", "", "", err
	}
	if len(row.TokenEncrypted) == 0 {
		return "", "", "", errors.New("代码仓库集成未配置访问令牌，无法采集")
	}
	token, err := crypto.Decrypt(row.TokenEncrypted, s.key)
	if err != nil {
		return "", "", "", errForgeIntegrationDecrypt
	}
	return strings.TrimRight(strings.TrimSpace(row.BaseURL), "/"), string(token), row.CACertPEM, nil
}

// findForgejoRow 查集成行并校验 kind：内置 github-default 不落表，天然报
// 「不存在」；kind 不是 forgejo 的行不能进 Forgejo 审查链路。
func (s *ForgeClientSource) findForgejoRow(integrationID string) (*model.ForgeIntegration, error) {
	row, err := s.repo.FindByID(integrationID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 哨兵透出：防抖实况读/轮询把「集成不存在」按确定性失败归类
			// （删行/停用），不随瞬时故障无限重试。
			return nil, fmt.Errorf("代码仓库集成 %s 不存在或已删除: %w", integrationID, gorm.ErrRecordNotFound)
		}
		return nil, fmt.Errorf("读取代码仓库集成失败: %w", err)
	}
	if row.Kind != model.ForgeIntegrationKindForgejo {
		return nil, fmt.Errorf("代码仓库集成 %s 不是 Forgejo 类型: %w", integrationID, gorm.ErrRecordNotFound)
	}
	return row, nil
}
