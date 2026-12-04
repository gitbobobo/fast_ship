package main

import (
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

// migrateOAuthTokenFamilies 一次性迁移（INT-245 C）：令牌家族与资源绑定上线
// 前签发的 OAuth 凭证无法可靠回填家族与受众，直接失效；DCR 注册与用户授权
// 清单保留，旧注册回填生效的 response_types / grant_types。
//
// 幂等依据：新实现签发的行一定带 family_id（access/refresh）或 resource
// （authorization code），旧行这两列为空串——迁移只处理空串行，重复启动不会
// 反复改写。Web JWT、REST API Key 与其他令牌族不在本迁移范围内。
func migrateOAuthTokenFamilies(db *gorm.DB, logger *zap.Logger) error {
	now := time.Now()

	// 旧 DCR 注册（本任务前创建）没有能力列：按授权码 + 刷新令牌回填，用户
	// 不必重新注册客户端。
	clientRes := db.Exec(
		`UPDATE oauth_clients
		    SET response_types = CASE WHEN response_types = '' THEN 'code' ELSE response_types END,
		        grant_types = CASE WHEN grant_types = '' THEN 'authorization_code refresh_token' ELSE grant_types END
		  WHERE response_types = '' OR grant_types = ''`,
	)
	if clientRes.Error != nil {
		return clientRes.Error
	}

	// 旧授权码：resource 为空即迁移前签发，无法绑定资源/家族；置 used_at 让
	// 它们不能被兑换（新码一定带 resource）。
	codeRes := db.Exec(
		`UPDATE oauth_authorization_codes SET used_at = ? WHERE resource = '' AND used_at IS NULL`,
		now,
	)
	if codeRes.Error != nil {
		return codeRes.Error
	}

	// 旧 access/refresh：family_id 为空即迁移前签发；与改密/撤销授权语义一致，
	// 统一按吊销处理（rotated_at 保持 NULL，与新实现区分）。
	accessRes := db.Exec(
		`UPDATE oauth_access_tokens SET revoked_at = ? WHERE family_id = '' AND revoked_at IS NULL`,
		now,
	)
	if accessRes.Error != nil {
		return accessRes.Error
	}
	refreshRes := db.Exec(
		`UPDATE oauth_refresh_tokens SET revoked_at = ? WHERE family_id = '' AND revoked_at IS NULL`,
		now,
	)
	if refreshRes.Error != nil {
		return refreshRes.Error
	}

	if accessRes.RowsAffected > 0 || refreshRes.RowsAffected > 0 || codeRes.RowsAffected > 0 {
		logger.Warn("旧 OAuth 凭证已失效（令牌家族迁移），MCP 客户端需重新授权一次",
			zap.Int64("authorization_codes", codeRes.RowsAffected),
			zap.Int64("access_tokens", accessRes.RowsAffected),
			zap.Int64("refresh_tokens", refreshRes.RowsAffected),
		)
	}
	if clientRes.RowsAffected > 0 {
		logger.Info("OAuth 客户端能力回填完成", zap.Int64("clients", clientRes.RowsAffected))
	}
	return nil
}
