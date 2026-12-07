package repository

import (
	"fmt"

	"gorm.io/gorm"
)

// issue_sort_number 维护列表排序决胜键的派生列。

// issueSortNumberExprForNEW 是 issues 行的派生值表达式（引用 NEW.*）：
// github 来源取 meta.number（meta 缺行/number NULL 回落 sequence_number，
// 与旧 CASE 的 IS NOT NULL 分支逐位等价），其余取 sequence_number。
const issueSortNumberExprForNEW = `CASE
        WHEN NEW.source = 'github' THEN COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = NEW.id), NEW.sequence_number)
        ELSE NEW.sequence_number
    END`

// issueSortNumberTriggers 是五条触发器的期望定义（不含 IF NOT EXISTS，按
// sqlite_master 原文与期望串比对收敛，机制与 issueFTSDocTriggers 相同：改
// 定义只需改常量，存量库下次启动自动 DROP 重建）。
//
// UPDATE 触发器只盯 source/sequence_number 两列（UPDATE OF 按 SET 子句里的
// 列名匹配，不看值变没变），WHEN 再按值判断：gorm Save 全列写入但两列未变
// 时不重写；触发器自身回写 sort_number 的 UPDATE 不在盯防列上，recursive_
// triggers 开关两种取值下都不会循环。meta 触发器的 UPDATE 一律带
// source='github' 与 sort_number IS NOT 等值短路守卫：internal issue 与
// 无变化的同步 upsert 不付写放大。
var issueSortNumberTriggers = []struct {
	name   string
	create string
}{
	{"trg_issues_sort_number_insert", `CREATE TRIGGER trg_issues_sort_number_insert
AFTER INSERT ON issues
BEGIN
    UPDATE issues SET sort_number = ` + issueSortNumberExprForNEW + `
    WHERE id = NEW.id;
END`},
	{"trg_issues_sort_number_update", `CREATE TRIGGER trg_issues_sort_number_update
AFTER UPDATE OF source, sequence_number ON issues
WHEN OLD.source IS NOT NEW.source OR OLD.sequence_number IS NOT NEW.sequence_number
BEGIN
    UPDATE issues SET sort_number = ` + issueSortNumberExprForNEW + `
    WHERE id = NEW.id;
END`},
	{"trg_issue_github_meta_sort_number_insert", `CREATE TRIGGER trg_issue_github_meta_sort_number_insert
AFTER INSERT ON issue_github_meta
BEGIN
    UPDATE issues SET sort_number = COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = NEW.issue_id), sequence_number)
    WHERE id = NEW.issue_id AND source = 'github'
      AND sort_number IS NOT COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = NEW.issue_id), sequence_number);
END`},
	// issue_id 重绑（UpsertTx 的 AssignmentColumns 含 issue_id）：仅在 issue_id
	// 或 number 实际变化时触发；重绑时旧 issue 失去 number 回落 sequence_number，
	// 新 issue 获得之；只改 number 时跳过旧 issue 更新，且两条均带等值短路避免
	// 同步热路径写放大。
	{"trg_issue_github_meta_sort_number_update", `CREATE TRIGGER trg_issue_github_meta_sort_number_update
AFTER UPDATE OF issue_id, number ON issue_github_meta
WHEN OLD.issue_id IS NOT NEW.issue_id OR OLD.number IS NOT NEW.number
BEGIN
    UPDATE issues SET sort_number = COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = OLD.issue_id), sequence_number)
    WHERE id = OLD.issue_id AND OLD.issue_id IS NOT NEW.issue_id AND source = 'github'
      AND sort_number IS NOT COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = OLD.issue_id), sequence_number);
    UPDATE issues SET sort_number = COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = NEW.issue_id), sequence_number)
    WHERE id = NEW.issue_id AND source = 'github'
      AND sort_number IS NOT COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = NEW.issue_id), sequence_number);
END`},
	{"trg_issue_github_meta_sort_number_delete", `CREATE TRIGGER trg_issue_github_meta_sort_number_delete
AFTER DELETE ON issue_github_meta
BEGIN
    UPDATE issues SET sort_number = COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = OLD.issue_id), sequence_number)
    WHERE id = OLD.issue_id AND source = 'github'
      AND sort_number IS NOT COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = OLD.issue_id), sequence_number);
END`},
}

// DropIssueSortNumberTriggers 在可能整表重建 issues 或 issue_github_meta 的
// 启动迁移（repairLegacyForeignKeys、AutoMigrate）之前显式卸载五条跨表触发器：
// SQLite 重建表时先 DROP 原表再 RENAME 临时表，RENAME 默认校验全库 schema，
// 若另一张表上仍挂着引用已删表的触发器，RENAME 会直接报错；卸载后由迁移收尾的
// EnsureIssueSortNumberSchema 统一重装并回填。
func DropIssueSortNumberTriggers(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for _, trg := range issueSortNumberTriggers {
			if err := tx.Exec(`DROP TRIGGER IF EXISTS ` + trg.name).Error; err != nil {
				return fmt.Errorf("drop issue sort number trigger %s: %w", trg.name, err)
			}
		}
		return nil
	})
}

// issueSortNumberBackfill 把派生值已漂移的行收敛回等价值。WHERE 用 NULL 安全
// 的 IS NOT 只更新漂移行：回填在每次启动都跑，无漂移时零写入。SET 子句只列
// sort_number，不会触发 trg_issues_sort_number_update（UPDATE OF 按 SET 列名
// 匹配），回填与触发器互不递归。
const issueSortNumberBackfill = `UPDATE issues SET sort_number = CASE
        WHEN source = 'github' THEN COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = issues.id), sequence_number)
        ELSE sequence_number
    END
WHERE sort_number IS NOT CASE
        WHEN source = 'github' THEN COALESCE((SELECT number FROM issue_github_meta WHERE issue_id = issues.id), sequence_number)
        ELSE sequence_number
    END`

// EnsureIssueSortNumberSchema 在 AutoMigrate 之后补齐排序派生列的触发器与
// 存量回填，全部幂等，重复启动无副作用；任何一条失败都返回错误，由启动方
// 决定退出，绝不带错运行。触发器定义按 sqlite_master 原文比对，漂移即 DROP
// 重建（同 EnsureIssueFTSSchema 的收敛机制）。派生列本身由 AutoMigrate 按
// model.Issue.SortNumber 补出，本函数不负责建列。
func EnsureIssueSortNumberSchema(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for _, trg := range issueSortNumberTriggers {
			var current string
			if err := tx.Raw(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trg.name).Scan(&current).Error; err != nil {
				return fmt.Errorf("issue sort number trigger check %s: %w", trg.name, err)
			}
			if current == trg.create {
				continue
			}
			if err := tx.Exec(`DROP TRIGGER IF EXISTS ` + trg.name).Error; err != nil {
				return fmt.Errorf("issue sort number trigger drop %s: %w", trg.name, err)
			}
			if err := tx.Exec(trg.create).Error; err != nil {
				return fmt.Errorf("issue sort number trigger create %s: %w", trg.name, err)
			}
		}
		if err := tx.Exec(issueSortNumberBackfill).Error; err != nil {
			return fmt.Errorf("issue sort number backfill: %w", err)
		}
		return nil
	})
}
