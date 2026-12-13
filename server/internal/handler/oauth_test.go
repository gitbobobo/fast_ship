package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/repository"
	"github.com/godbobo/fast_ship/server/internal/service"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// OAuth token 端点（INT-251）handler 层测试：10 秒入口预算、严格配置读取、
// 锁耗尽与错误到响应的映射（temporarily_unavailable / server_error / 不写响应）。

// staticPublicURL 固定部署公开基址（严格读取同值、不碰数据库）。
type staticPublicURL string

func (s staticPublicURL) PublicURL(context.Context) string { return string(s) }

func (s staticPublicURL) PublicURLStrict(context.Context) (string, error) {
	return string(s), nil
}

// failingStrictPublicURL 严格读故障的来源（普通读取仍返回配置，证明刷新
// 路径没有回落非严格读取）。
type failingStrictPublicURL struct{ err error }

func (s failingStrictPublicURL) PublicURL(context.Context) string {
	return "https://fs.example.com"
}

func (s failingStrictPublicURL) PublicURLStrict(context.Context) (string, error) {
	return "", s.err
}

type oauthHandlerTestEnv struct {
	db      *gorm.DB
	dsn     string
	handler *OAuthHandler
}

func setupOAuthHandlerTestEnv(t *testing.T, src service.OAuthPublicURLSource) *oauthHandlerTestEnv {
	t.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	return setupOAuthHandlerTestEnvDSN(t, src, dsn)
}

// setupOAuthHandlerTestEnvFileDB 文件库变体：锁竞争测试需要真实文件 + WAL——
// 共享缓存内存库的 SQLITE_LOCKED 走 unlock_notify 永久等待，不会产生可重试
// 错误；busy_timeout 调小让锁错误快速浮出。
func setupOAuthHandlerTestEnvFileDB(t *testing.T, src service.OAuthPublicURLSource) *oauthHandlerTestEnv {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "oauth-handler-lock.db") +
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(50)"
	return setupOAuthHandlerTestEnvDSN(t, src, dsn)
}

func setupOAuthHandlerTestEnvDSN(t *testing.T, src service.OAuthPublicURLSource, dsn string) *oauthHandlerTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close() //nolint:errcheck // 测试收尾，失败无从上报
		}
	})
	if err := db.AutoMigrate(
		&model.User{},
		&model.JWTBlacklist{},
		&model.RefreshToken{},
		&model.DeploymentSettings{},
		&model.OAuthClient{},
		&model.OAuthAuthorization{},
		&model.OAuthAuthorizationCode{},
		&model.OAuthAccessToken{},
		&model.OAuthRefreshToken{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	cfg := &config.Config{JWT: config.JWTConfig{Secret: "test-secret", ExpireHours: 24}}
	userRepo := repository.NewUserRepository(db)
	authService := service.NewAuthService(userRepo,
		repository.NewJWTBlacklistRepository(db),
		repository.NewRefreshTokenRepository(db), cfg, nil)
	svc := service.NewOAuthService(repository.NewOAuthRepository(db), userRepo,
		repository.NewProjectRepository(db), authService, service.OAuthServiceOptions{
			PublicURL: src,
			Secret:    "test-secret",
		})
	return &oauthHandlerTestEnv{db: db, dsn: dsn, handler: NewOAuthHandler(svc)}
}

// seedRefreshGrant 直接种一条可用的刷新链（客户端 + 授权 + refresh 行），
// 返回提交的明文令牌。
func (e *oauthHandlerTestEnv) seedRefreshGrant(t *testing.T) (rawToken string, client *model.OAuthClient, rt *model.OAuthRefreshToken) {
	t.Helper()
	now := time.Now()
	user := createHandlerTestUser(t, e.db, uuid.NewString())
	client = &model.OAuthClient{
		ClientID:      "client-" + uuid.NewString()[:8],
		ClientName:    "测试客户端",
		RedirectURIs:  `["https://client.example.com/cb"]`,
		ResponseTypes: "code",
		GrantTypes:    "authorization_code refresh_token",
		CreatedAt:     now,
	}
	if err := e.db.Create(client).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	auth := &model.OAuthAuthorization{
		ID: uuid.NewString(), UserID: user.ID, ClientID: client.ClientID,
		Scopes: "project:proj-1:read", CreatedAt: now,
	}
	if err := e.db.Create(auth).Error; err != nil {
		t.Fatalf("create authorization: %v", err)
	}
	rawToken = strings.Repeat("r", 43)
	rt = &model.OAuthRefreshToken{
		ID:              uuid.NewString(),
		TokenHash:       service.HashOAuthToken(rawToken),
		UserID:          user.ID,
		ClientID:        client.ClientID,
		AuthorizationID: auth.ID,
		FamilyID:        "fam-1",
		Resource:        "https://fs.example.com/mcp",
		Scope:           "project:proj-1:read",
		TokenVersion:    user.TokenVersion,
		ExpiresAt:       now.Add(30 * 24 * time.Hour),
		CreatedAt:       now,
	}
	if err := e.db.Create(rt).Error; err != nil {
		t.Fatalf("create refresh token: %v", err)
	}
	return rawToken, client, rt
}

// newTokenContext 构造 token 端点的 form 编码 POST 测试上下文。
func newTokenContext(reqCtx context.Context, form url.Values) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if reqCtx != nil {
		req = req.WithContext(reqCtx)
	}
	c.Request = req
	return c, rec
}

// postTokenForm 直接调用 Token handler 并返回响应记录。
func postTokenForm(t *testing.T, h *OAuthHandler, reqCtx context.Context, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := newTokenContext(reqCtx, form)
	h.Token(c)
	return rec
}

// postTokenFormAt 以注入的入口时间调用 token 处理体：入口放进过去让派生
// 截止已过期，走真实预算耗尽路径而不改写全局、不真实等待。
func postTokenFormAt(t *testing.T, h *OAuthHandler, reqCtx context.Context, form url.Values, entry time.Time) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := newTokenContext(reqCtx, form)
	h.token(c, entry)
	return rec
}

// decodeOAuthBody 把 token 端点的 RFC 原生错误/成功体解码出来。
func decodeOAuthBody(t *testing.T, rec *httptest.ResponseRecorder, target any) error {
	t.Helper()
	return json.Unmarshal(rec.Body.Bytes(), target)
}

func refreshForm(clientID, rawToken string) url.Values {
	return url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {service.OAuthRefreshTokenPrefix + rawToken},
	}
}

// assertNoStoreHeaders 断言令牌端点的禁缓存响应头（成功与失败都应带）。
func assertNoStoreHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control 应为 no-store，得到 %q", got)
	}
	if got := rec.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma 应为 no-cache，得到 %q", got)
	}
}

// assertTemporarilyUnavailable 断言 503 + OAuth 原生错误体，且不含底层错误与
// 令牌明文。
func assertTemporarilyUnavailable(t *testing.T, rec *httptest.ResponseRecorder, rawToken string) {
	t.Helper()
	assertNoStoreHeaders(t, rec)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应为 503，得到 %d body=%s", rec.Code, rec.Body.String())
	}
	var body oauthErrorResponse
	if err := decodeOAuthBody(t, rec, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error != "temporarily_unavailable" || body.ErrorDescription != "Please retry later." {
		t.Fatalf("错误体错误: %+v", body)
	}
	if rawToken != "" && strings.Contains(rec.Body.String(), rawToken) {
		t.Fatalf("错误体不应包含令牌明文")
	}
}

// 预算耗尽 → 503 temporarily_unavailable。入口时间放进过去让派生截止已过
// 期，走真实预算耗尽路径而不改写全局、不真实等待。
func TestOAuthTokenRefreshBudgetExpired(t *testing.T) {
	env := setupOAuthHandlerTestEnv(t, staticPublicURL("https://fs.example.com"))
	raw, client, _ := env.seedRefreshGrant(t)
	rec := postTokenFormAt(t, env.handler, nil, refreshForm(client.ClientID, raw),
		time.Now().Add(-oauthRefreshTokenBudget-time.Second))
	assertTemporarilyUnavailable(t, rec, raw)
}

// 严格配置读取失败（PublicURL 返回非空配置，证明不是回落）→ 503。
func TestOAuthTokenRefreshStrictReadFailure(t *testing.T) {
	env := setupOAuthHandlerTestEnv(t, failingStrictPublicURL{err: errors.New("db read boom")})
	raw, client, _ := env.seedRefreshGrant(t)
	rec := postTokenForm(t, env.handler, nil, refreshForm(client.ClientID, raw))
	assertTemporarilyUnavailable(t, rec, raw)
	if strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("错误体不应外泄底层错误: %s", rec.Body.String())
	}
}

// 锁竞争重试耗尽 → 503 temporarily_unavailable。第二个连接持有写锁，让刷新
// 事务的每次写入都撞上 SQLITE_BUSY。
func TestOAuthTokenRefreshLockExhausted(t *testing.T) {
	env := setupOAuthHandlerTestEnvFileDB(t, staticPublicURL("https://fs.example.com"))
	raw, client, _ := env.seedRefreshGrant(t)

	db2, err := gorm.Open(sqlite.Open(env.dsn), &gorm.Config{})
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

	rec := postTokenForm(t, env.handler, nil, refreshForm(client.ClientID, raw))
	assertTemporarilyUnavailable(t, rec, raw)
}

// 令牌/用户查询的普通数据库故障 → 500 server_error（技术错误绝不伪装成
// invalid_grant）。
func TestOAuthTokenRefreshDBError500(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sabot func(t *testing.T, db *gorm.DB)
	}{
		{"令牌查询", func(t *testing.T, db *gorm.DB) {
			if err := db.Exec("DROP TABLE oauth_refresh_tokens").Error; err != nil {
				t.Fatalf("drop refresh table: %v", err)
			}
		}},
		{"用户查询", func(t *testing.T, db *gorm.DB) {
			if err := db.Exec("DROP TABLE users").Error; err != nil {
				t.Fatalf("drop users table: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupOAuthHandlerTestEnv(t, staticPublicURL("https://fs.example.com"))
			raw, client, _ := env.seedRefreshGrant(t)
			tc.sabot(t, env.db)

			rec := postTokenForm(t, env.handler, nil, refreshForm(client.ClientID, raw))
			assertNoStoreHeaders(t, rec)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("应为 500，得到 %d body=%s", rec.Code, rec.Body.String())
			}
			var body oauthErrorResponse
			if err := decodeOAuthBody(t, rec, &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body.Error != "server_error" {
				t.Fatalf("技术故障应为 server_error，得到 %+v", body)
			}
			if strings.Contains(rec.Body.String(), raw) {
				t.Fatalf("错误体不应包含令牌明文")
			}
		})
	}
}

// 父请求已取消 → handler 不写任何响应（客户端已收不到）。走真实引擎完整
// 链路：只断言响应体为空——Gin 在链路末尾补写的空 200 在连接已断开时没有
// 实际意义，不断言状态码。
func TestOAuthTokenRefreshParentCanceledNoResponse(t *testing.T) {
	env := setupOAuthHandlerTestEnv(t, staticPublicURL("https://fs.example.com"))
	raw, client, _ := env.seedRefreshGrant(t)

	r := gin.New()
	r.POST("/oauth/token", env.handler.Token)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/oauth/token",
		strings.NewReader(refreshForm(client.ClientID, raw).Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Fatalf("父请求取消后不应写响应，得到 %s", rec.Body.String())
	}
}

// 入口预算语义：生产值恒为 10 秒；父请求更早截止时父级优先、不被预算延长；
// 无父截止时截止 = 入口 + 10 秒。
func TestOAuthRefreshBudgetValue(t *testing.T) {
	if oauthRefreshTokenBudget != 10*time.Second {
		t.Fatalf("生产预算应为 10s，得到 %v", oauthRefreshTokenBudget)
	}

	entry := time.Now()
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ctx, cancelChild := withRefreshTokenBudget(parent, entry)
	defer cancelChild()
	childDeadline, _ := ctx.Deadline()
	parentDeadline, _ := parent.Deadline()
	if !childDeadline.Equal(parentDeadline) {
		t.Fatalf("父级更早截止应优先: child=%v parent=%v", childDeadline, parentDeadline)
	}

	ctx2, cancel2 := withRefreshTokenBudget(context.Background(), entry)
	defer cancel2()
	got, _ := ctx2.Deadline()
	if !got.Equal(entry.Add(oauthRefreshTokenBudget)) {
		t.Fatalf("截止应为入口+10s，得到 %v", got)
	}
}

// 回归：正常轮换成功且带禁缓存头。
func TestOAuthTokenRefreshSuccess(t *testing.T) {
	env := setupOAuthHandlerTestEnv(t, staticPublicURL("https://fs.example.com"))
	raw, client, _ := env.seedRefreshGrant(t)
	rec := postTokenForm(t, env.handler, nil, refreshForm(client.ClientID, raw))
	assertNoStoreHeaders(t, rec)
	if rec.Code != http.StatusOK {
		t.Fatalf("正常刷新应 200，得到 %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"access_token":"fsm_`) ||
		!strings.Contains(rec.Body.String(), `"refresh_token":"fsn_`) {
		t.Fatalf("响应形状错误: %s", rec.Body.String())
	}
}
