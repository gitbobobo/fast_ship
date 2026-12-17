package model

import "time"

// IssueCommentDraftStatus 是 MCP 提请的 GitHub 评论草稿状态机（INT-252）。
//
//	pending ──reject──▶ rejected
//	   │
//	   └──publish（条件更新，恰好一行）──▶ sending ──远端成功──▶ published
//	                                            ├──明确未发送失败──▶ failed
//	                                            └──结果不明──▶ unknown ──已核对归档──▶ archived
//
// invalidated 是发布前复核发现目标/账号/正文快照不符的终态。终态不可复用：
// rejected / failed / invalidated / published 不会被任何路径改回 pending，
// 重提请只会新建草稿。
type IssueCommentDraftStatus string

const (
	// IssueCommentDraftStatusPending 已落草稿，等待项目所有者人工确认。
	IssueCommentDraftStatusPending IssueCommentDraftStatus = "pending"
	// IssueCommentDraftStatusSending 已通过条件更新抢占为发送中；同一时刻至多
	// 一个请求持有该状态，持有者才允许发出远端写请求。
	IssueCommentDraftStatusSending IssueCommentDraftStatus = "sending"
	// IssueCommentDraftStatusPublished 远端已确认创建，本地已记录远端评论 ID/URL。
	IssueCommentDraftStatusPublished IssueCommentDraftStatus = "published"
	// IssueCommentDraftStatusFailed 远端明确拒绝（4xx 等确定未创建），可重新提请。
	IssueCommentDraftStatusFailed IssueCommentDraftStatus = "failed"
	// IssueCommentDraftStatusUnknown 结果不明（超时/断连/5xx）；禁止重试，
	// 须人工到 GitHub 核对后归档。
	IssueCommentDraftStatusUnknown IssueCommentDraftStatus = "unknown"
	// IssueCommentDraftStatusRejected 所有者拒绝，不发送。
	IssueCommentDraftStatusRejected IssueCommentDraftStatus = "rejected"
	// IssueCommentDraftStatusArchived unknown 经所有者核对后归档。
	IssueCommentDraftStatusArchived IssueCommentDraftStatus = "archived"
	// IssueCommentDraftStatusInvalidated 发布前复核发现快照不符（换绑仓库、
	// 账号变化、正文被篡改、Issue 已非 GitHub 来源等），不发送。
	IssueCommentDraftStatusInvalidated IssueCommentDraftStatus = "invalidated"
)

// IssueCommentDraft 是 MCP 提请发送的 GitHub 评论草稿。
//
// 草稿不存 token：发送时用项目当时配置的凭据现取。写入的快照只用于发布前
// 复核——仓库/Issue/账号任一变化都让草稿失效，不做「按新目标重发」。
type IssueCommentDraft struct {
	ID string `gorm:"type:text;primaryKey" json:"id"`
	// ProjectID / IssueID / RequestedByUserID 是归属三元组；GET 只按
	// (issue_id, requested_by_user_id) 列出当前自己的草稿。
	ProjectID         string `gorm:"type:text;not null;index" json:"project_id"`
	IssueID           string `gorm:"type:text;not null;index:idx_issue_comment_drafts_issue_user" json:"issue_id"`
	RequestedByUserID string `gorm:"type:text;not null;index:idx_issue_comment_drafts_issue_user" json:"requested_by_user_id"`

	// ---- 目标快照（发布前逐项复核）----
	RepoID      int64  `gorm:"not null;default:0" json:"repo_id"`
	RepoOwner   string `gorm:"type:text" json:"repo_owner"`
	RepoName    string `gorm:"type:text" json:"repo_name"`
	IssueNumber int    `gorm:"not null;default:0" json:"issue_number"`
	// RemoteIssueID 是远端 Issue 数字 ID：只换绑同名仓库时 owner/repo 与
	// number 都可能巧合相同，数字 ID 能识别出这是另一个 Issue。
	RemoteIssueID int64 `gorm:"not null;default:0" json:"remote_issue_id"`

	// ---- 发送账号快照（发布前重新查 /user 复核）----
	ActorID    int64  `gorm:"not null;default:0" json:"actor_id"`
	ActorLogin string `gorm:"type:text" json:"actor_login"`

	// Body 是 TrimSpace 后的 Markdown 原文，也是唯一待发内容；BodySHA256 是
	// 发布前复核「没人改过草稿」的摘要。
	Body       string `gorm:"type:text;not null" json:"body"`
	BodySHA256 string `gorm:"type:text;not null" json:"body_sha256"`

	Status IssueCommentDraftStatus `gorm:"type:text;not null;index" json:"status"`

	CreatedAt time.Time `gorm:"not null;index" json:"created_at"`
	// ExpiresAt 是提请时刻 +24h；过期按时间即时生效，不依赖定时任务。
	ExpiresAt time.Time `gorm:"not null" json:"expires_at"`
	// SendingAt 是抢占 sending 的时刻：超过 2 分钟仍为 sending 视为结果不明。
	SendingAt *time.Time `json:"sending_at"`
	// HandledAt / HandledByUserID 记录最后状态流转（发布/拒绝/归档）的时间与人。
	HandledAt       *time.Time `json:"handled_at"`
	HandledByUserID string     `gorm:"type:text" json:"handled_by_user_id"`

	RemoteCommentID  int64  `gorm:"not null;default:0" json:"remote_comment_id"`
	RemoteCommentURL string `gorm:"type:text" json:"remote_comment_url"`
	// ErrorCategory 是脱敏错误类别（github_4xx / unknown_result / invalidated 等），
	// 不含远端原始报文与凭据。
	ErrorCategory string `gorm:"type:text" json:"error_category"`

	Issue Issue `gorm:"foreignKey:IssueID;constraint:OnDelete:CASCADE" json:"-"`
}

func (IssueCommentDraft) TableName() string {
	return "issue_comment_drafts"
}

// IsUndecided 报告草稿是否仍需所有者处理（列表恒包含这些状态，不受时间窗约束）。
func (s IssueCommentDraftStatus) IsUndecided() bool {
	switch s {
	case IssueCommentDraftStatusPending, IssueCommentDraftStatusSending, IssueCommentDraftStatusUnknown:
		return true
	default:
		return false
	}
}
