package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"gorm.io/gorm"
)

// OAuth refresh_token 轮换面：重用检测与 INT-251 取消语义。协议细节与令牌族
// 见 docs/internal/oauth-mcp.md。

// RefreshToken refresh_token 轮换：校验客户端、资源、未吊销未过期、请求
// scope 不超出 grant、用户 token_version 未变（改密即拒）。
//
// 正常刷新在同一事务内条件标记旧行已轮换并创建后继（新 access 按请求收窄，
// 新 refresh 保留旧 grant scope）。已轮换令牌被再次提交（含并发）时先提交
// 家族撤销，再回 invalid_grant。
//
// INT-251 取消语义：整个刷新受传入的预算 ctx 约束——连接等待、严格 issuer
// 读取、每处写入与重试退避都检查取消；ctx 已取消/到期时事务回滚、不事后
// 轮换。预算耗尽、部署配置读故障与锁重试耗尽折成
// ErrOAuthTemporarilyUnavailable（客户端可带同一令牌重试），绝不伪装成
// invalid_grant；父请求取消的错误原样上抛，由 handler 决定不写响应。
func (s *OAuthService) RefreshToken(ctx context.Context, req *OAuthTokenRequest) (*OAuthTokenPair, error) {
	started := time.Now()
	if req.ClientID == "" || req.RefreshToken == "" {
		return nil, oauthGrantError("invalid_request", "client_id and refresh_token are required")
	}
	// 入口即取消/到期：不做任何数据库调用；入口预算耗尽同样记一条不可用
	// 日志，这类 503 不静默。
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.logRefreshUnavailable(ctx, "entry", "budget_exceeded", started)
		}
		return nil, oauthRefreshCtxError(ctx)
	}
	raw := strings.TrimPrefix(req.RefreshToken, OAuthRefreshTokenPrefix)
	// issuer 在事务外读取：单连接池禁止事务内向池根再借连接；严格读取
	// 保证配置读故障不会被当成授权失效。
	issuer, err := s.IssuerStrict(ctx)
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.logRefreshUnavailable(ctx, "issuer", "budget_exceeded", started)
			}
			return nil, oauthRefreshCtxError(ctx)
		}
		var appErr *errs.AppError
		if errors.As(err, &appErr) {
			// public_url 缺失 / issuer 非法等配置类错误原样透传。
			return nil, err
		}
		s.logRefreshUnavailable(ctx, "issuer", "temporary", started)
		return nil, oauthRefreshUnavailable(err)
	}
	canonicalResource := CanonicalResource(issuer)

	var pair *OAuthTokenPair
	var reusedFamily string
	// reuseDetected 重用处置（事务内）：撤销写入前先看取消——客户端已放弃
	// 时撤销也不落库；事务内撤销家族后提交前再查一次，取消则整笔（含撤销）
	// 回滚。
	reuseDetected := func(tx *gorm.DB, familyID string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.repo.RevokeTokenFamilyTx(tx, familyID, time.Now()); err != nil {
			return err
		}
		reusedFamily = familyID
		return ctx.Err()
	}
	err = s.repo.TransactionWithRetryContext(ctx, func(tx *gorm.DB) error {
		pair, reusedFamily = nil, ""
		// 已轮换/已吊销的行也要读到（不过滤状态），才能识别重用。只有「行
		// 不存在」按 invalid_grant，其他读故障原样上抛。
		rt, err := s.repo.FindRefreshTokenByHashTx(tx, HashOAuthToken(raw))
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return oauthGrantError("invalid_grant", "refresh token is invalid")
			}
			return err
		}
		if rt.ClientID != req.ClientID {
			return oauthGrantError("invalid_grant", "refresh token does not belong to this client")
		}
		effectiveResource := req.Resource
		if effectiveResource == "" {
			effectiveResource = canonicalResource
		} else if effectiveResource != canonicalResource {
			return oauthGrantError("invalid_target", "unknown resource")
		}
		if rt.Resource == "" || rt.FamilyID == "" {
			// 本任务前的旧令牌（迁移会吊销，这里兜底）：不当作新链。
			return oauthGrantError("invalid_grant", "refresh token is invalid")
		}
		if effectiveResource != rt.Resource {
			return oauthGrantError("invalid_target", "unknown resource")
		}
		if rt.RotatedAt != nil {
			return reuseDetected(tx, rt.FamilyID)
		}
		// 与换码路径对称：客户端行必须存在且仍注册 refresh_token，否则旧
		// refresh 不能在能力被收回后继续无限续期。
		client, err := s.repo.FindClientTx(tx, req.ClientID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return oauthGrantError("invalid_grant", "client is no longer registered")
			}
			return err
		}
		if !ClientAllowsRefreshToken(client) {
			return oauthGrantError("invalid_grant", "client is not registered for refresh tokens")
		}
		if rt.RevokedAt != nil {
			return oauthGrantError("invalid_grant", "refresh token has been revoked")
		}
		if time.Now().After(rt.ExpiresAt) {
			return oauthGrantError("invalid_grant", "refresh token has expired")
		}
		requestedScope, err := ParseOAuthScope(req.Scope)
		if err != nil {
			return oauthGrantError("invalid_scope", "requested scope is not a valid project scope")
		}
		if requestedScope != "" && !ScopeSubset(rt.Scope, requestedScope) {
			return oauthGrantError("invalid_scope", "requested scope exceeds the grant")
		}

		// 改密联动：版本已推进的 refresh 直接失败（吊销也由改密事务完成，
		// 这里是双保险，覆盖吊销扫描尚未触达的窗口）。
		var user model.User
		if err := tx.Where("id = ?", rt.UserID).First(&user).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return oauthGrantError("invalid_grant", "user not found")
			}
			return err
		}
		if user.TokenVersion != rt.TokenVersion {
			return oauthGrantError("invalid_grant", "user credentials have changed, please reauthorize")
		}

		// 轮换栅栏：旧行已被并发轮换/吊销则整体中止；并发抢先时同样按重用
		// 撤销家族（本事务不产生新行）。
		if err := ctx.Err(); err != nil {
			return err
		}
		rotated, err := s.repo.MarkRefreshTokenRotatedTx(tx, rt.ID)
		if err != nil {
			return err
		}
		if !rotated {
			return reuseDetected(tx, rt.FamilyID)
		}

		// 请求 scope 只决定新 access；新 refresh 始终保留旧 grant scope。
		accessScope := rt.Scope
		if requestedScope != "" {
			accessScope = requestedScope
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		pair, err = issueTokenPairTx(tx, s.repo, &tokenIssue{
			UserID:          rt.UserID,
			ClientID:        rt.ClientID,
			AuthorizationID: rt.AuthorizationID,
			FamilyID:        rt.FamilyID,
			Resource:        rt.Resource,
			AccessScope:     accessScope,
			TokenVersion:    user.TokenVersion,
		}, &refreshIssue{GrantScope: rt.Scope})
		if err != nil {
			return err
		}
		// 提交前最后一道栅栏：客户端在等待连接/写入期间已超时的请求，不允许
		// 再事后提交轮换。
		return ctx.Err()
	})
	if err != nil {
		if _, ok := AsOAuthGrant(err); ok {
			return nil, err
		}
		// 取消/到期与锁重试耗尽是技术故障：父请求取消原样上抛（handler 不
		// 写响应），预算耗尽与锁耗尽折成 temporarily_unavailable。
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.logRefreshUnavailable(ctx, "budget", "budget_exceeded", started)
			}
			return nil, oauthRefreshCtxError(ctx)
		}
		if errors.Is(err, repository.ErrOAuthTxRetryExhausted) {
			s.logRefreshUnavailable(ctx, "lock_retry", "temporary", started)
			return nil, oauthRefreshUnavailable(err)
		}
		// 未识别的内部故障：同样留一条不可用日志，否则 500 在线上没有任何排查
		// 线索（本单要解决的正是这类无证据的刷新故障）。不记底层错误文本。
		s.logRefreshUnavailable(ctx, "tx", "internal", started)
		return nil, oauthGrantError("server_error", "internal error")
	}
	if reusedFamily != "" {
		s.log(ctx).Warn("OAuth 刷新令牌重用，已撤销对应令牌家族",
			slog.String("family_id", reusedFamily),
		)
		return nil, oauthGrantError("invalid_grant", "refresh token has already been used")
	}

	s.log(ctx).Info("OAuth 令牌轮换（refresh_token）",
		slog.String("client_id", req.ClientID),
	)
	return pair, nil
}

// oauthRefreshCtxError 把 ctx 故障折成刷新路径的返回错误：预算到期是
// temporarily_unavailable（保留 DeadlineExceeded 错误链），父请求取消
// （Canceled）原样返回交由 handler 判定不写响应。
func oauthRefreshCtxError(ctx context.Context) error {
	err := ctx.Err()
	if errors.Is(err, context.DeadlineExceeded) {
		return oauthRefreshUnavailable(err)
	}
	return err
}

// oauthRefreshUnavailable 把技术故障包成「OAuth 服务暂时不可用」（41204），
// 保留底层错误链但不外泄到协议响应。
func oauthRefreshUnavailable(cause error) error {
	return errs.Wrap(errs.ErrOAuthTemporarilyUnavailable.Code,
		errs.ErrOAuthTemporarilyUnavailable.Message, cause)
}

// logRefreshUnavailable 记录暂时不可用的阶段、耗时与错误类别（kind 由调用点
// 按自身语义给出）；不记令牌、表单或响应体。
func (s *OAuthService) logRefreshUnavailable(ctx context.Context, stage, kind string, started time.Time) {
	s.log(ctx).Warn("OAuth 刷新暂时不可用",
		slog.String("stage", stage),
		slog.Duration("elapsed", time.Since(started)),
		slog.String("error_kind", kind),
	)
}
