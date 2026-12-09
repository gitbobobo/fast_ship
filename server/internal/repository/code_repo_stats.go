package repository

import (
	"strings"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"gorm.io/gorm"
)

// CodeProjectRef 项目代码仓绑定的最小视图：采集轮取全部绑定项目、仪表盘
// 取当前用户项目共用同一形状。CodeOwner/CodeRepo 空串 = 未绑定代码仓。
type CodeProjectRef struct {
	ProjectID         string `gorm:"column:project_id"`
	ProjectName       string `gorm:"column:project_name"`
	CodeIntegrationID string `gorm:"column:code_integration_id"`
	CodeOwner         string `gorm:"column:code_github_owner"`
	CodeRepo          string `gorm:"column:code_github_repo"`
}

// CodeRepoStatsRepository 代码仓统计仓储（INT-250）：采集轮的读写与仪表盘
// 只读共用。表由 AutoMigrate 建（code_repo_syncs / code_repo_daily_changes），
// 键结构见 model：前者 repo_key 主键，后者 (repo_key, date) 复合主键，前缀
// 查询天然走主键，无额外索引。
type CodeRepoStatsRepository struct {
	db *gorm.DB
}

func NewCodeRepoStatsRepository(db *gorm.DB) *CodeRepoStatsRepository {
	return &CodeRepoStatsRepository{db: db}
}

// EnsureSyncRow 采集轮开工前认领仓库：行不存在则建 status=cloning 的行
// （读侧立刻能看到「采集中」）；已有行不动——ready 行的统计在重采期间保持
// 可读，避免每小时一次的闪烁。
func (r *CodeRepoStatsRepository) EnsureSyncRow(repoKey, integrationID, owner, repo string, now time.Time) error {
	var count int64
	if err := r.db.Model(&model.CodeRepoSync{}).Where("repo_key = ?", repoKey).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	row := &model.CodeRepoSync{
		RepoKey:       repoKey,
		IntegrationID: integrationID,
		Owner:         owner,
		Repo:          repo,
		Status:        model.CodeRepoSyncStatusCloning,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	return r.db.Create(row).Error
}

// SaveSyncResult 统计成功落库：状态转 ready，语言明细按 codestats.Language
// 的 JSON 形状原样存（读侧再解析），HeadSHA 与 StatsSHA 在统计成功时相等。
// 逐日行同事务整表覆盖：两张表写一半就断电会让新 HEAD 配旧日序列，而下一轮
// 看到 stats_sha 已是最新就不再重算，脏数据会永久留下。
func (r *CodeRepoStatsRepository) SaveSyncResult(
	repoKey, defaultBranch, headSHA, languagesJSON string,
	codeLines, sizeBytes int64,
	daily []model.CodeRepoDailyChange,
	now time.Time,
) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.CodeRepoSync{}).Where("repo_key = ?", repoKey).
			Updates(map[string]any{
				"status":           model.CodeRepoSyncStatusReady,
				"error_message":    "",
				"default_branch":   defaultBranch,
				"head_sha":         headSHA,
				"stats_sha":        headSHA,
				"code_lines":       codeLines,
				"languages_json":   languagesJSON,
				"size_bytes":       sizeBytes,
				"last_synced_at":   now,
				"stats_updated_at": now,
				"updated_at":       now,
			}).Error; err != nil {
			return err
		}
		return replaceDaily(tx, repoKey, daily)
	})
}

// MarkSyncStatus 只翻状态与错误信息（failed/too_large/cloning），统计字段
// 保持原值；last_synced_at 记录本轮到过这个仓库的时刻。
func (r *CodeRepoStatsRepository) MarkSyncStatus(repoKey, status, errorMessage string, now time.Time) error {
	return r.db.Model(&model.CodeRepoSync{}).Where("repo_key = ?", repoKey).
		Updates(map[string]any{
			"status":         status,
			"error_message":  errorMessage,
			"last_synced_at": now,
			"updated_at":     now,
		}).Error
}

// MarkSyncedAt HEAD 未变化的轮次只推进 last_synced_at（数据没换，统计时刻
// 不动——读侧的「统计新鲜度」语义不受空轮影响）。
func (r *CodeRepoStatsRepository) MarkSyncedAt(repoKey string, now time.Time) error {
	return r.db.Model(&model.CodeRepoSync{}).Where("repo_key = ?", repoKey).
		Updates(map[string]any{"last_synced_at": now, "updated_at": now}).Error
}

// replaceDaily 整表覆盖某仓库的 30 天逐日行（采集产出已是全窗口形状）。
// 行少（≤31 行）直接先删后插；空日期行跳过——脏产出不因撞复合主键打穿
// 整段覆盖。
func replaceDaily(tx *gorm.DB, repoKey string, rows []model.CodeRepoDailyChange) error {
	if err := tx.Where("repo_key = ?", repoKey).Delete(&model.CodeRepoDailyChange{}).Error; err != nil {
		return err
	}
	for i := range rows {
		if rows[i].Date == "" {
			continue
		}
		if rows[i].RepoKey == "" {
			rows[i].RepoKey = repoKey
		}
		if err := tx.Create(&rows[i]).Error; err != nil {
			return err
		}
	}
	return nil
}

// DeleteByRepoKeys 删除仓库的采集行与逐日行（清理无引用克隆时同步删账）。
func (r *CodeRepoStatsRepository) DeleteByRepoKeys(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("repo_key IN ?", keys).Delete(&model.CodeRepoSync{}).Error; err != nil {
			return err
		}
		return tx.Where("repo_key IN ?", keys).Delete(&model.CodeRepoDailyChange{}).Error
	})
}

// ListByRepoKeys 仪表盘读侧：按 repo_key 批量取采集状态与统计结果。
func (r *CodeRepoStatsRepository) ListByRepoKeys(keys []string) ([]model.CodeRepoSync, error) {
	if len(keys) == 0 {
		return []model.CodeRepoSync{}, nil
	}
	var rows []model.CodeRepoSync
	err := r.db.Where("repo_key IN ?", keys).Find(&rows).Error
	return rows, err
}

// ListDailyByRepoKeys 仪表盘读侧：按 repo_key 批量取逐日增删行。
func (r *CodeRepoStatsRepository) ListDailyByRepoKeys(keys []string) ([]model.CodeRepoDailyChange, error) {
	if len(keys) == 0 {
		return []model.CodeRepoDailyChange{}, nil
	}
	var rows []model.CodeRepoDailyChange
	err := r.db.Where("repo_key IN ?", keys).Find(&rows).Error
	return rows, err
}

// ListAllSyncKeys 采集行里记录的全部 repo_key（含已无克隆的）：清理孤儿行
// 不能只看磁盘目录——凭证失败、首次克隆就失败的仓库只有行没有目录。
func (r *CodeRepoStatsRepository) ListAllSyncKeys() ([]string, error) {
	var keys []string
	err := r.db.Model(&model.CodeRepoSync{}).Pluck("repo_key", &keys).Error
	return keys, err
}

// ListBoundProjects 采集轮的仓库全集：显式绑定代码仓的项目（owner/repo 非空）。
// 不看搁置状态——搁置项目仍引用克隆，删了克隆恢复时要整个重来。
func (r *CodeRepoStatsRepository) ListBoundProjects() ([]CodeProjectRef, error) {
	var rows []CodeProjectRef
	err := r.db.
		Table("projects").
		Select("id AS project_id, name AS project_name, code_integration_id, code_github_owner, code_github_repo").
		Where("code_github_owner != '' AND code_github_repo != ''").
		Order("created_at ASC").
		Scan(&rows).Error
	return rows, err
}

// ListUserProjects 仪表盘读侧：当前用户全部未搁置项目（含未绑定代码仓的，
// 代码变更卡要给它们标注不可选原因）。
func (r *CodeRepoStatsRepository) ListUserProjects(userID string) ([]CodeProjectRef, error) {
	var rows []CodeProjectRef
	err := r.db.
		Table("projects AS p").
		Select("p.id AS project_id, p.name AS project_name, p.code_integration_id, p.code_github_owner, p.code_github_repo").
		Where("p.user_id = ?", userID).
		Where(projectNotShelvedSQL("p"), time.Now().UTC()).
		Order("p.name ASC").
		Scan(&rows).Error
	return rows, err
}

// CodeRepoKey 归一的部署内唯一仓库键：<integrationID>/<owner>/<repo> 小写；
// 空集成 = 内置 github-default。采集与读侧都从这里取键，大小写不敏感归一
// 防止同一仓库因大小写差异被当成两个。
func CodeRepoKey(integrationID, owner, repo string) string {
	if strings.TrimSpace(integrationID) == "" {
		integrationID = model.ForgeIntegrationBuiltinGitHubID
	}
	return strings.ToLower(integrationID) + "/" + strings.ToLower(owner) + "/" + strings.ToLower(repo)
}
