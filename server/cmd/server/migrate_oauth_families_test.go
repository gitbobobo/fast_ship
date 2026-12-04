package main

import (
	"testing"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// OAuth 令牌家族迁移（INT-245 C）：旧 code/access/refresh 失效，新行不动，
// DCR 注册与用户授权清单保留并回填能力列，重复启动幂等。
func TestMigrateOAuthTokenFamilies(t *testing.T) {
	db, err := openMigrationTestDB(t)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(
		&model.User{},
		&model.OAuthClient{},
		&model.OAuthAuthorization{},
		&model.OAuthAuthorizationCode{},
		&model.OAuthAccessToken{},
		&model.OAuthRefreshToken{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	now := time.Now()
	userID := uuid.NewString()
	if err := db.Create(&model.User{ID: userID, Username: "u", Email: "u@example.com", PasswordHash: "x", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	// 旧注册：能力列为空（模拟本任务前的表结构）。
	legacyClientID := uuid.NewString()
	if err := db.Exec(`INSERT INTO oauth_clients (client_id, client_name, redirect_uris, response_types, grant_types, created_at) VALUES (?, 'legacy', '[]', '', '', ?)`, legacyClientID, now).Error; err != nil {
		t.Fatalf("insert legacy client: %v", err)
	}
	// 新注册：显式能力列，不应被改写。
	newClientID := uuid.NewString()
	if err := db.Create(&model.OAuthClient{
		ClientID: newClientID, ClientName: "new", RedirectURIs: "[]",
		ResponseTypes: "code", GrantTypes: "authorization_code", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert new client: %v", err)
	}

	authID := uuid.NewString()
	if err := db.Create(&model.OAuthAuthorization{ID: authID, UserID: userID, ClientID: legacyClientID, Scopes: "project:" + uuid.NewString() + ":read", CreatedAt: now}).Error; err != nil {
		t.Fatalf("insert authorization: %v", err)
	}

	// 旧授权码（resource 空）与旧 access/refresh（family_id 空）。
	legacyCode := &model.OAuthAuthorizationCode{
		ID: uuid.NewString(), CodeHash: "legacy-code", UserID: userID, ClientID: legacyClientID,
		AuthorizationID: authID, RedirectURI: "https://client.example.com/cb",
		Scope: "project:" + uuid.NewString() + ":read", CodeChallenge: "x",
		ExpiresAt: now.Add(time.Minute), CreatedAt: now,
	}
	legacyAccess := &model.OAuthAccessToken{
		ID: uuid.NewString(), TokenHash: "legacy-access", UserID: userID, ClientID: legacyClientID,
		AuthorizationID: authID, Scope: "project:x:read", ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	legacyRefresh := &model.OAuthRefreshToken{
		ID: uuid.NewString(), TokenHash: "legacy-refresh", UserID: userID, ClientID: legacyClientID,
		AuthorizationID: authID, Scope: "project:x:read", ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	// 新实现签发的令牌：family_id/resource 非空，不应被吊销。
	newAccess := &model.OAuthAccessToken{
		ID: uuid.NewString(), TokenHash: "new-access", UserID: userID, ClientID: legacyClientID,
		AuthorizationID: authID, FamilyID: "fam-1", Resource: "https://fs.example.com/mcp",
		Scope: "project:x:read", ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	newCode := &model.OAuthAuthorizationCode{
		ID: uuid.NewString(), CodeHash: "new-code", UserID: userID, ClientID: legacyClientID,
		AuthorizationID: authID, RedirectURI: "https://client.example.com/cb",
		Scope: "project:x:read", Resource: "https://fs.example.com/mcp", CodeChallenge: "x",
		ExpiresAt: now.Add(time.Minute), CreatedAt: now,
	}
	for _, row := range []any{legacyCode, legacyAccess, legacyRefresh, newAccess, newCode} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// 迁移跑两遍：第二遍必须无变化（幂等）。
	for i := 0; i < 2; i++ {
		if err := migrateOAuthTokenFamilies(db, zap.NewNop()); err != nil {
			t.Fatalf("migrate run %d: %v", i, err)
		}
	}

	var client model.OAuthClient
	if err := db.Where("client_id = ?", legacyClientID).First(&client).Error; err != nil {
		t.Fatalf("load legacy client: %v", err)
	}
	if client.ResponseTypes != "code" || client.GrantTypes != "authorization_code refresh_token" {
		t.Fatalf("旧注册能力回填错误: %+v", client)
	}
	var newClient model.OAuthClient
	if err := db.Where("client_id = ?", newClientID).First(&newClient).Error; err != nil {
		t.Fatalf("load new client: %v", err)
	}
	if newClient.GrantTypes != "authorization_code" {
		t.Fatalf("新注册的 grant_types 不应被改写: %q", newClient.GrantTypes)
	}

	// 用户授权清单保留。
	var authCount int64
	db.Model(&model.OAuthAuthorization{}).Where("id = ?", authID).Count(&authCount)
	if authCount != 1 {
		t.Fatalf("用户授权清单应保留")
	}

	var code model.OAuthAuthorizationCode
	if err := db.First(&code, "id = ?", legacyCode.ID).Error; err != nil {
		t.Fatalf("load legacy code: %v", err)
	}
	if code.UsedAt == nil {
		t.Fatalf("旧授权码应被作废")
	}
	var access model.OAuthAccessToken
	if err := db.First(&access, "id = ?", legacyAccess.ID).Error; err != nil {
		t.Fatalf("load legacy access: %v", err)
	}
	if access.RevokedAt == nil || access.FamilyID != "" {
		t.Fatalf("旧 access 应吊销且保持可区分（family_id 空）: %+v", access)
	}
	var refresh model.OAuthRefreshToken
	if err := db.First(&refresh, "id = ?", legacyRefresh.ID).Error; err != nil {
		t.Fatalf("load legacy refresh: %v", err)
	}
	if refresh.RevokedAt == nil || refresh.RotatedAt != nil {
		t.Fatalf("旧 refresh 应记为已撤销（不是已轮换）: %+v", refresh)
	}

	var keptAccess model.OAuthAccessToken
	if err := db.First(&keptAccess, "id = ?", newAccess.ID).Error; err != nil {
		t.Fatalf("load new access: %v", err)
	}
	if keptAccess.RevokedAt != nil {
		t.Fatalf("新实现签发的 access 不应被迁移吊销")
	}
	var keptCode model.OAuthAuthorizationCode
	if err := db.First(&keptCode, "id = ?", newCode.ID).Error; err != nil {
		t.Fatalf("load new code: %v", err)
	}
	if keptCode.UsedAt != nil {
		t.Fatalf("新实现签发的授权码不应被迁移作废")
	}
}
