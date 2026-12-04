package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/pkg/selflog"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// OAuth 2.1 授权服务（INT-222）：Fast Ship 作为授权服务器 + 资源服务器元数据，
// 面向 MCP 资源 {PublicURL}/mcp。协议细节与令牌族见 docs/internal/oauth-mcp.md。

const (
	// OAuthAccessTokenPrefix MCP access token 前缀（fsm_），有效期 1 小时。
	OAuthAccessTokenPrefix = "fsm_"
	// OAuthRefreshTokenPrefix OAuth refresh token 前缀（fsn_），有效期 30 天。
	OAuthRefreshTokenPrefix = "fsn_"

	oauthAccessTokenTTL  = time.Hour
	oauthRefreshTokenTTL = 30 * 24 * time.Hour
	oauthCodeTTL         = 10 * time.Minute

	// OAuthResourcePath MCP 资源路径；资源标识 = PublicURL + 此路径。
	OAuthResourcePath = "/mcp"

	// OAuthChallengeMethodS256 唯一接受的 PKCE 方法（RFC 7636 / OAuth 2.1）。
	OAuthChallengeMethodS256 = "S256"
)

// OAuth scope 编码：project:<uuid>:read 与 project:<uuid>:write（write 隐含
// read）。授权页提交选中的项目集合 + 全局读写档，服务端据此算出 scope 串。
func BuildOAuthScopes(projectIDs []string, write bool) string {
	seen := make(map[string]bool, len(projectIDs))
	scopes := make([]string, 0, len(projectIDs))
	for _, id := range projectIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if write {
			scopes = append(scopes, "project:"+id+":write")
		} else {
			scopes = append(scopes, "project:"+id+":read")
		}
	}
	sort.Strings(scopes)
	return strings.Join(scopes, " ")
}

// scopeSet 把 scope 串拆成集合。
func scopeSet(scopes string) map[string]bool {
	set := make(map[string]bool)
	for _, s := range strings.Fields(scopes) {
		set[s] = true
	}
	return set
}

// ScopeHasRead 校验 scope 集合是否含项目读权限（write 隐含 read）。
func ScopeHasRead(scopes, projectID string) bool {
	set := scopeSet(scopes)
	return set["project:"+projectID+":read"] || set["project:"+projectID+":write"]
}

// ScopeHasWrite 校验 scope 集合是否含项目写权限。
func ScopeHasWrite(scopes, projectID string) bool {
	return scopeSet(scopes)["project:"+projectID+":write"]
}

// ScopeSubset 校验 requested 是否不超出 granted。write 隐含 read：持有
// :write 的客户端请求只读 scope（RFC 6749 §6 降权）不算越界。
func ScopeSubset(granted, requested string) bool {
	grantedSet := scopeSet(granted)
	for s := range scopeSet(requested) {
		if grantedSet[s] {
			continue
		}
		// :read 未直接授予时，看同项目 :write 是否在授权内。
		if strings.HasSuffix(s, ":read") && grantedSet[strings.TrimSuffix(s, ":read")+":write"] {
			continue
		}
		return false
	}
	return true
}

// OAuthServiceOptions OAuthService 的可选依赖。
type OAuthServiceOptions struct {
	// PublicURL 部署公开基址来源（INT-129）。为空时发现端点返回空 base。
	PublicURL PublicURLSource
	// Secret 签名同意上下文用的密钥（来自 JWT secret）：独立用途派生，
	// 不回退到任何客户端可控制的输入。
	Secret string
	Logger *slog.Logger
}

type OAuthService struct {
	repo        *repository.OAuthRepository
	userRepo    *repository.UserRepository
	projectRepo *repository.ProjectRepository
	authService *AuthService
	publicURL   PublicURLSource
	secret      string
	logger      *slog.Logger
}

func NewOAuthService(repo *repository.OAuthRepository, userRepo *repository.UserRepository, projectRepo *repository.ProjectRepository, authService *AuthService, opts OAuthServiceOptions) *OAuthService {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &OAuthService{
		repo:        repo,
		userRepo:    userRepo,
		projectRepo: projectRepo,
		authService: authService,
		publicURL:   opts.PublicURL,
		secret:      opts.Secret,
		logger:      logger,
	}
}

func (s *OAuthService) log(ctx context.Context) *slog.Logger {
	l := selflog.LoggerOr(ctx, s.logger)
	if selflog.LoggerFromContext(ctx) != nil {
		return l.With(slog.String("module", "oauth"))
	}
	return l
}

// BaseURL 部署公开基址（去尾斜杠）。为空表示尚未配置 public_url。
func (s *OAuthService) BaseURL(ctx context.Context) string {
	if s.publicURL == nil {
		return ""
	}
	return strings.TrimRight(s.publicURL.PublicURL(ctx), "/")
}

// RevokeAllForUserTx 改密联动：在改密事务里吊销该用户全部 OAuth 授权与
// access/refresh 令牌。authService.UpdatePassword 经钩子调用它。
func (s *OAuthService) RevokeAllForUserTx(tx *gorm.DB, userID string) error {
	return s.repo.RevokeAllForUserTx(tx, userID)
}

// ---- PKCE ----

// ValidateCodeChallenge 校验 S256 challenge：必须是规范的 43 位无填充
// Base64URL（SHA-256 摘要固定 32 字节 = 43 字符），不接受其他长度。
func ValidateCodeChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	return err == nil && len(decoded) == sha256.Size
}

// ValidateCodeVerifier 校验 code_verifier：RFC 7636 §4.1 的 43-128 位
// unreserved 字符（ALPHA / DIGIT / "-" / "." / "_" / "~"）。
func ValidateCodeVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, r := range verifier {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-', r == '.', r == '_', r == '~':
		default:
			return false
		}
	}
	return true
}

// VerifyPKCE 常数时间比较 BASE64URL(SHA256(verifier)) 与 challenge。
func VerifyPKCE(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// ---- 授权端点 ----

// OAuthAuthorizePreview GET /api/oauth/authorize 的投影：当前账号（授权页
// 需展示身份，防共享电脑误授权）、客户端名、该用户项目清单与（客户端显式
// 请求时）固定权限集。
type OAuthAuthorizePreview struct {
	Username   string               `json:"username"`
	Email      string               `json:"email"`
	ClientName string               `json:"client_name"`
	Projects   []OAuthProjectOption `json:"projects"`
	// Scopes 是客户端显式请求的规范 scope 列表；非空时 ScopeLocked=true，
	// 用户只能整组同意或拒绝。
	Scopes      []string `json:"scopes"`
	ScopeLocked bool     `json:"scope_locked"`
}

// OAuthProjectOption 授权页的项目候选项。
type OAuthProjectOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// FindAuthorizeClient 按 client_id 取注册客户端；不存在返回
// ErrOAuthClientNotFound（协议入口据此直接 400，不重定向）。
func (s *OAuthService) FindAuthorizeClient(clientID string) (*model.OAuthClient, error) {
	if strings.TrimSpace(clientID) == "" {
		return nil, errs.ErrInvalidParams
	}
	client, err := s.repo.FindClient(clientID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, errs.ErrOAuthClientNotFound
		}
		return nil, errs.ErrInternal
	}
	return client, nil
}

// RegisteredRedirect 报告请求的 redirect_uri 是否被该客户端注册接受（精确
// 匹配，HTTP 回环 IP 字面量允许端口不同）。
func RegisteredRedirect(client *model.OAuthClient, redirectURI string) bool {
	if strings.TrimSpace(redirectURI) == "" {
		return false
	}
	for _, uri := range RedirectURIsOf(client) {
		if RedirectURIMatches(uri, redirectURI) {
			return true
		}
	}
	return false
}

// validateScopeOwnership 校验 scope 里的每个项目都属于该用户；未知、非本人
// 项目与占位符一律 invalid_scope（统一文案，不泄露归属）。
func (s *OAuthService) validateScopeOwnership(userID, scope string) error {
	ids := OAuthScopeProjectIDs(scope)
	if len(ids) == 0 {
		return errs.ErrOAuthScopeInvalid
	}
	projects, err := s.projectRepo.ListByUser(userID)
	if err != nil {
		return errs.ErrInternal
	}
	owned := make(map[string]bool, len(projects))
	for _, p := range projects {
		owned[p.ID] = true
	}
	for _, id := range ids {
		if !owned[id] {
			return errs.ErrOAuthScopeInvalid
		}
	}
	return nil
}

// AuthorizePreview GET /api/oauth/authorize：校验签名同意上下文后返回当前
// 账号、客户端名与该用户项目清单；客户端显式请求 scope 时同时锁定该权限集。
func (s *OAuthService) AuthorizePreview(ctx context.Context, userID, consentRequest string) (*OAuthAuthorizePreview, error) {
	consent, err := s.VerifyConsentContext(ctx, consentRequest)
	if err != nil {
		return nil, err
	}
	client, err := s.repo.FindClient(consent.ClientID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrOAuthConsentRequestInvalid
		}
		return nil, errs.ErrInternal
	}
	user, err := s.userRepo.FindByID(userID)
	if err != nil {
		return nil, errs.ErrInternal
	}
	projects, err := s.projectRepo.ListByUser(userID)
	if err != nil {
		return nil, errs.ErrInternal
	}
	options := make([]OAuthProjectOption, 0, len(projects))
	for _, p := range projects {
		options = append(options, OAuthProjectOption{ID: p.ID, Name: p.Name})
	}
	scopes := make([]string, 0)
	if consent.Scope != "" {
		// 显式 scope 必须全部属于当前用户：登录后才具备归属信息。
		if err := s.validateScopeOwnership(userID, consent.Scope); err != nil {
			return nil, err
		}
		scopes = strings.Fields(consent.Scope)
	}
	return &OAuthAuthorizePreview{
		Username:    user.Username,
		Email:       user.Email,
		ClientName:  client.ClientName,
		Projects:    options,
		Scopes:      scopes,
		ScopeLocked: len(scopes) > 0,
	}, nil
}

// OAuthAuthorizeSubmit POST /api/oauth/authorize 的入参：只有签名上下文与
// 用户选择，不接受表单替换回调、scope、resource 或 PKCE。
type OAuthAuthorizeSubmit struct {
	Request    string   `json:"request"`
	ProjectIDs []string `json:"project_ids"`
	Write      bool     `json:"write"`
}

// AuthorizeSubmit 授权提交：校验签名上下文，按（显式 scope 或用户选择的
// 项目集合）在同一事务里 upsert 授权并写入授权码（10 分钟、单次使用），返回
// 带回 code/state/iss 的 redirect 地址。事务闭包内只用 tx 句柄（单连接池
// 规则，见 docs/internal/auth.md）。
func (s *OAuthService) AuthorizeSubmit(ctx context.Context, userID string, req *OAuthAuthorizeSubmit) (string, error) {
	consent, err := s.VerifyConsentContext(ctx, req.Request)
	if err != nil {
		return "", err
	}
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return "", err
	}
	client, err := s.repo.FindClient(consent.ClientID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", errs.ErrOAuthConsentRequestInvalid
		}
		return "", errs.ErrInternal
	}
	// 回调目标只认签名上下文里那个已验证的值，且必须仍是该客户端注册的地址。
	if !RegisteredRedirect(client, consent.RedirectURI) {
		return "", errs.ErrOAuthConsentRequestInvalid
	}

	var scopes string
	if consent.Scope != "" {
		// 显式 scope：用户只能整组同意或拒绝，不自动扩大为全项目写。
		if err := s.validateScopeOwnership(userID, consent.Scope); err != nil {
			return "", err
		}
		scopes = consent.Scope
	} else {
		if len(req.ProjectIDs) == 0 {
			return "", errs.ErrOAuthProjectsEmpty
		}
		owned := make(map[string]bool, len(req.ProjectIDs))
		projects, err := s.projectRepo.ListByUser(userID)
		if err != nil {
			return "", errs.ErrInternal
		}
		for _, p := range projects {
			owned[p.ID] = true
		}
		for _, id := range req.ProjectIDs {
			if !owned[strings.TrimSpace(id)] {
				return "", errs.ErrOAuthProjectsInvalid
			}
		}
		scopes = BuildOAuthScopes(req.ProjectIDs, req.Write)
		if scopes == "" {
			return "", errs.ErrOAuthProjectsEmpty
		}
	}

	now := time.Now()
	rawCode, err := randomToken()
	if err != nil {
		return "", errs.ErrInternal
	}

	err = s.repo.Transaction(func(tx *gorm.DB) error {
		authID, err := s.repo.UpsertAuthorizationTx(tx, &model.OAuthAuthorization{
			ID:        uuid.NewString(),
			UserID:    userID,
			ClientID:  client.ClientID,
			Scopes:    scopes,
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		return s.repo.CreateAuthorizationCodeTx(tx, &model.OAuthAuthorizationCode{
			ID:              uuid.NewString(),
			CodeHash:        HashApiKey(rawCode),
			UserID:          userID,
			ClientID:        client.ClientID,
			AuthorizationID: authID,
			RedirectURI:     consent.RedirectURI,
			Scope:           scopes,
			Resource:        consent.Resource,
			CodeChallenge:   consent.CodeChallenge,
			ExpiresAt:       now.Add(oauthCodeTTL),
			CreatedAt:       now,
		})
	})
	if err != nil {
		return "", errs.ErrInternal
	}

	// 只记元信息：授权码明文不落日志。
	s.log(ctx).Info("OAuth 授权码签发",
		slog.String("user_id", userID),
		slog.String("client_id", client.ClientID),
	)

	return BuildAuthorizeCallback(consent.RedirectURI, map[string]string{
		"code":  rawCode,
		"state": consent.State,
		"iss":   issuer,
	}), nil
}

// BuildAuthorizeCallback 把 OAuth 回调参数拼到 redirect_uri（保留已有 query）。
// 空值参数省略（state 缺省不补空键）；iss 由调用方显式传入。
func BuildAuthorizeCallback(redirectURI string, params map[string]string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		// 调用方只会传已验证过的注册地址；兜底不拼参数。
		return redirectURI
	}
	q := u.Query()
	// 注册回调自带的保留响应键先删掉，避免把旧 code/error/state 混进本次回调。
	for _, key := range []string{"code", "state", "error", "error_description", "error_uri", "iss"} {
		q.Del(key)
	}
	for key, value := range params {
		if value == "" {
			continue
		}
		q.Set(key, value)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// ---- Token 端点 ----

// ErrOAuthGrant RFC 协议错误：token/register 端点直接以 {error,
// error_description} 返回，不套 Fast Ship envelope。
type ErrOAuthGrant struct {
	Code        string // RFC 6749 §5.2 标准 error 码
	Description string
}

func (e *ErrOAuthGrant) Error() string { return e.Code + ": " + e.Description }

func oauthGrantError(code, description string) *ErrOAuthGrant {
	return &ErrOAuthGrant{Code: code, Description: description}
}

// AsOAuthGrant 判断错误是否为 OAuth 协议错误。
func AsOAuthGrant(err error) (*ErrOAuthGrant, bool) {
	if err == nil {
		return nil, false
	}
	g, ok := err.(*ErrOAuthGrant)
	return g, ok
}

// OAuthTokenRequest token 端点入参（handler 只从 form 解析后传入）。
type OAuthTokenRequest struct {
	GrantType    string
	ClientID     string
	Code         string
	RedirectURI  string
	CodeVerifier string
	RefreshToken string
	Scope        string
	// Resource 是 RFC 8707 资源指示器：省略兼容并绑定唯一资源，显式值必须
	// 逐字等于规范 URI。
	Resource string
}

// randomToken 32 字节 CSPRNG → base64url（无填充，43 字符）。
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashOAuthToken 令牌哈希：与 API Key 同法 SHA-256（哈希的是去掉前缀的原文）。
func HashOAuthToken(raw string) string {
	return HashApiKey(raw)
}

// OAuthTokenPair token 端点响应（RFC 6749 §5.1）。刷新令牌按客户端注册的
// grant_types 决定是否返回。
type OAuthTokenPair struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope"`
}

// issueTokenPairTx 事务内签发 access（fsm_，1 小时）+ 可选 refresh（fsn_，
// 30 天），access/refresh 都引用同一令牌家族与资源；token_version 记签发时
// 用户当前版本快照。refresh 为 nil 时不发刷新令牌。闭包内只用 tx。
func issueTokenPairTx(tx *gorm.DB, repo *repository.OAuthRepository, tokens *tokenIssue, refresh *refreshIssue) (*OAuthTokenPair, error) {
	now := time.Now()

	rawAccess, err := randomToken()
	if err != nil {
		return nil, err
	}
	access := &model.OAuthAccessToken{
		ID:              uuid.NewString(),
		TokenHash:       HashOAuthToken(rawAccess),
		UserID:          tokens.UserID,
		ClientID:        tokens.ClientID,
		AuthorizationID: tokens.AuthorizationID,
		FamilyID:        tokens.FamilyID,
		Resource:        tokens.Resource,
		Scope:           tokens.AccessScope,
		TokenVersion:    tokens.TokenVersion,
		ExpiresAt:       now.Add(oauthAccessTokenTTL),
		CreatedAt:       now,
	}
	if err := repo.CreateAccessTokenTx(tx, access); err != nil {
		return nil, err
	}

	pair := &OAuthTokenPair{
		AccessToken: OAuthAccessTokenPrefix + rawAccess,
		TokenType:   "Bearer",
		ExpiresIn:   int(oauthAccessTokenTTL.Seconds()),
		Scope:       tokens.AccessScope,
	}
	if refresh == nil {
		return pair, nil
	}

	rawRefresh, err := randomToken()
	if err != nil {
		return nil, err
	}
	next := &model.OAuthRefreshToken{
		ID:              uuid.NewString(),
		TokenHash:       HashOAuthToken(rawRefresh),
		UserID:          tokens.UserID,
		ClientID:        tokens.ClientID,
		AuthorizationID: tokens.AuthorizationID,
		FamilyID:        tokens.FamilyID,
		Resource:        tokens.Resource,
		// 新 refresh 保留旧的 grant scope：刷新请求的 scope 只收窄新 access。
		Scope:        refresh.GrantScope,
		TokenVersion: tokens.TokenVersion,
		ExpiresAt:    now.Add(oauthRefreshTokenTTL),
		CreatedAt:    now,
	}
	if err := repo.CreateRefreshTokenTx(tx, next); err != nil {
		return nil, err
	}
	pair.RefreshToken = OAuthRefreshTokenPrefix + rawRefresh
	return pair, nil
}

// tokenIssue 一次令牌签发的公共字段。
type tokenIssue struct {
	UserID          string
	ClientID        string
	AuthorizationID string
	FamilyID        string
	Resource        string
	AccessScope     string
	TokenVersion    int
}

// refreshIssue 非 nil 时同时签发刷新令牌；GrantScope 是写进新 refresh 的
// grant scope。
type refreshIssue struct {
	GrantScope string
}

// ExchangeAuthorizationCode authorization_code 换令牌：PKCE 校验（S256、常数
// 时间比较）、redirect_uri（客户端提供了才比对，必须是当次请求的原值）、
// 资源绑定、授权码单次使用。授权码新增一行令牌家族（ID = 授权码行 ID）。
//
// 授权码被再次提交时撤销该码对应的家族并提交撤销，再回 invalid_grant。
func (s *OAuthService) ExchangeAuthorizationCode(ctx context.Context, req *OAuthTokenRequest) (*OAuthTokenPair, error) {
	if req.ClientID == "" || req.Code == "" || req.CodeVerifier == "" {
		return nil, oauthGrantError("invalid_request", "client_id, code and code_verifier are required")
	}
	if !ValidateCodeVerifier(req.CodeVerifier) {
		return nil, oauthGrantError("invalid_request", "code_verifier must be 43-128 unreserved characters")
	}
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return nil, err
	}
	canonicalResource := CanonicalResource(issuer)

	var pair *OAuthTokenPair
	// replayedCode 记录本次请求撞上了已消费的授权码（及其家族已被撤销）。
	// 撤销必须提交，所以闭包返回 nil，由外层翻成 invalid_grant。
	var replayedFamily string
	err = s.repo.TransactionWithRetry(func(tx *gorm.DB) error {
		pair, replayedFamily = nil, ""
		code, err := s.repo.FindAuthorizationCodeTx(tx, HashApiKey(req.Code))
		if err != nil {
			return oauthGrantError("invalid_grant", "authorization code is invalid")
		}
		if code.ClientID != req.ClientID {
			return oauthGrantError("invalid_grant", "authorization code does not belong to this client")
		}
		// 资源绑定先于状态判断：省略时取当前规范 URI，再与码里记录的受众逐字
		// 比对。issuer 变更（public_url 改动）后旧码/旧令牌不再可兑。旧实现
		// 签发（resource 为空）的码无法证明受众，按无效授权拒绝。
		effectiveResource := req.Resource
		if effectiveResource == "" {
			effectiveResource = canonicalResource
		} else if effectiveResource != canonicalResource {
			return oauthGrantError("invalid_target", "unknown resource")
		}
		if code.Resource == "" {
			return oauthGrantError("invalid_grant", "authorization code is invalid")
		}
		if effectiveResource != code.Resource {
			return oauthGrantError("invalid_target", "unknown resource")
		}
		if time.Now().After(code.ExpiresAt) {
			return oauthGrantError("invalid_grant", "authorization code has expired")
		}
		if req.RedirectURI != "" && req.RedirectURI != code.RedirectURI {
			return oauthGrantError("invalid_grant", "redirect_uri does not match the authorization request")
		}
		// PKCE 先于重用判定：只有证明自己持有 verifier 的调用方才能触发家族
		// 撤销，否则泄露的旧码可被用来 DoS 有效令牌。
		if !VerifyPKCE(req.CodeVerifier, code.CodeChallenge) {
			return oauthGrantError("invalid_grant", "PKCE verification failed")
		}
		if code.UsedAt != nil {
			if err := s.repo.RevokeTokenFamilyTx(tx, code.ID, time.Now()); err != nil {
				return err
			}
			replayedFamily = code.ID
			return nil
		}
		// 单次使用栅栏：原子置 used_at；并发下另一次已消费则同样按重用处理。
		consumed, err := s.repo.ConsumeAuthorizationCodeTx(tx, code.ID)
		if err != nil {
			return err
		}
		if !consumed {
			if err := s.repo.RevokeTokenFamilyTx(tx, code.ID, time.Now()); err != nil {
				return err
			}
			replayedFamily = code.ID
			return nil
		}
		// 授权被吊销即拒绝（吊销授权时令牌全量吊销，但未消费的码还躺在表里）。
		var auth model.OAuthAuthorization
		if err := tx.Where("id = ? AND revoked_at IS NULL", code.AuthorizationID).First(&auth).Error; err != nil {
			return oauthGrantError("invalid_grant", "authorization has been revoked")
		}
		// 用户版本在事务内读：改密并发的全量吊销先提交时这里读到新版本，
		// 签发仍会成功但快照是新版（access 校验按当前版本比对，不受影响）。
		var user model.User
		if err := tx.Where("id = ?", code.UserID).First(&user).Error; err != nil {
			return oauthGrantError("invalid_grant", "user not found")
		}
		// 只有注册了 refresh_token 的客户端才拿到刷新令牌；客户端行缺失或库
		// 读取失败都不能静默降级成「不注册 refresh」。
		client, err := s.repo.FindClientTx(tx, code.ClientID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return oauthGrantError("invalid_grant", "client is no longer registered")
			}
			return err
		}
		var refresh *refreshIssue
		if ClientAllowsRefreshToken(client) {
			refresh = &refreshIssue{GrantScope: code.Scope}
		}
		pair, err = issueTokenPairTx(tx, s.repo, &tokenIssue{
			UserID:          user.ID,
			ClientID:        code.ClientID,
			AuthorizationID: auth.ID,
			FamilyID:        code.ID,
			Resource:        code.Resource,
			AccessScope:     code.Scope,
			TokenVersion:    user.TokenVersion,
		}, refresh)
		return err
	})
	if err != nil {
		if _, ok := AsOAuthGrant(err); ok {
			return nil, err
		}
		return nil, oauthGrantError("server_error", "internal error")
	}
	if replayedFamily != "" {
		s.log(ctx).Warn("OAuth 授权码重用，已撤销对应令牌家族",
			slog.String("family_id", replayedFamily),
		)
		return nil, oauthGrantError("invalid_grant", "authorization code has already been used")
	}

	// 只记元信息：令牌与授权码明文不落日志。
	s.log(ctx).Info("OAuth 令牌签发（authorization_code）",
		slog.String("client_id", req.ClientID),
	)
	return pair, nil
}

// RefreshToken refresh_token 轮换：校验客户端、资源、未吊销未过期、请求
// scope 不超出 grant、用户 token_version 未变（改密即拒）。
//
// 正常刷新在同一事务内条件标记旧行已轮换并创建后继（新 access 按请求收窄，
// 新 refresh 保留旧 grant scope）。已轮换令牌被再次提交（含并发）时先提交
// 家族撤销，再回 invalid_grant。
func (s *OAuthService) RefreshToken(ctx context.Context, req *OAuthTokenRequest) (*OAuthTokenPair, error) {
	if req.ClientID == "" || req.RefreshToken == "" {
		return nil, oauthGrantError("invalid_request", "client_id and refresh_token are required")
	}
	raw := strings.TrimPrefix(req.RefreshToken, OAuthRefreshTokenPrefix)
	issuer, err := s.Issuer(ctx)
	if err != nil {
		return nil, err
	}
	canonicalResource := CanonicalResource(issuer)

	var pair *OAuthTokenPair
	var reusedFamily string
	err = s.repo.TransactionWithRetry(func(tx *gorm.DB) error {
		pair, reusedFamily = nil, ""
		// 已轮换/已吊销的行也要读到（不过滤状态），才能识别重用。
		rt, err := s.repo.FindRefreshTokenByHashTx(tx, HashOAuthToken(raw))
		if err != nil {
			return oauthGrantError("invalid_grant", "refresh token is invalid")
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
			if err := s.repo.RevokeTokenFamilyTx(tx, rt.FamilyID, time.Now()); err != nil {
				return err
			}
			reusedFamily = rt.FamilyID
			return nil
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
			return oauthGrantError("invalid_grant", "user not found")
		}
		if user.TokenVersion != rt.TokenVersion {
			return oauthGrantError("invalid_grant", "user credentials have changed, please reauthorize")
		}

		// 轮换栅栏：旧行已被并发轮换/吊销则整体中止；并发抢先时同样按重用
		// 撤销家族（本事务不产生新行）。
		rotated, err := s.repo.MarkRefreshTokenRotatedTx(tx, rt.ID)
		if err != nil {
			return err
		}
		if !rotated {
			if err := s.repo.RevokeTokenFamilyTx(tx, rt.FamilyID, time.Now()); err != nil {
				return err
			}
			reusedFamily = rt.FamilyID
			return nil
		}

		// 请求 scope 只决定新 access；新 refresh 始终保留旧 grant scope。
		accessScope := rt.Scope
		if requestedScope != "" {
			accessScope = requestedScope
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
		return err
	})
	if err != nil {
		if _, ok := AsOAuthGrant(err); ok {
			return nil, err
		}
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

// ValidateAccessToken 资源服务器访问令牌校验：哈希命中、未吊销未过期
// （FindAccessTokenByHash 已过滤被撤销家族的行）、用户 token_version 仍是
// 签发快照。供 /mcp 中间件使用。
func (s *OAuthService) ValidateAccessToken(ctx context.Context, rawToken string) (*OAuthAccessTokenInfo, error) {
	raw := strings.TrimPrefix(rawToken, OAuthAccessTokenPrefix)
	token, err := s.repo.FindAccessTokenByHash(HashOAuthToken(raw))
	if err != nil {
		return nil, errs.ErrTokenInvalid
	}
	if s.authService != nil {
		current, err := s.authService.IsTokenVersionCurrent(token.UserID, int64(token.TokenVersion))
		if err != nil || !current {
			return nil, errs.ErrTokenInvalid
		}
	}
	return &OAuthAccessTokenInfo{
		UserID:          token.UserID,
		ClientID:        token.ClientID,
		AuthorizationID: token.AuthorizationID,
		FamilyID:        token.FamilyID,
		Resource:        token.Resource,
		Scopes:          token.Scope,
		TokenVersion:    token.TokenVersion,
		ExpiresAt:       token.ExpiresAt,
	}, nil
}

// OAuthAccessTokenInfo ValidateAccessToken 的返回投影。
type OAuthAccessTokenInfo struct {
	UserID          string
	ClientID        string
	AuthorizationID string
	FamilyID        string
	Resource        string
	Scopes          string
	TokenVersion    int
	ExpiresAt       time.Time
}

// ---- 授权管理 API ----

// OAuthAuthorizationView GET /api/oauth/authorizations 的条目投影。
type OAuthAuthorizationView struct {
	ID         string `json:"id"`
	ClientName string `json:"client_name"`
	Scopes     string `json:"scopes"`
	CreatedAt  string `json:"created_at"`
}

// ListAuthorizations 本人的未吊销授权清单（client 名、scope、created_at、id）。
func (s *OAuthService) ListAuthorizations(userID string) ([]OAuthAuthorizationView, error) {
	rows, err := s.repo.ListAuthorizations(userID)
	if err != nil {
		return nil, errs.ErrInternal
	}
	views := make([]OAuthAuthorizationView, 0, len(rows))
	for _, row := range rows {
		views = append(views, OAuthAuthorizationView{
			ID:         row.ID,
			ClientName: row.ClientName,
			Scopes:     row.Scopes,
			CreatedAt:  row.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return views, nil
}

// RevokeAuthorization 吊销本人的授权 + 该授权下全部令牌（即时生效）。
// 非本人或不存在的 id 返回 ErrOAuthAuthorizationNotFound。
func (s *OAuthService) RevokeAuthorization(ctx context.Context, id, userID string) error {
	hit, err := s.repo.RevokeAuthorization(id, userID)
	if err != nil {
		return errs.ErrInternal
	}
	if !hit {
		return errs.ErrOAuthAuthorizationNotFound
	}
	s.log(ctx).Info("OAuth 授权吊销",
		slog.String("user_id", userID),
		slog.String("authorization_id", id),
	)
	return nil
}
