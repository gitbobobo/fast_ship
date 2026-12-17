package repository

import (
	"errors"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"gorm.io/gorm"
)

// IssueCommentDraftRepository 是评论草稿表（INT-252）的读写面。
//
// 状态流转一律走条件更新（WHERE 里钉住起始状态），返回是否命中恰好一行：
// 发布路径据此保证「同一草稿只有一个请求拿到 sending」，因此远端只发一次。
type IssueCommentDraftRepository struct {
	db *gorm.DB
}

func NewIssueCommentDraftRepository(db *gorm.DB) *IssueCommentDraftRepository {
	return &IssueCommentDraftRepository{db: db}
}

func (r *IssueCommentDraftRepository) Transaction(fc func(tx *gorm.DB) error) error {
	return r.db.Transaction(fc)
}

func (r *IssueCommentDraftRepository) CreateTx(tx *gorm.DB, draft *model.IssueCommentDraft) error {
	return tx.Create(draft).Error
}

func (r *IssueCommentDraftRepository) FindByID(id string) (*model.IssueCommentDraft, error) {
	var draft model.IssueCommentDraft
	if err := r.db.Where("id = ?", id).First(&draft).Error; err != nil {
		return nil, err
	}
	return &draft, nil
}

// FindPendingDuplicateTx 查同用户同 Issue 同账号同正文的有效 pending 草稿。
// 调用方须在锁定 Issue 行的事务内调用，否则并发提单会各自查到空集。
func (r *IssueCommentDraftRepository) FindPendingDuplicateTx(tx *gorm.DB, issueID, userID string, actorID int64, bodySHA256 string, now time.Time) (*model.IssueCommentDraft, error) {
	var draft model.IssueCommentDraft
	err := tx.Where(
		"issue_id = ? AND requested_by_user_id = ? AND actor_id = ? AND body_sha256 = ? AND status = ? AND expires_at > ?",
		issueID, userID, actorID, bodySHA256, model.IssueCommentDraftStatusPending, now,
	).Order("created_at DESC").First(&draft).Error
	if err != nil {
		return nil, err
	}
	return &draft, nil
}

// FindBlockingDraftTx 查同用户同 Issue 同内容里「还没落定」的草稿：sending 与
// unknown。sending 窗口内再提请会造出第二条 pending，第一条发布成功后所有者
// 再确认第二条，远端就会出现两条一样的评论；unknown 未核对归档前同理。
func (r *IssueCommentDraftRepository) FindBlockingDraftTx(tx *gorm.DB, issueID, userID string, bodySHA256 string) (*model.IssueCommentDraft, error) {
	var draft model.IssueCommentDraft
	err := tx.Where(
		"issue_id = ? AND requested_by_user_id = ? AND body_sha256 = ? AND status IN ?",
		issueID, userID, bodySHA256,
		[]model.IssueCommentDraftStatus{model.IssueCommentDraftStatusSending, model.IssueCommentDraftStatusUnknown},
	).Order("created_at DESC").First(&draft).Error
	if err != nil {
		return nil, err
	}
	return &draft, nil
}

// ListByIssueAndUser 列当前用户的草稿：未决项恒包含（未过期的 pending / sending /
// unknown），其余只保留 since 之后的记录，最新在前。已过期的 pending 不算未决
// （它既不能发布也不能拒绝，按时间即时失效），只随 7 天窗口自然淡出。
func (r *IssueCommentDraftRepository) ListByIssueAndUser(issueID, userID string, now, since time.Time) ([]model.IssueCommentDraft, error) {
	var drafts []model.IssueCommentDraft
	err := r.db.Where(
		"issue_id = ? AND requested_by_user_id = ? AND ((status = ? AND expires_at > ?) OR status IN ? OR created_at >= ?)",
		issueID, userID,
		model.IssueCommentDraftStatusPending, now,
		[]model.IssueCommentDraftStatus{model.IssueCommentDraftStatusSending, model.IssueCommentDraftStatusUnknown},
		since,
	).Order("created_at DESC").Find(&drafts).Error
	if err != nil {
		return nil, err
	}
	return drafts, nil
}

// ClaimPendingForSending 把有效 pending 条件更新为 sending：恰好命中一行者才
// 允许发远端写请求。expires_at > now 写进 WHERE，过期草稿在这里被拒。
func (r *IssueCommentDraftRepository) ClaimPendingForSending(tx *gorm.DB, id, userID string, now time.Time) (bool, error) {
	res := tx.Model(&model.IssueCommentDraft{}).
		Where("id = ? AND requested_by_user_id = ? AND status = ? AND expires_at > ?",
			id, userID, model.IssueCommentDraftStatusPending, now).
		Updates(map[string]interface{}{
			"status":     model.IssueCommentDraftStatusSending,
			"sending_at": now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// Transition 按 from 状态条件更新到 to；命中一行返回 true。用于
// pending→rejected、sending→published/failed/unknown、unknown→archived。
func (r *IssueCommentDraftRepository) Transition(tx *gorm.DB, id string, from, to model.IssueCommentDraftStatus, cols map[string]interface{}) (bool, error) {
	updates := map[string]interface{}{"status": to}
	for k, v := range cols {
		updates[k] = v
	}
	res := tx.Model(&model.IssueCommentDraft{}).
		Where("id = ? AND status = ?", id, from).
		Updates(updates)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// MarkStaleSendingUnknown 把发送中超过 2 分钟仍未落终态的草稿标成 unknown：
// 进程中断或请求挂死的草稿不会永远停在 sending，读取时一并收口。
func (r *IssueCommentDraftRepository) MarkStaleSendingUnknown(before time.Time) error {
	return r.db.Model(&model.IssueCommentDraft{}).
		Where("status = ? AND sending_at IS NOT NULL AND sending_at <= ?", model.IssueCommentDraftStatusSending, before).
		Updates(map[string]interface{}{
			"status":         model.IssueCommentDraftStatusUnknown,
			"error_category": "stale_sending",
		}).Error
}

// LockIssueRowTx 在事务内对 Issue 行做一次无副作用写入，把「查重 + 建草稿」
// 串行化。SQLite 生产库单连接，事务本身已串行；显式锁行让语义不依赖连接池配置，
// 将来换并发方言时也成立。
func LockIssueRowTx(tx *gorm.DB, issueID string) error {
	res := tx.Model(&model.Issue{}).Where("id = ?", issueID).UpdateColumn("updated_at", gorm.Expr("updated_at"))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("issue row not found")
	}
	return nil
}
