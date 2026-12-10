package model

import "time"

// 代码仓统计（INT-250）：采集器每小时对部署内被项目引用的代码仓做裸克隆 +
// scc 统计 + 近 30 天 numstat，结果落这两张表；仪表盘只读它们，绝不现场统计。

// CodeRepoSync 状态机：pending（无行）→ cloning（采集轮已认领）→
// ready / failed / too_large。StatsSHA 是产出当前统计的提交；HeadSHA 是
// 采集时远端默认分支 HEAD（两者只在统计成功后相等）。
const (
	CodeRepoSyncStatusPending  = "pending"
	CodeRepoSyncStatusCloning  = "cloning"
	CodeRepoSyncStatusReady    = "ready"
	CodeRepoSyncStatusFailed   = "failed"
	CodeRepoSyncStatusTooLarge = "too_large"
)

// CodeRepoSync 一行 = 一个部署内唯一的代码库（repo_key = <集成>/<owner>/<repo>
// 小写）。多个项目引用同一仓库时共享一行；集成行删除后行保留（下一轮清理
// 阶段连同克隆目录一起删）。
type CodeRepoSync struct {
	// RepoKey 主键，同时是克隆目录相对名（<RootDir>/<repo_key>.git）。
	RepoKey string `gorm:"column:repo_key;type:text;primaryKey"`
	// IntegrationID 归一后的集成 ID（内置 github-default 或 forge_integrations.id）。
	IntegrationID string `gorm:"column:integration_id;type:text;not null"`
	Owner         string `gorm:"column:owner;type:text;not null"`
	Repo          string `gorm:"column:repo;type:text;not null"`
	Status        string `gorm:"column:status;type:text;not null"`
	ErrorMessage  string `gorm:"column:error_message;type:text"`
	DefaultBranch string `gorm:"column:default_branch;type:text"`
	// HeadSHA 采集时的远端默认分支 HEAD；StatsSHA 是产出当前统计的提交。
	HeadSHA   string `gorm:"column:head_sha;type:text"`
	StatsSHA  string `gorm:"column:stats_sha;type:text"`
	CodeLines int64  `gorm:"column:code_lines;not null;default:0"`
	// LanguagesJSON scc 结果原样 JSON：[{name,code,comment,blank,files}]。
	LanguagesJSON string `gorm:"column:languages_json;type:text"`
	SizeBytes     int64  `gorm:"column:size_bytes;not null;default:0"`
	// LastSyncedAt 最近一次成功完成克隆/fetch 的时刻（含 HEAD 无变化的轮次）；
	// StatsUpdatedAt 最近一次统计产出时刻。两个时间戳分开，读侧才知道数据多旧。
	LastSyncedAt   *time.Time `gorm:"column:last_synced_at"`
	StatsUpdatedAt *time.Time `gorm:"column:stats_updated_at"`
	CreatedAt      time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt      time.Time  `gorm:"not null" json:"updated_at"`
}

func (CodeRepoSync) TableName() string { return "code_repo_syncs" }

// CodeRepoDailyChange 逐日增删（近 30 天 UTC 日，缺日无行）。(repo_key, date)
// 复合主键同时覆盖按仓库取整段序列的前缀查询，无需额外索引。
type CodeRepoDailyChange struct {
	RepoKey   string `gorm:"column:repo_key;type:text;primaryKey"`
	Date      string `gorm:"column:date;type:text;primaryKey"` // YYYY-MM-DD（UTC）
	Additions int64  `gorm:"column:additions;not null;default:0"`
	Deletions int64  `gorm:"column:deletions;not null;default:0"`
}

func (CodeRepoDailyChange) TableName() string { return "code_repo_daily_changes" }
