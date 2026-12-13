package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// OAuth 2.1 授权服务（INT-222）service 层测试：PKCE、授权码单次使用与过期、
// refresh 轮换栅栏与改密拒刷、scope 编码、吊销即时生效、改密联动吊销。

// staticPublicURL 测试用部署公开基址（严格读取同值、不碰数据库）。
type staticPublicURL string

func (s staticPublicURL) PublicURL(context.Context) string { return string(s) }

func (s staticPublicURL) PublicURLStrict(context.Context) (string, error) {
	return string(s), nil
}

type oauthTestServices struct {
	db          *gorm.DB
	dsn         string
	cfg         *config.Config
	authService *AuthService
	oauth       *OAuthService
	oauthRepo   *repository.OAuthRepository
}

func setupOAuthTestServices(t *testing.T) *oauthTestServices {
	t.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	return buildOAuthTestServices(t, dsn)
}

// setupOAuthTestServicesFileDB 文件库变体：锁竞争测试需要真实文件 + WAL——
// 共享缓存内存库的 SQLITE_LOCKED 走 unlock_notify 永久等待，不会产生可重试
// 错误；取消回滚测试同样用它——共享缓存内存库没有保活连接，取消事务时
// database/sql 的 Tx.awaitDone 若先于显式回滚结束，唯一连接被丢弃、库随之
// 消失，后续断言会面对空库。busy_timeout 调小让锁错误快速浮出。
func setupOAuthTestServicesFileDB(t *testing.T) *oauthTestServices {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "oauth-lock.db") +
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(50)"
	return buildOAuthTestServices(t, dsn)
}

func buildOAuthTestServices(t *testing.T, dsn string) *oauthTestServices {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	cleanupTestDB(t, db)

	if err := db.AutoMigrate(
		&model.User{},
		&model.JWTBlacklist{},
		&model.RefreshToken{},
		&model.Project{},
		&model.DeploymentSettings{},
		&model.OAuthClient{},
		&model.OAuthAuthorization{},
		&model.OAuthAuthorizationCode{},
		&model.OAuthAccessToken{},
		&model.OAuthRefreshToken{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	cfg := &config.Config{
		JWT: config.JWTConfig{
			Secret:             "test-secret",
			ExpireHours:        24,
			RefreshExpireHours: 72,
		},
	}

	userRepo := repository.NewUserRepository(db)
	jwtBlacklistRepo := repository.NewJWTBlacklistRepository(db)
	refreshTokenRepo := repository.NewRefreshTokenRepository(db)
	oauthRepo := repository.NewOAuthRepository(db)
	authService := NewAuthService(userRepo, jwtBlacklistRepo, refreshTokenRepo, cfg, nil)
	oauthService := NewOAuthService(oauthRepo, userRepo, repository.NewProjectRepository(db), authService, OAuthServiceOptions{
		PublicURL: staticPublicURL("https://fs.example.com"),
		Secret:    "test-secret",
	})

	return &oauthTestServices{
		db:          db,
		dsn:         dsn,
		cfg:         cfg,
		authService: authService,
		oauth:       oauthService,
		oauthRepo:   oauthRepo,
	}
}

func (s *oauthTestServices) createClient(t *testing.T) *model.OAuthClient {
	t.Helper()
	client, err := s.oauth.RegisterClient(context.Background(), "测试客户端", []string{"https://client.example.com/cb", "http://127.0.0.1:8931/cb"}, nil, []string{"authorization_code", "refresh_token"}, "")
	if err != nil {
		t.Fatalf("register client: %v", err)
	}
	return client
}

// pkcePair 生成合法的 verifier/challenge 对（S256）。
func pkcePair() (verifier, challenge string) {
	verifier = strings.Repeat("k", 64)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// consentRequest 签发一份同意上下文（scope 为空表示交互选择）。
func (s *oauthTestServices) consentRequest(t *testing.T, clientID, redirectURI, challenge, state, scope string) string {
	t.Helper()
	consent, err := s.oauth.SignConsentContext(&OAuthConsentContext{
		Issuer:              "https://fs.example.com",
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		CodeChallenge:       challenge,
		CodeChallengeMethod: OAuthChallengeMethodS256,
		State:               state,
		Scope:               scope,
		Resource:            "https://fs.example.com/mcp",
	})
	if err != nil {
		t.Fatalf("sign consent: %v", err)
	}
	return consent
}

func (s *oauthTestServices) authorize(t *testing.T, userID string, client *model.OAuthClient, projectID string, write bool, verifier string) string {
	t.Helper()
	_, challenge := pkcePairFor(verifier)
	redirect, err := s.oauth.AuthorizeSubmit(context.Background(), userID, &OAuthAuthorizeSubmit{
		Request:    s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "st123", ""),
		ProjectIDs: []string{projectID},
		Write:      write,
	})
	if err != nil {
		t.Fatalf("authorize submit: %v", err)
	}
	// 从 redirect 里拆出 code。
	code := redirect
	if i := strings.Index(redirect, "code="); i >= 0 {
		code = redirect[i+len("code="):]
		if j := strings.Index(code, "&"); j >= 0 {
			code = code[:j]
		}
	}
	return code
}

func pkcePairFor(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// createOAuthTestProject 建一个不带 GitHub token 引用的项目（避免测试库建
// user_github_tokens 表）。
func createOAuthTestProject(t *testing.T, db *gorm.DB, userID string) *model.Project {
	t.Helper()
	return createTestProject(t, db, userID, func(p *model.Project) {
		p.PublicGitHubTokenID = ""
		p.CodeGitHubTokenID = ""
	})
}

func (s *oauthTestServices) exchange(t *testing.T, clientID, code, redirectURI, verifier string) (*OAuthTokenPair, error) {
	t.Helper()
	return s.oauth.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		GrantType:    "authorization_code",
		ClientID:     clientID,
		Code:         code,
		RedirectURI:  redirectURI,
		CodeVerifier: verifier,
	})
}

func TestOAuthScopeEncoding(t *testing.T) {
	// write 只落 write 条目（write 隐含 read）；排序保证幂等。
	got := BuildOAuthScopes([]string{"b-id", "a-id", "a-id", ""}, true)
	if got != "project:a-id:write project:b-id:write" {
		t.Fatalf("unexpected write scopes: %q", got)
	}
	readOnly := BuildOAuthScopes([]string{"a-id"}, false)
	if readOnly != "project:a-id:read" {
		t.Fatalf("unexpected read scopes: %q", readOnly)
	}
	// write 隐含 read；read 不含 write。
	if !ScopeHasRead("project:a-id:write", "a-id") || ScopeHasWrite("project:a-id:read", "a-id") {
		t.Fatalf("write implies read broken")
	}
	if ScopeHasRead("project:b-id:read", "a-id") {
		t.Fatalf("scope 越权：其他项目不应命中")
	}
	if !ScopeSubset("p1:read p2:read", "p1:read") || ScopeSubset("p1:read", "p1:read p2:read") {
		t.Fatalf("scope subset 判断错误")
	}
}

func TestOAuthValidateRedirectURI(t *testing.T) {
	valid := []string{
		"https://client.example.com/cb",
		"https://client.example.com:8443/cb",
		"http://127.0.0.1:8080/callback",
		"http://localhost:3000/cb",
		"http://[::1]:9000/cb",
	}
	for _, uri := range valid {
		if !ValidateRedirectURI(uri) {
			t.Fatalf("应放行 %s", uri)
		}
	}
	invalid := []string{
		"http://client.example.com/cb",            // 非回环 http
		"https://client.example.com/cb#frag",      // fragment
		"https://client.example.com/cb#",          // 空 fragment 分隔符
		"https://client.example.com/cb?route=a;b", // query 无法无损解析
		"ftp://client.example.com",
		"https:///no-host",
		"not a url",
	}
	for _, uri := range invalid {
		if ValidateRedirectURI(uri) {
			t.Fatalf("应拒绝 %s", uri)
		}
	}
}

func TestOAuthPKCEVerify(t *testing.T) {
	verifier, challenge := pkcePair()
	if !VerifyPKCE(verifier, challenge) {
		t.Fatalf("正确 verifier 应通过")
	}
	if VerifyPKCE(strings.Repeat("x", 64), challenge) {
		t.Fatalf("错误 verifier 应拒绝")
	}
	if ValidateCodeChallenge("too-short") || ValidateCodeChallenge(strings.Repeat("*", 64)) {
		t.Fatalf("非法 base64url / 过短 challenge 应拒绝")
	}
	if !ValidateCodeChallenge(challenge) {
		t.Fatalf("合法 challenge 应通过")
	}
}

// 完整授权码流程：PKCE 正确 verifier 通过；错误 verifier 拒绝。
func TestOAuthAuthorizationCodePKCE(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)

	verifier, challenge := pkcePair()
	redirect, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
		Request:    s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "", ""),
		ProjectIDs: []string{project.ID},
		Write:      true,
	})
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if !strings.Contains(redirect, "code=") {
		t.Fatalf("redirect 应携带 code: %s", redirect)
	}
	code := redirect[strings.Index(redirect, "code=")+len("code="):]
	if i := strings.Index(code, "&"); i >= 0 {
		code = code[:i]
	}

	// 错误 verifier：拒绝且码不被消费（修好后仍可用）。
	if _, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", strings.Repeat("x", 64)); err == nil {
		t.Fatalf("错误 verifier 应拒绝")
	}
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("正确 verifier 应通过: %v", err)
	}
	if !strings.HasPrefix(pair.AccessToken, "fsm_") || !strings.HasPrefix(pair.RefreshToken, "fsn_") {
		t.Fatalf("令牌前缀错误: %s", pair.AccessToken[:4])
	}
	if pair.ExpiresIn != 3600 || pair.TokenType != "Bearer" || pair.Scope != "project:"+project.ID+":write" {
		t.Fatalf("token 响应形状错误: %+v", pair)
	}

	info, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken)
	if err != nil {
		t.Fatalf("validate access: %v", err)
	}
	if info.UserID != user.ID || info.ClientID != client.ClientID || !ScopeHasWrite(info.Scopes, project.ID) {
		t.Fatalf("access info 错误: %+v", info)
	}
}

// 授权码单次使用与过期。
func TestOAuthCodeSingleUseAndExpiry(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, challenge := pkcePair()

	code := s.authorizeWith(t, user.ID, client, "https://client.example.com/cb", challenge, []string{project.ID}, false)

	// 第一次兑换成功。
	if _, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier); err != nil {
		t.Fatalf("first exchange: %v", err)
	}
	// 重放：invalid_grant。
	_, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err == nil {
		t.Fatalf("重放应拒绝")
	}
	if grant, ok := AsOAuthGrant(err); !ok || grant.Code != "invalid_grant" {
		t.Fatalf("重放应 invalid_grant，得到 %v", err)
	}

	// 过期：直接造一条已过期码。
	rawExpired := strings.Repeat("e", 43)
	expired := &model.OAuthAuthorizationCode{
		ID:              uuid.NewString(),
		CodeHash:        HashApiKey(rawExpired),
		UserID:          user.ID,
		ClientID:        client.ClientID,
		AuthorizationID: "auth-x",
		RedirectURI:     "https://client.example.com/cb",
		Scope:           "project:proj-1:read",
		Resource:        "https://fs.example.com/mcp",
		CodeChallenge:   challenge,
		ExpiresAt:       time.Now().Add(-time.Minute),
		CreatedAt:       time.Now(),
	}
	if err := s.db.Create(expired).Error; err != nil {
		t.Fatalf("seed expired code: %v", err)
	}
	if _, err := s.exchange(t, client.ClientID, rawExpired, "https://client.example.com/cb", verifier); err == nil {
		t.Fatalf("过期码应拒绝")
	}
}

func (s *oauthTestServices) authorizeWith(t *testing.T, userID string, client *model.OAuthClient, redirectURI, challenge string, projects []string, write bool) string {
	t.Helper()
	redirect, err := s.oauth.AuthorizeSubmit(context.Background(), userID, &OAuthAuthorizeSubmit{
		Request:    s.consentRequest(t, client.ClientID, redirectURI, challenge, "", ""),
		ProjectIDs: projects,
		Write:      write,
	})
	if err != nil {
		t.Fatalf("authorize submit: %v", err)
	}
	code := redirect[strings.Index(redirect, "code=")+len("code="):]
	if i := strings.Index(code, "&"); i >= 0 {
		code = code[:i]
	}
	if i := strings.Index(code, "&"); i >= 0 {
		code = code[:i]
	}
	return code
}

// refresh 轮换：旧 token 一次性；再刷被并发轮换抢先后拒绝（栅栏）。
func TestOAuthRefreshRotationFence(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}

	refresh := func() (*OAuthTokenPair, error) {
		return s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
			GrantType:    "refresh_token",
			ClientID:     client.ClientID,
			RefreshToken: pair.RefreshToken,
		})
	}

	next, err := refresh()
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !strings.HasPrefix(next.AccessToken, "fsm_") || !strings.HasPrefix(next.RefreshToken, "fsn_") {
		t.Fatalf("轮换令牌前缀错误")
	}

	// 旧 refresh 已被轮换吊销：重放拒绝。
	if _, err := refresh(); err == nil {
		t.Fatalf("旧 refresh 重放应拒绝")
	}

	// 错误 client_id 拒绝。
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: "wrong-client", RefreshToken: next.RefreshToken,
	}); err == nil {
		t.Fatalf("client 不匹配应拒绝")
	}
}

func appErrCode(t *testing.T, err error) int {
	t.Helper()
	var appErr *errs.AppError
	if errors.As(err, &appErr) {
		return appErr.Code
	}
	t.Fatalf("非 AppError：%v", err)
	return 0
}

// 改密后：access 校验失败（token_version 快照比对），refresh 直接失败。
func TestOAuthPasswordChangeInvalidatesTokens(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}

	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err != nil {
		t.Fatalf("改密前 access 应有效: %v", err)
	}

	// 预置真实 bcrypt 哈希，让改密走通（含 OAuth 联动吊销）。
	hashed, err := bcrypt.GenerateFromPassword([]byte("old-pass"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if err := s.db.Model(&model.User{}).Where("id = ?", user.ID).Update("password_hash", string(hashed)).Error; err != nil {
		t.Fatalf("seed hash: %v", err)
	}
	if _, err := s.authService.UpdatePassword(context.Background(), user.ID, &UpdatePasswordRequest{OldPassword: "old-pass", NewPassword: "new-pass"}); err != nil {
		t.Fatalf("update password: %v", err)
	}

	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err == nil {
		t.Fatalf("改密后 access 应立即失效")
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("改密后 refresh 应失败")
	}
}

// 授权吊销即时生效：吊销授权后 access 校验失败、refresh 失败、码不可兑换。
func TestOAuthRevokeAuthorizationImmediate(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)

	authRows, err := s.oauth.ListAuthorizations(user.ID)
	if err != nil || len(authRows) != 1 {
		t.Fatalf("list authorizations: %v %v", authRows, err)
	}

	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}

	// 未吊销：校验通过。
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err != nil {
		t.Fatalf("吊销前 access 应有效: %v", err)
	}

	// 非本人 id：40437。
	if err := s.oauth.RevokeAuthorization(context.Background(), authRows[0].ID, "someone-else"); err == nil || appErrCode(t, err) != errs.ErrOAuthAuthorizationNotFound.Code {
		t.Fatalf("非本人吊销应 40437，得到 %v", err)
	}

	if err := s.oauth.RevokeAuthorization(context.Background(), authRows[0].ID, user.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err == nil {
		t.Fatalf("吊销后 access 应立即失效")
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("吊销后 refresh 应失败")
	}
	if views, _ := s.oauth.ListAuthorizations(user.ID); len(views) != 0 {
		t.Fatalf("吊销后清单应为空")
	}
}

// 授权提交：project_ids 必须属于该用户；重授权覆盖 scope（read → write）。
func TestOAuthAuthorizeProjectOwnershipAndRescope(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	client := s.createClient(t)
	_, challenge := pkcePair()

	// 未选项目：拒绝。
	if _, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
		Request: s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "", ""),
	}); err == nil {
		t.Fatalf("空 project_ids 应拒绝")
	}

	// 不属于该用户的项目：拒绝。
	if _, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
		Request:    s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "", ""),
		ProjectIDs: []string{"not-mine"},
	}); err == nil {
		t.Fatalf("非本人项目应拒绝")
	}

	project := createOAuthTestProject(t, s.db, user.ID)

	// 先 read 后 write：同一授权行覆盖 scope。
	for i, write := range []bool{false, true} {
		want := "project:" + project.ID + ":read"
		if write {
			want = "project:" + project.ID + ":write"
		}
		redirect, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
			Request:    s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "xyz", ""),
			ProjectIDs: []string{project.ID}, Write: write,
		})
		if err != nil {
			t.Fatalf("authorize %d: %v", i, err)
		}
		if !strings.Contains(redirect, "state=xyz") {
			t.Fatalf("state 应原样带回: %s", redirect)
		}
		if !strings.Contains(redirect, "iss=https%3A%2F%2Ffs.example.com") {
			t.Fatalf("回调应带 iss: %s", redirect)
		}
		rows, err := s.oauth.ListAuthorizations(user.ID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("重授权应仍是一行: %v %v", rows, err)
		}
		if rows[0].Scopes != want {
			t.Fatalf("scope 应覆盖为 %s，得到 %s", want, rows[0].Scopes)
		}
	}
}

// 显式 scope：项目与读写档固定，提交忽略用户选择；非本人项目一律 invalid_scope。
func TestOAuthAuthorizeExplicitScope(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	_, challenge := pkcePair()
	consent := s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "", "project:"+project.ID+":read")

	preview, err := s.oauth.AuthorizePreview(context.Background(), user.ID, consent)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.ScopeLocked || len(preview.Scopes) != 1 || preview.Scopes[0] != "project:"+project.ID+":read" {
		t.Fatalf("显式 scope 预览应锁定权限集: %+v", preview)
	}

	// 用户选择被忽略：不勾项目、不选读写，仍按上下文的只读 scope 授权。
	redirect, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
		Request: consent, ProjectIDs: nil, Write: true,
	})
	if err != nil {
		t.Fatalf("submit explicit scope: %v", err)
	}
	code := redirect[strings.Index(redirect, "code=")+len("code="):]
	if i := strings.Index(code, "&"); i >= 0 {
		code = code[:i]
	}
	if i := strings.Index(code, "&"); i >= 0 {
		code = code[:i]
	}
	verifier := strings.Repeat("k", 64)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if pair.Scope != "project:"+project.ID+":read" {
		t.Fatalf("签发 scope 应固定为显式请求值，得到 %s", pair.Scope)
	}

	// 非本人项目：预览与提交都返回 invalid_scope（统一错误码，不泄露归属）。
	other := createTestUser(t, s.db, uuid.NewString())
	_ = other
	badConsent := s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "", "project:"+uuid.NewString()+":read")
	if _, err := s.oauth.AuthorizePreview(context.Background(), user.ID, badConsent); err == nil || appErrCode(t, err) != errs.ErrOAuthScopeInvalid.Code {
		t.Fatalf("非本人项目预览应 invalid_scope，得到 %v", err)
	}
	if _, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{Request: badConsent}); err == nil || appErrCode(t, err) != errs.ErrOAuthScopeInvalid.Code {
		t.Fatalf("非本人项目提交应 invalid_scope，得到 %v", err)
	}
}

// GET 授权预取：只接受签名上下文，上下文之外的回调/PKCE 改动无效。
func TestOAuthAuthorizePreviewValidation(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	client := s.createClient(t)
	_, challenge := pkcePair()

	// 合法上下文：成功且默认不锁定。
	consent := s.consentRequest(t, client.ClientID, "https://client.example.com/cb", challenge, "", "")
	preview, err := s.oauth.AuthorizePreview(context.Background(), user.ID, consent)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.ScopeLocked || len(preview.Scopes) != 0 || preview.ClientName != "测试客户端" {
		t.Fatalf("预览数据错误: %+v", preview)
	}

	// 无效/过期/篡改上下文：一律 40016。
	for _, bad := range []string{"", "abc", consent + "x", strings.Split(consent, ".")[0] + ".AAAA"} {
		if _, err := s.oauth.AuthorizePreview(context.Background(), user.ID, bad); err == nil || appErrCode(t, err) != errs.ErrOAuthConsentRequestInvalid.Code {
			t.Fatalf("无效上下文 %q 应 40016，得到 %v", bad, err)
		}
	}
}

// 签名上下文绑定 issuer：public_url 变更后旧上下文整体失效。
func TestOAuthConsentContextIssuerBinding(t *testing.T) {
	s := setupOAuthTestServices(t)
	_, challenge := pkcePair()
	consent := s.consentRequest(t, "client-x", "https://client.example.com/cb", challenge, "", "")

	if _, err := s.oauth.VerifyConsentContext(context.Background(), consent); err != nil {
		t.Fatalf("当前 issuer 下上下文应有效: %v", err)
	}

	other := NewOAuthService(s.oauthRepo, repository.NewUserRepository(s.db), repository.NewProjectRepository(s.db), s.authService, OAuthServiceOptions{
		PublicURL: staticPublicURL("https://other.example.com"),
		Secret:    "test-secret",
	})
	if _, err := other.VerifyConsentContext(context.Background(), consent); err == nil {
		t.Fatalf("issuer 变更后上下文应失效")
	}
}

// 缩权重授权：旧 access/refresh 即时吊销、未消费旧码作废、created_at 刷新为
// 最近一次授权时间（审查 P2：权限不得超出本次授权档）。
func TestOAuthReauthorizeNarrowingRevokesTokens(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)

	// 第一次：write 授权并换出令牌。
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, true, verifier)
	pair, err := s.oauth.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, Code: code,
		RedirectURI: "https://client.example.com/cb", CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err != nil {
		t.Fatalf("旧 access 应有效: %v", err)
	}

	// 第二次：缩权为只读重授权（先睡 2ms 保证 created_at 可观测地前进）。
	time.Sleep(2 * time.Millisecond)
	verifier2, _ := pkcePair()
	s.authorize(t, user.ID, client, project.ID, false, verifier2)

	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err == nil {
		t.Fatalf("缩权重授权后旧 access 应失效")
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("缩权重授权后旧 refresh 应失效")
	}

	// 未消费旧码：第一次授权流程里没有多余旧码，再造一条旧码验证作废。
	verifier3, _ := pkcePair()
	code3 := s.authorize(t, user.ID, client, project.ID, false, verifier3)
	verifier4, _ := pkcePair()
	s.authorize(t, user.ID, client, project.ID, false, verifier4) // scope 未变不吊销，再缩一次制造变化
	verifier5, _ := pkcePair()
	s.authorize(t, user.ID, client, project.ID, true, verifier5)
	_, err = s.oauth.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, Code: code3,
		RedirectURI: "https://client.example.com/cb", CodeVerifier: verifier3,
	})
	if err == nil {
		t.Fatalf("scope 变化后未消费旧码应作废")
	}

	rows, err := s.oauth.ListAuthorizations(user.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("重授权应仍是一行: %v %v", rows, err)
	}
	if rows[0].Scopes != "project:"+project.ID+":write" {
		t.Fatalf("scope 应为最新授权档: %s", rows[0].Scopes)
	}
}

// refresh 按请求收窄（RFC 6749 §6）：请求 scope 只决定新 access；
// 新 refresh 保留旧 grant scope，发窄 access 不撤销旧 access、不永久改变 grant。
func TestOAuthRefreshScopeNarrowing(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)

	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, true, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}

	// write 客户端请求只读：子集判定应放行（write 隐含 read）。
	narrow, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
		Scope: "project:" + project.ID + ":read",
	})
	if err != nil {
		t.Fatalf("降权刷新应成功: %v", err)
	}
	if narrow.Scope != "project:"+project.ID+":read" {
		t.Fatalf("新 access 应持窄 scope，得到 %s", narrow.Scope)
	}
	// 发窄 access 不撤销旧 access（旧的仍持更宽权限，直到过期或撤销）。
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err != nil {
		t.Fatalf("降权刷新不应撤销旧 access: %v", err)
	}
	info, err := s.oauth.ValidateAccessToken(context.Background(), narrow.AccessToken)
	if err != nil {
		t.Fatalf("窄 access 应有效: %v", err)
	}
	if ScopeHasWrite(info.Scopes, project.ID) {
		t.Fatalf("窄 access 不应再有写权限")
	}
	if !ScopeHasRead(info.Scopes, project.ID) {
		t.Fatalf("窄 access 应保留读权限")
	}

	// 新 refresh 保留旧 grant scope：再用它请求写权限仍被放行（grant 未变）。
	again, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: narrow.RefreshToken,
		Scope: "project:" + project.ID + ":write",
	})
	if err != nil {
		t.Fatalf("grant 未变，请求写权限应放行: %v", err)
	}
	if again.Scope != "project:"+project.ID+":write" {
		t.Fatalf("新 access 应按请求给写权限，得到 %s", again.Scope)
	}

	// 显式超出 grant：invalid_scope。
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: again.RefreshToken,
		Scope: "project:" + uuid.NewString() + ":read",
	}); err == nil {
		t.Fatalf("超出 grant 的 scope 应拒绝")
	}
}

// 回调匹配：除 HTTP 回环 IP 字面量外逐字精确；回环只放宽端口。
func TestOAuthRedirectURIMatches(t *testing.T) {
	cases := []struct {
		registered, requested string
		want                  bool
	}{
		{"https://client.example.com/cb", "https://client.example.com/cb", true},
		{"https://client.example.com/cb", "https://client.example.com/cb2", false},
		{"https://client.example.com/cb", "https://client.example.com/cb?x=1", false},
		{"https://client.example.com/cb", "http://client.example.com/cb", false},
		{"http://127.0.0.1:8931/cb", "http://127.0.0.1:7777/cb", true},
		{"http://127.0.0.1:8931/cb", "http://127.0.0.1:7777/cb2", false},
		{"http://127.0.0.1:8931/cb", "http://localhost:7777/cb", false},
		{"http://[::1]:8931/cb", "http://[::1]:7777/cb", true},
		{"http://localhost:8931/cb", "http://localhost:7777/cb", false},
		{"http://localhost:8931/cb", "http://localhost:8931/cb", true},
		{"https://client.example.com:8443/cb", "https://client.example.com:8444/cb", false},
	}
	for _, tc := range cases {
		if got := RedirectURIMatches(tc.registered, tc.requested); got != tc.want {
			t.Fatalf("%s vs %s: got %v want %v", tc.registered, tc.requested, got, tc.want)
		}
	}
}

// 显式 scope 解析：只接受实际 project:<UUID>:read|write，同项目合并（write 覆盖 read）。
func TestOAuthParseScope(t *testing.T) {
	a := uuid.NewString()
	b := uuid.NewString()
	got, err := ParseOAuthScope("project:" + a + ":read project:" + b + ":write project:" + a + ":write")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := "project:" + a + ":write project:" + b + ":write"
	if b < a {
		want = "project:" + b + ":write project:" + a + ":write"
	}
	if got != want {
		t.Fatalf("合并结果错误: %q want %q", got, want)
	}
	if empty, err := ParseOAuthScope(""); err != nil || empty != "" {
		t.Fatalf("省略 scope 应返回空串: %q %v", empty, err)
	}
	for _, bad := range []string{
		"   ",
		" project:" + a + ":read",
		"project:" + a + ":read ",
		"project:" + a + ":read\tproject:" + b + ":read",
		"project:" + a + ":read  project:" + b + ":read",
		"project:<uuid>:read",
		"project:not-a-uuid:read",
		"project:x" + a + "y:read", // 38 字节包裹形态不是规范 UUID
		"project:" + strings.ToUpper(a) + ":read",
		"project:" + a + ":admin",
		"issues:read",
		"project:" + a,
	} {
		if _, err := ParseOAuthScope(bad); err == nil {
			t.Fatalf("应拒绝非法 scope %q", bad)
		}
	}
}

// code_verifier：43-128 位 RFC 7636 unreserved 字符；challenge 必须是规范 43 位。
func TestOAuthPKCECharacters(t *testing.T) {
	if !ValidateCodeVerifier(strings.Repeat("A", 43)) || !ValidateCodeVerifier(strings.Repeat("a-._~", 21)[:104]) {
		t.Fatalf("合法 verifier 应通过")
	}
	for _, bad := range []string{strings.Repeat("A", 42), strings.Repeat("A", 129), strings.Repeat("A", 43) + "!", "abc"} {
		if ValidateCodeVerifier(bad) {
			t.Fatalf("应拒绝非法 verifier %q", bad)
		}
	}
	verifier, challenge := pkcePair()
	if !ValidateCodeVerifier(verifier) || !ValidateCodeChallenge(challenge) {
		t.Fatalf("合法 verifier/challenge 应通过")
	}
	// 非零尾部填充位：长度 43、非严格解码器能接受，但不是规范 Base64URL。
	alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, challenge[len(challenge)-1])
	nonCanonical := challenge[:len(challenge)-1] + string(alphabet[last|3])
	if _, err := base64.RawURLEncoding.DecodeString(nonCanonical); err != nil {
		t.Fatalf("构造的非规范 challenge 应能被宽松解码: %v", err)
	}
	if ValidateCodeChallenge(nonCanonical) {
		t.Fatalf("非零尾部填充位的 challenge 应拒绝: %q", nonCanonical)
	}
	// 44 字符（带填充）或非全网 SHA-256 摘要长度都不接受。
	if ValidateCodeChallenge(challenge+"=") || ValidateCodeChallenge(strings.Repeat("a", 42)) {
		t.Fatalf("非规范 challenge 应拒绝")
	}
}

// 令牌家族：已轮换 refresh 再次提交时撤销整个家族，同一授权的其他家族不受影响。
func TestOAuthFamilyReuseRevokesOnlyThatFamily(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()

	code1 := s.authorize(t, user.ID, client, project.ID, true, verifier)
	code2 := s.authorize(t, user.ID, client, project.ID, true, verifier)
	pair1, err := s.exchange(t, client.ClientID, code1, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange1: %v", err)
	}
	pair2, err := s.exchange(t, client.ClientID, code2, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange2: %v", err)
	}

	next1, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair1.RefreshToken,
	})
	if err != nil {
		t.Fatalf("refresh family1: %v", err)
	}

	// 已轮换令牌再次提交：invalid_grant，且该家族全部令牌（旧 access 与后继）失效。
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair1.RefreshToken,
	}); err == nil {
		t.Fatalf("已轮换 refresh 重放应拒绝")
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), next1.AccessToken); err == nil {
		t.Fatalf("家族撤销后后继 access 应失效")
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair1.AccessToken); err == nil {
		t.Fatalf("家族撤销后旧 access 应失效")
	}
	// 同授权的另一个家族不受影响。
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair2.AccessToken); err != nil {
		t.Fatalf("其他家族的 access 不应受影响: %v", err)
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair2.RefreshToken,
	}); err != nil {
		t.Fatalf("其他家族的 refresh 不应受影响: %v", err)
	}
}

// 授权码被再次提交：撤销该码对应的家族并提交撤销，再回 invalid_grant。
func TestOAuthCodeReuseRevokesFamily(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()

	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if _, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier); err == nil {
		t.Fatalf("授权码重放应拒绝")
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err == nil {
		t.Fatalf("授权码重放后该家族 access 应失效")
	}
}

// resource 绑定：显式值必须是唯一规范 URI，否则 invalid_target。
func TestOAuthResourceBinding(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()

	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	if _, err := s.oauth.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, Code: code, RedirectURI: "https://client.example.com/cb",
		CodeVerifier: verifier, Resource: "https://evil.example.com/mcp",
	}); err == nil {
		t.Fatalf("错误 resource 应拒绝")
	}
	pair, err := s.oauth.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, Code: code, RedirectURI: "https://client.example.com/cb",
		CodeVerifier: verifier, Resource: "https://fs.example.com/mcp",
	})
	if err != nil {
		t.Fatalf("正确 resource 应通过: %v", err)
	}
	info, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken)
	if err != nil || info.Resource != "https://fs.example.com/mcp" {
		t.Fatalf("access 资源绑定错误: %+v %v", info, err)
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
		Resource: "https://other.example.com/mcp",
	}); err == nil {
		t.Fatalf("刷新时错误 resource 应拒绝")
	}
}

// 只给注册了 refresh_token 的客户端发刷新令牌。
func TestOAuthRefreshTokenOnlyForRegisteredGrant(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client, err := s.oauth.RegisterClient(context.Background(), "仅授权码", []string{"https://client.example.com/cb"}, nil, []string{"authorization_code"}, "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if ClientAllowsRefreshToken(client) {
		t.Fatalf("仅 authorization_code 的客户端不应允许刷新")
	}
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if pair.RefreshToken != "" {
		t.Fatalf("未注册 refresh_token 的客户端不应拿到刷新令牌: %q", pair.RefreshToken)
	}
}

// 刷新路径与换码对称：客户端行缺失或不再注册 refresh_token 时旧 refresh 失效。
func TestOAuthRefreshRequiresClientRefreshGrant(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}

	if err := s.db.Model(&model.OAuthClient{}).Where("client_id = ?", client.ClientID).
		Update("grant_types", "authorization_code").Error; err != nil {
		t.Fatalf("update client: %v", err)
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("注销 refresh_token 授权类型后不应继续刷新")
	}

	if err := s.db.Where("client_id = ?", client.ClientID).Delete(&model.OAuthClient{}).Error; err != nil {
		t.Fatalf("delete client: %v", err)
	}
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("客户端行缺失后不应继续刷新")
	}
}

// DCR 能力集：省略取 RFC 默认值，显式不支持值拒绝，生效值持久化。
func TestOAuthRegisterClientCapabilities(t *testing.T) {
	s := setupOAuthTestServices(t)
	redirects := []string{"https://client.example.com/cb"}

	omit, err := s.oauth.RegisterClient(context.Background(), "省略能力", redirects, nil, nil, "")
	if err != nil {
		t.Fatalf("register omit: %v", err)
	}
	if got := ResponseTypesOf(omit); len(got) != 1 || got[0] != "code" {
		t.Fatalf("response_types 默认错误: %v", got)
	}
	if got := GrantTypesOf(omit); len(got) != 1 || got[0] != "authorization_code" {
		t.Fatalf("grant_types 省略应只有 authorization_code: %v", got)
	}

	explicit, err := s.oauth.RegisterClient(context.Background(), "显式能力", redirects, []string{"code"}, []string{"authorization_code", "refresh_token"}, "none")
	if err != nil {
		t.Fatalf("register explicit: %v", err)
	}
	if !ClientAllowsRefreshToken(explicit) {
		t.Fatalf("显式 refresh_token 应持久化")
	}

	for _, tc := range []struct {
		name          string
		responseTypes []string
		grantTypes    []string
	}{
		{"response_types 非 code", []string{"token"}, nil},
		{"response_types 空数组", []string{}, nil},
		{"grant_types 缺 authorization_code", nil, []string{"refresh_token"}},
		{"grant_types 不支持值", nil, []string{"authorization_code", "implicit"}},
	} {
		if _, err := s.oauth.RegisterClient(context.Background(), tc.name, redirects, tc.responseTypes, tc.grantTypes, ""); err == nil {
			t.Fatalf("%s 应拒绝", tc.name)
		}
	}
}

// issuer 只从 public_url 派生 HTTPS origin：允许尾部 `/`，拒绝非 HTTPS、路径
// 前缀、用户信息、query 与 fragment。
func TestOAuthIssuerDerivation(t *testing.T) {
	s := setupOAuthTestServices(t)
	makeService := func(raw string) *OAuthService {
		return NewOAuthService(s.oauthRepo, repository.NewUserRepository(s.db), repository.NewProjectRepository(s.db), s.authService, OAuthServiceOptions{
			PublicURL: staticPublicURL(raw),
			Secret:    "test-secret",
		})
	}
	valid := map[string]string{
		"https://fs.example.com":      "https://fs.example.com",
		"https://fs.example.com/":     "https://fs.example.com",
		"HTTPS://FS.Example.com:443/": "https://fs.example.com",
		"https://fs.example.com:8443": "https://fs.example.com:8443",
	}
	for raw, want := range valid {
		svc := makeService(raw)
		got, err := svc.Issuer(context.Background())
		if err != nil || got != want {
			t.Fatalf("%q → %q (%v)，期望 %q", raw, got, err, want)
		}
		resource, err := svc.Resource(context.Background())
		if err != nil || resource != want+"/mcp" {
			t.Fatalf("%q 资源标识错误: %q %v", raw, resource, err)
		}
	}
	for _, raw := range []string{
		"",
		"http://fs.example.com",
		"http://localhost:4888",
		"https://fs.example.com/fastship",
		"https://user:pass@fs.example.com",
		"https://fs.example.com?x=1",
		"https://fs.example.com#frag",
		"not a url",
	} {
		if _, err := makeService(raw).Issuer(context.Background()); err == nil {
			t.Fatalf("%q 应拒绝", raw)
		}
	}
}

// 授权码重放只有证明持有 verifier 的调用方才能撤销家族：错误 verifier 不能
// 用来 DoS 有效令牌。
func TestOAuthCodeReplayRequiresPKCE(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}

	// 错误 verifier：invalid_grant，但家族不受影响。
	if _, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", strings.Repeat("x", 64)); err == nil {
		t.Fatalf("错误 verifier 重放应拒绝")
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err != nil {
		t.Fatalf("错误 verifier 重放不应撤销家族: %v", err)
	}

	// 正确 verifier 的重放：撤销家族后 invalid_grant。
	if _, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier); err == nil {
		t.Fatalf("正确 verifier 重放应拒绝")
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), pair.AccessToken); err == nil {
		t.Fatalf("重放后家族 access 应失效")
	}
}

// 省略 resource 时也绑定当前 issuer：public_url 变更后旧码/旧 refresh 不能
// 借省略参数继续兑换。
func TestOAuthResourceBindingIncludesOmitted(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)

	other := NewOAuthService(s.oauthRepo, repository.NewUserRepository(s.db), repository.NewProjectRepository(s.db), s.authService, OAuthServiceOptions{
		PublicURL: staticPublicURL("https://new.example.com"),
		Secret:    "test-secret",
	})
	if _, err := other.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, Code: code,
		RedirectURI: "https://client.example.com/cb", CodeVerifier: verifier,
	}); err == nil {
		t.Fatalf("issuer 变更后省略 resource 不应兑换成功")
	}
	pair, err := s.oauth.ExchangeAuthorizationCode(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, Code: code,
		RedirectURI: "https://client.example.com/cb", CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("失败的兑换不应消费旧码: %v", err)
	}
	if _, err := other.RefreshToken(context.Background(), &OAuthTokenRequest{
		ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("issuer 变更后省略 resource 不应刷新成功")
	}
}

// 吊销授权与改密都把未消费授权码一并作废：同一 scope 重授权不能复活旧码。
func TestOAuthRevokeInvalidatesUnusedCodes(t *testing.T) {
	s := setupOAuthTestServices(t)
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)

	authRows, err := s.oauth.ListAuthorizations(user.ID)
	if err != nil || len(authRows) != 1 {
		t.Fatalf("list authorizations: %v %v", authRows, err)
	}
	if err := s.oauth.RevokeAuthorization(context.Background(), authRows[0].ID, user.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	// 同 scope 重授权会清掉 revoked_at。
	if _, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
		Request:    s.consentRequest(t, client.ClientID, "https://client.example.com/cb", func() string { _, c := pkcePairFor(verifier); return c }(), "st123", ""),
		ProjectIDs: []string{project.ID},
	}); err != nil {
		t.Fatalf("重新授权: %v", err)
	}
	if _, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier); err == nil {
		t.Fatalf("吊销前签发的旧码不应复活")
	}

	// 改密联动同样作废未消费码：RevokeAllForUserTx 后同 scope 重授权也不能复活。
	code2 := s.authorize(t, user.ID, client, project.ID, false, verifier)
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		return s.oauth.RevokeAllForUserTx(tx, user.ID)
	}); err != nil {
		t.Fatalf("revoke all: %v", err)
	}
	if _, err := s.oauth.AuthorizeSubmit(context.Background(), user.ID, &OAuthAuthorizeSubmit{
		Request:    s.consentRequest(t, client.ClientID, "https://client.example.com/cb", func() string { _, c := pkcePairFor(verifier); return c }(), "st456", ""),
		ProjectIDs: []string{project.ID},
	}); err != nil {
		t.Fatalf("重新授权: %v", err)
	}
	if _, err := s.exchange(t, client.ClientID, code2, "https://client.example.com/cb", verifier); err == nil {
		t.Fatalf("改密联动作废的旧码不应复活")
	}
}

// ---- INT-251：刷新取消 / 入口预算 / 严格读取 ----

// failingStrictPublicURL 严格读故障的来源（普通读取仍返回配置：模拟部署
// 配置读库失败，证明刷新路径没有回落非严格读取）。
type failingStrictPublicURL struct{ err error }

func (s failingStrictPublicURL) PublicURL(context.Context) string {
	return "https://fs.example.com"
}

func (s failingStrictPublicURL) PublicURLStrict(context.Context) (string, error) {
	return "", s.err
}

func (s *oauthTestServices) oauthWithStrict(src OAuthPublicURLSource) *OAuthService {
	return NewOAuthService(s.oauthRepo, repository.NewUserRepository(s.db), repository.NewProjectRepository(s.db), s.authService, OAuthServiceOptions{
		PublicURL: src,
		Secret:    "test-secret",
	})
}

// issueRefreshToken 走完整授权 + 换码，返回客户端与首个令牌对。
func (s *oauthTestServices) issueRefreshToken(t *testing.T) (*model.OAuthClient, *OAuthTokenPair) {
	t.Helper()
	user := createTestUser(t, s.db, uuid.NewString())
	project := createOAuthTestProject(t, s.db, user.ID)
	client := s.createClient(t)
	verifier, _ := pkcePair()
	code := s.authorize(t, user.ID, client, project.ID, false, verifier)
	pair, err := s.exchange(t, client.ClientID, code, "https://client.example.com/cb", verifier)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if pair.RefreshToken == "" {
		t.Fatalf("应签发 refresh 令牌")
	}
	return client, pair
}

// oauthTokenRowCounts 取当前 access/refresh 行数（断言「无新增令牌」用）。
func (s *oauthTestServices) oauthTokenRowCounts(t *testing.T) (access, refresh int64) {
	t.Helper()
	if err := s.db.Model(&model.OAuthAccessToken{}).Count(&access).Error; err != nil {
		t.Fatalf("count access: %v", err)
	}
	if err := s.db.Model(&model.OAuthRefreshToken{}).Count(&refresh).Error; err != nil {
		t.Fatalf("count refresh: %v", err)
	}
	return access, refresh
}

func (s *oauthTestServices) refreshRow(t *testing.T, rawToken string) *model.OAuthRefreshToken {
	t.Helper()
	var rt model.OAuthRefreshToken
	raw := strings.TrimPrefix(rawToken, OAuthRefreshTokenPrefix)
	if err := s.db.Where("token_hash = ?", HashOAuthToken(raw)).First(&rt).Error; err != nil {
		t.Fatalf("load refresh row: %v", err)
	}
	return &rt
}

// waitPoolQueue 轮询等待 WaitCount 越过 baseline：确认被测请求已进入
// 「借连接排队」状态（单连接池下复现生产排队点）。
func waitPoolQueue(t *testing.T, sqlDB *sql.DB, baseline int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for sqlDB.Stats().WaitCount <= baseline {
		if time.Now().After(deadline) {
			t.Fatalf("请求 5s 内未进入连接等待（WaitCount=%d）", sqlDB.Stats().WaitCount)
		}
		time.Sleep(time.Millisecond)
	}
}

// 生产事故回归（INT-251）：单连接池下刷新请求在等待数据库连接期间被取消，
// 必须在归还连接前退出且不做任何轮换/撤销写入；连接释放后同一令牌正常重试。
// 排队点一：严格 issuer 读取（deployment_settings 查询）排队。
func TestOAuthRefreshCancelWhileQueuedOnIssuerRead(t *testing.T) {
	s := setupOAuthTestServices(t)
	client, pair := s.issueRefreshToken(t)
	s.cfg.Server.PublicURL = "https://fs.example.com"
	deploySvc := NewDeploymentSettingsService(repository.NewDeploymentSettingsRepository(s.db), s.cfg)
	svc := s.oauthWithStrict(deploySvc)

	beforeAccess, beforeRefresh := s.oauthTokenRowCounts(t)
	sqlDB, err := s.db.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	held, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("hold conn: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseline := sqlDB.Stats().WaitCount
	done := make(chan error, 1)
	go func() {
		_, err := svc.RefreshToken(ctx, &OAuthTokenRequest{
			GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
		})
		done <- err
	}()
	waitPoolQueue(t, sqlDB, baseline)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("期望 context.Canceled，得到 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("取消后请求未在归还连接前退出")
	}
	held.Close() //nolint:errcheck // 归还连接，失败无从上报

	// 旧令牌未轮换、未撤销，无新增令牌行。
	rt := s.refreshRow(t, pair.RefreshToken)
	if rt.RotatedAt != nil || rt.RevokedAt != nil {
		t.Fatalf("取消后旧令牌不应被轮换/吊销: %+v", rt)
	}
	if a, r := s.oauthTokenRowCounts(t); a != beforeAccess || r != beforeRefresh {
		t.Fatalf("取消后不应有新增令牌行: access %d→%d refresh %d→%d", beforeAccess, a, beforeRefresh, r)
	}
	// 同一请求正常重试成功一次。
	next, err := svc.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if err != nil {
		t.Fatalf("重试应成功: %v", err)
	}
	if !strings.HasPrefix(next.RefreshToken, OAuthRefreshTokenPrefix) {
		t.Fatalf("重试应轮换出新 refresh")
	}
}

// 排队点二：固定 issuer（严格来源不碰库）下事务取连接排队。
func TestOAuthRefreshCancelWhileQueuedOnTxConn(t *testing.T) {
	s := setupOAuthTestServices(t)
	client, pair := s.issueRefreshToken(t)
	svc := s.oauthWithStrict(staticPublicURL("https://fs.example.com"))

	beforeAccess, beforeRefresh := s.oauthTokenRowCounts(t)
	sqlDB, err := s.db.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	held, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("hold conn: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseline := sqlDB.Stats().WaitCount
	done := make(chan error, 1)
	go func() {
		_, err := svc.RefreshToken(ctx, &OAuthTokenRequest{
			GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
		})
		done <- err
	}()
	waitPoolQueue(t, sqlDB, baseline)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("期望 context.Canceled，得到 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("取消后请求未在归还连接前退出")
	}
	held.Close() //nolint:errcheck // 归还连接，失败无从上报

	rt := s.refreshRow(t, pair.RefreshToken)
	if rt.RotatedAt != nil || rt.RevokedAt != nil {
		t.Fatalf("取消后旧令牌不应被轮换/吊销: %+v", rt)
	}
	if a, r := s.oauthTokenRowCounts(t); a != beforeAccess || r != beforeRefresh {
		t.Fatalf("取消后不应有新增令牌行")
	}
	if _, err := svc.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err != nil {
		t.Fatalf("重试应成功: %v", err)
	}
}

// cancelOnOAuthRefreshWrite 在测试 gorm 实例上挂一次性回调：命中的表写入
// 完成后（事务尚未提交）取消 ctx，用来注入「写入后取消」竞态。processor 取
// "gorm:create" / "gorm:update"，table 是 db.Statement.Table 的字面值。
// 闭包内布尔保证同一事务里只取消一次；返回是否触发过（测试据此断言注入点
// 确实被执行）。
func cancelOnOAuthRefreshWrite(t *testing.T, db *gorm.DB, processor, table string, cancel context.CancelFunc) *bool {
	t.Helper()
	fired := new(bool)
	cb := func(d *gorm.DB) {
		if *fired || d.Statement == nil || d.Statement.Table != table {
			return
		}
		*fired = true
		cancel()
	}
	var err error
	switch processor {
	case "gorm:create":
		err = db.Callback().Create().After("gorm:create").Register("test:cancel_after_create", cb)
	case "gorm:update":
		err = db.Callback().Update().After("gorm:update").Register("test:cancel_after_update", cb)
	default:
		t.Fatalf("unknown processor %q", processor)
	}
	if err != nil {
		t.Fatalf("register callback: %v", err)
	}
	return fired
}

// 轮换写入完成后、提交前取消：整笔回滚，旧令牌仍未轮换、无新行。用 GORM
// 回调在新 refresh 行插入后注入取消（事务内「轮换写入已完成、尚未提交」，
// 随后代码自己的 ctx.Err() 栅栏让整笔回滚）。用文件库夹具：取消事务的
// awaitDone 与显式回滚竞态可能丢弃共享内存库的唯一连接、让库消失。
func TestOAuthRefreshRollbackOnCancelBeforeCommit(t *testing.T) {
	s := setupOAuthTestServicesFileDB(t)
	client, pair := s.issueRefreshToken(t)
	beforeAccess, beforeRefresh := s.oauthTokenRowCounts(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := cancelOnOAuthRefreshWrite(t, s.db, "gorm:create", "oauth_refresh_tokens", cancel)

	_, err := s.oauth.RefreshToken(ctx, &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望 context.Canceled，得到 %v", err)
	}
	if !*fired {
		t.Fatalf("取消回调未触发，注入点未被执行")
	}
	rt := s.refreshRow(t, pair.RefreshToken)
	if rt.RotatedAt != nil || rt.RevokedAt != nil {
		t.Fatalf("写入后取消应整笔回滚: %+v", rt)
	}
	if a, r := s.oauthTokenRowCounts(t); a != beforeAccess || r != beforeRefresh {
		t.Fatalf("回滚后不应有新增令牌行")
	}
}

// 「重用撤销」写入后、提交前取消：整笔（含撤销）回滚——家族原有的 access/
// refresh 不被误撤，取消不会把用户的可用令牌撤销掉。先正常轮换一次造出
// 「已轮换令牌」，再次提交即走重用撤销分支。文件库夹具的理由同上。
func TestOAuthRefreshRollbackOnCancelAfterReuseRevoke(t *testing.T) {
	s := setupOAuthTestServicesFileDB(t)
	client, pair := s.issueRefreshToken(t)

	next, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if err != nil {
		t.Fatalf("first refresh: %v", err)
	}

	// 撤销写入（UPDATE oauth_refresh_tokens）后、提交前一次性取消。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := cancelOnOAuthRefreshWrite(t, s.db, "gorm:update", "oauth_refresh_tokens", cancel)

	_, err = s.oauth.RefreshToken(ctx, &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望 context.Canceled，得到 %v", err)
	}
	if !*fired {
		t.Fatalf("取消回调未触发，注入点未被执行")
	}

	// 家族未被撤销：首次轮换签发的 access/refresh 保持原状态。
	if _, err := s.oauth.ValidateAccessToken(context.Background(), next.AccessToken); err != nil {
		t.Fatalf("撤销回滚后家族 access 应仍有效: %v", err)
	}
	rt := s.refreshRow(t, pair.RefreshToken)
	if rt.RevokedAt != nil {
		t.Fatalf("撤销回滚后旧 refresh 不应带 revoked_at: %+v", rt)
	}
	nextRt := s.refreshRow(t, next.RefreshToken)
	if nextRt.RevokedAt != nil || nextRt.RotatedAt != nil {
		t.Fatalf("撤销回滚后新 refresh 应保持未吊销未轮换: %+v", nextRt)
	}

	// 家族仍存活：同一已轮换令牌再提交，重用撤销正常落库并回 invalid_grant。
	if _, err := s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	}); err == nil {
		t.Fatalf("重用提交应拒绝")
	} else if grant, ok := AsOAuthGrant(err); !ok || grant.Code != "invalid_grant" {
		t.Fatalf("重用应 invalid_grant，得到 %v", err)
	}
	if _, err := s.oauth.ValidateAccessToken(context.Background(), next.AccessToken); err == nil {
		t.Fatalf("重用撤销提交后家族 access 应被吊销")
	}
}

// 预算耗尽返回 temporarily_unavailable（41204），错误链保留 DeadlineExceeded；
// 用极短截止注入，不真实等待 10 秒。
func TestOAuthRefreshBudgetExceeded(t *testing.T) {
	s := setupOAuthTestServices(t)
	client, pair := s.issueRefreshToken(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(2 * time.Millisecond) // 让截止确实生效
	_, err := s.oauth.RefreshToken(ctx, &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if err == nil || appErrCode(t, err) != errs.ErrOAuthTemporarilyUnavailable.Code {
		t.Fatalf("预算耗尽应 41204，得到 %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("错误链应保留 DeadlineExceeded，得到 %v", err)
	}
}

// 严格配置读取失败（config 非空，证明不是回落）→ temporarily_unavailable；
// 底层错误保留在错误链但不进协议文案。
func TestOAuthRefreshStrictIssuerFailure(t *testing.T) {
	s := setupOAuthTestServices(t)
	client, pair := s.issueRefreshToken(t)
	sentinel := errors.New("deployment settings read boom")
	svc := s.oauthWithStrict(failingStrictPublicURL{err: sentinel})

	_, err := svc.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if err == nil || appErrCode(t, err) != errs.ErrOAuthTemporarilyUnavailable.Code {
		t.Fatalf("配置读故障应 41204，得到 %v", err)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("错误链应保留底层原因，得到 %v", err)
	}
}

// 锁竞争重试耗尽 → temporarily_unavailable（41204），错误链保留
// ErrOAuthTxRetryExhausted；旧令牌未轮换。
func TestOAuthRefreshLockRetryExhausted(t *testing.T) {
	s := setupOAuthTestServicesFileDB(t)
	client, pair := s.issueRefreshToken(t)

	// 第二个连接持有写锁：文件库 + WAL 下被测事务的写入撞 SQLITE_BUSY
	// （busy_timeout=50ms），三次尝试耗尽。
	db2, err := gorm.Open(sqlite.Open(s.dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open second db: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db2.DB(); err == nil {
			sqlDB.Close() //nolint:errcheck // 测试收尾，失败无从上报
		}
	})
	tx2 := db2.Begin()
	if err := tx2.Exec("UPDATE oauth_refresh_tokens SET scope = scope").Error; err != nil {
		t.Fatalf("acquire write lock: %v", err)
	}
	defer tx2.Rollback() //nolint:errcheck // 释放写锁

	_, err = s.oauth.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if err == nil || appErrCode(t, err) != errs.ErrOAuthTemporarilyUnavailable.Code {
		t.Fatalf("锁重试耗尽应 41204，得到 %v", err)
	}
	if !errors.Is(err, repository.ErrOAuthTxRetryExhausted) {
		t.Fatalf("错误链应保留 ErrOAuthTxRetryExhausted，得到 %v", err)
	}
	rt := s.refreshRow(t, pair.RefreshToken)
	if rt.RotatedAt != nil || rt.RevokedAt != nil {
		t.Fatalf("锁耗尽后旧令牌不应被轮换/吊销: %+v", rt)
	}
}

// 未识别的内部故障（非 NotFound 的数据库错误）让刷新回 server_error，同时
// 留一条 stage=tx / error_kind=internal 的不可用日志——这条 500 不能静默，
// 本单要解决的正是线上没有证据的刷新故障。日志不得出现令牌明文。
func TestOAuthRefreshInternalErrorLogsStage(t *testing.T) {
	s := setupOAuthTestServices(t)
	client, pair := s.issueRefreshToken(t)

	var buf bytes.Buffer
	svc := NewOAuthService(s.oauthRepo, repository.NewUserRepository(s.db),
		repository.NewProjectRepository(s.db), s.authService, OAuthServiceOptions{
			PublicURL: staticPublicURL("https://fs.example.com"),
			Secret:    "test-secret",
			Logger:    slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})

	if err := s.db.Exec("DROP TABLE oauth_refresh_tokens").Error; err != nil {
		t.Fatalf("sabotage refresh table: %v", err)
	}
	_, err := svc.RefreshToken(context.Background(), &OAuthTokenRequest{
		GrantType: "refresh_token", ClientID: client.ClientID, RefreshToken: pair.RefreshToken,
	})
	if grant, ok := AsOAuthGrant(err); !ok || grant.Code != "server_error" {
		t.Fatalf("内部故障应 server_error，得到 %v", err)
	}

	logged := buf.String()
	if !strings.Contains(logged, "stage=tx") || !strings.Contains(logged, "error_kind=internal") {
		t.Fatalf("内部故障应留 stage/error_kind 日志，得到 %q", logged)
	}
	if strings.Contains(logged, strings.TrimPrefix(pair.RefreshToken, OAuthRefreshTokenPrefix)) {
		t.Fatalf("日志不得出现令牌明文: %q", logged)
	}
}
