package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"gorm.io/gorm"
)

// OAuthRepository OAuth 2.1 授权服务（INT-222）的存储面：客户端注册、授权
// 总账、授权码与 access/refresh 令牌。事务闭包内只用 tx 句柄（单连接池规则，
// 见 docs/internal/auth.md）。
type OAuthRepository struct {
	db *gorm.DB
}

func NewOAuthRepository(db *gorm.DB) *OAuthRepository {
	return &OAuthRepository{db: db}
}

// Transaction 单连接池事务边界：闭包内只用 tx 句柄（见 docs/internal/auth.md）。
func (r *OAuthRepository) Transaction(fn func(tx *gorm.DB) error) error {
	return r.db.Transaction(fn)
}

// ErrOAuthTxRetryExhausted 锁竞争重试耗尽：尝试上限内始终是可重试的
// SQLite 锁错误。调用方按 errors.Is 判定，底层锁错误仍在错误链里。
var ErrOAuthTxRetryExhausted = errors.New("oauth 事务锁重试耗尽")

// TransactionWithRetry 在锁竞争（含 WAL 下的 SQLITE_BUSY_SNAPSHOT）时整体
// 重试事务：并发轮换/重放场景必须先让「撤销家族」有机会提交，不能因为
// 写快照冲突把撤销一起回滚掉。事务已回滚，重试不会重复产生令牌。
func (r *OAuthRepository) TransactionWithRetry(fn func(tx *gorm.DB) error) error {
	return r.TransactionWithRetryContext(context.Background(), fn)
}

// TransactionWithRetryContext 同 TransactionWithRetry，但每次尝试与重试退避
// 都受 ctx 控制：连接等待、语句执行期间已取消/到期就不再开始下一次尝试。
// 取消时把 ctx.Err() 原样返回（便于 errors.Is 判定），不包成锁冲突——包括
// 最后一次尝试撞锁、但 ctx 同时已取消的情况；只有 ctx 未取消时的锁重试耗尽
// 才把底层错误包上 ErrOAuthTxRetryExhausted 返回。
func (r *OAuthRepository) TransactionWithRetryContext(ctx context.Context, fn func(tx *gorm.DB) error) error {
	const attempts = 3
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err = r.db.WithContext(ctx).Transaction(fn)
		if err == nil || !isRetryableOAuthTxError(err) {
			return err
		}
		if attempt < attempts-1 {
			select {
			case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("%w: %w", ErrOAuthTxRetryExhausted, err)
}

// isRetryableOAuthTxError 只服务令牌家族事务：WAL 下的 SQLITE_BUSY_SNAPSHOT
// 与普通锁竞争都值得整体重试；不复用日志上传的锁判定，避免语义互相牵连。
func isRetryableOAuthTxError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

// ---- 客户端（RFC 7591 动态注册） ----

func (r *OAuthRepository) CreateClient(client *model.OAuthClient) error {
	return r.db.Create(client).Error
}

func (r *OAuthRepository) FindClient(clientID string) (*model.OAuthClient, error) {
	var client model.OAuthClient
	err := r.db.Where("client_id = ?", clientID).First(&client).Error
	if err != nil {
		return nil, err
	}
	return &client, nil
}

// FindClientTx 事务内读客户端（单连接池规则：事务闭包内不得走池根）。
func (r *OAuthRepository) FindClientTx(tx *gorm.DB, clientID string) (*model.OAuthClient, error) {
	var client model.OAuthClient
	if err := tx.Where("client_id = ?", clientID).First(&client).Error; err != nil {
		return nil, err
	}
	return &client, nil
}

// ---- 授权总账 ----

// UpsertAuthorizationTx 同一事务里 upsert 该 (user, client) 的授权：重授权
// 覆盖 scopes 并清掉吊销标记。返回总账行 ID（调用方据此挂授权码）。
func (r *OAuthRepository) UpsertAuthorizationTx(tx *gorm.DB, auth *model.OAuthAuthorization) (string, error) {
	var existing model.OAuthAuthorization
	err := tx.Where("user_id = ? AND client_id = ?", auth.UserID, auth.ClientID).First(&existing).Error
	if err == nil {
		res := tx.Model(&model.OAuthAuthorization{}).
			Where("id = ?", existing.ID).
			Updates(map[string]any{"scopes": auth.Scopes, "revoked_at": nil, "created_at": auth.CreatedAt})
		if res.Error != nil {
			return "", res.Error
		}
		// 权限档变化（含缩权）：同一事务吊销该授权名下旧令牌、作废未消费旧
		// 授权码——否则旧 fsm_/fsn_ 令牌仍持有变更前的 scope，权限超出本次
		// 授权选定的项目与读写档（审查 P2：缩权重授权必须即时收权）。
		if !scopeSetsEqual(existing.Scopes, auth.Scopes) {
			now := time.Now()
			if err := revokeTokensByAuthorizationTx(tx, existing.ID, now); err != nil {
				return "", err
			}
			if err := invalidateCodesByAuthorizationTx(tx, existing.ID, now); err != nil {
				return "", err
			}
		}
		return existing.ID, nil
	}
	if err != gorm.ErrRecordNotFound {
		return "", err
	}
	if err := tx.Create(auth).Error; err != nil {
		return "", err
	}
	return auth.ID, nil
}

// AuthorizationWithClient 按授权清单投影取授权 + 客户端名。
type AuthorizationWithClient struct {
	model.OAuthAuthorization
	ClientName string
}

func (r *OAuthRepository) ListAuthorizations(userID string) ([]AuthorizationWithClient, error) {
	var rows []AuthorizationWithClient
	err := r.db.
		Table("oauth_authorizations AS a").
		Select("a.*, c.client_name AS client_name").
		Joins("JOIN oauth_clients AS c ON c.client_id = a.client_id").
		Where("a.user_id = ? AND a.revoked_at IS NULL", userID).
		Order("a.created_at DESC").
		Scan(&rows).Error
	return rows, err
}

// RevokeAuthorization 吊销授权 + 该授权下全部 access/refresh 令牌（即时生效）。
// 返回是否命中（非本人或不存在的 id 返回 false）。
func (r *OAuthRepository) RevokeAuthorization(id, userID string) (bool, error) {
	now := time.Now()
	var hit bool
	err := r.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.OAuthAuthorization{}).
			Where("id = ? AND user_id = ? AND revoked_at IS NULL", id, userID).
			Update("revoked_at", now)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		hit = true
		if err := revokeTokensByAuthorizationTx(tx, id, now); err != nil {
			return err
		}
		// 未消费的授权码一并作废：否则同一 scope 重授权清掉 revoked_at 后，
		// 撤销前签发的旧码又能换出新令牌。
		return invalidateCodesByAuthorizationTx(tx, id, now)
	})
	return hit, err
}

// RevokeAllForUserTx 同一事务里吊销该用户全部 OAuth 授权与令牌（改密联动）。
func (r *OAuthRepository) RevokeAllForUserTx(tx *gorm.DB, userID string) error {
	now := time.Now()
	if err := tx.Model(&model.OAuthAuthorization{}).
		Where("user_id = ? AND revoked_at IS NULL", userID).
		Update("revoked_at", now).Error; err != nil {
		return err
	}
	if err := tx.Model(&model.OAuthAccessToken{}).
		Where("user_id = ? AND revoked_at IS NULL", userID).
		Update("revoked_at", now).Error; err != nil {
		return err
	}
	if err := tx.Model(&model.OAuthRefreshToken{}).
		Where("user_id = ? AND revoked_at IS NULL", userID).
		Update("revoked_at", now).Error; err != nil {
		return err
	}
	return tx.Model(&model.OAuthAuthorizationCode{}).
		Where("user_id = ? AND used_at IS NULL", userID).
		Update("used_at", now).Error
}

func revokeTokensByAuthorizationTx(tx *gorm.DB, authorizationID string, now time.Time) error {
	if err := tx.Model(&model.OAuthAccessToken{}).
		Where("authorization_id = ? AND revoked_at IS NULL", authorizationID).
		Update("revoked_at", now).Error; err != nil {
		return err
	}
	return tx.Model(&model.OAuthRefreshToken{}).
		Where("authorization_id = ? AND revoked_at IS NULL", authorizationID).
		Update("revoked_at", now).Error
}

// invalidateCodesByAuthorizationTx 作废该授权下未消费的授权码（缩权重授权时
// 同事务调用，防止旧码换出持旧 scope 的新令牌）。
func invalidateCodesByAuthorizationTx(tx *gorm.DB, authorizationID string, now time.Time) error {
	return tx.Model(&model.OAuthAuthorizationCode{}).
		Where("authorization_id = ? AND used_at IS NULL", authorizationID).
		Update("used_at", now).Error
}

// scopeSetsEqual 精确集合相等（顺序无关）：scope 串由 BuildOAuthScopes 归一
// 生成，这里只判「集合是否真的变了」，避免同集合不同顺序触发误吊销。
func scopeSetsEqual(a, b string) bool {
	setA, setB := scopeSet(a), scopeSet(b)
	if len(setA) != len(setB) {
		return false
	}
	for s := range setA {
		if !setB[s] {
			return false
		}
	}
	return true
}

// scopeSet 把 scope 串拆成集合。
func scopeSet(scopes string) map[string]bool {
	set := make(map[string]bool)
	for _, s := range strings.Fields(scopes) {
		set[s] = true
	}
	return set
}

// ---- 授权码 ----

// CreateAuthorizationCodeTx 授权提交事务内写码。
func (r *OAuthRepository) CreateAuthorizationCodeTx(tx *gorm.DB, code *model.OAuthAuthorizationCode) error {
	return tx.Create(code).Error
}

// FindAuthorizationCodeTx 事务内读码（token 事务用它把码换令牌）。
func (r *OAuthRepository) FindAuthorizationCodeTx(tx *gorm.DB, codeHash string) (*model.OAuthAuthorizationCode, error) {
	var code model.OAuthAuthorizationCode
	err := tx.Where("code_hash = ?", codeHash).First(&code).Error
	if err != nil {
		return nil, err
	}
	return &code, nil
}

// ConsumeAuthorizationCodeTx 原子置 used_at：重放时 RowsAffected=0。
func (r *OAuthRepository) ConsumeAuthorizationCodeTx(tx *gorm.DB, id string) (bool, error) {
	now := time.Now()
	res := tx.Model(&model.OAuthAuthorizationCode{}).
		Where("id = ? AND used_at IS NULL", id).
		Update("used_at", now)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// ---- access / refresh 令牌 ----

func (r *OAuthRepository) CreateAccessTokenTx(tx *gorm.DB, token *model.OAuthAccessToken) error {
	return tx.Create(token).Error
}

func (r *OAuthRepository) CreateRefreshTokenTx(tx *gorm.DB, token *model.OAuthRefreshToken) error {
	return tx.Create(token).Error
}

func (r *OAuthRepository) FindAccessTokenByHash(tokenHash string) (*model.OAuthAccessToken, error) {
	var token model.OAuthAccessToken
	err := r.db.Where("token_hash = ? AND expires_at > ? AND revoked_at IS NULL", tokenHash, time.Now()).First(&token).Error
	if err != nil {
		return nil, err
	}
	return &token, nil
}

// FindRefreshTokenByHashTx 事务内读 refresh token：**不过滤** rotated/revoked/
// expired——令牌家族的重用识别必须看到已轮换行，状态由 service 按顺序判断
// （先客户端与资源，再 rotated 重用撤销，再 revoked/expired 拒绝）。
func (r *OAuthRepository) FindRefreshTokenByHashTx(tx *gorm.DB, tokenHash string) (*model.OAuthRefreshToken, error) {
	var token model.OAuthRefreshToken
	err := tx.Where("token_hash = ?", tokenHash).First(&token).Error
	if err != nil {
		return nil, err
	}
	return &token, nil
}

// MarkRefreshTokenRotatedTx 刷新轮换栅栏：条件标记 rotated_at（未轮换且未
// 吊销）。RowsAffected=1 才继续签发后继；并发下只有一次能成功。
func (r *OAuthRepository) MarkRefreshTokenRotatedTx(tx *gorm.DB, currentID string) (bool, error) {
	res := tx.Model(&model.OAuthRefreshToken{}).
		Where("id = ? AND rotated_at IS NULL AND revoked_at IS NULL", currentID).
		Update("rotated_at", time.Now())
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// RevokeTokenFamilyTx 撤销一个令牌家族（家族 ID = 首次换码的授权码行 ID）：
// 该家族下全部活跃 access/refresh 一次性吊销。用于已轮换令牌/已消费授权码
// 被再次提交时的重用处置；不影响同一授权下的其他家族。
func (r *OAuthRepository) RevokeTokenFamilyTx(tx *gorm.DB, familyID string, now time.Time) error {
	if familyID == "" {
		return nil
	}
	if err := tx.Model(&model.OAuthAccessToken{}).
		Where("family_id = ? AND revoked_at IS NULL", familyID).
		Update("revoked_at", now).Error; err != nil {
		return err
	}
	return tx.Model(&model.OAuthRefreshToken{}).
		Where("family_id = ? AND revoked_at IS NULL", familyID).
		Update("revoked_at", now).Error
}
