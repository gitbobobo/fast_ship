package repository

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 锁竞争（含 WAL 下的 SQLITE_BUSY_SNAPSHOT）整体重试事务：撤销家族的事务
// 不能因为写快照冲突被回滚；非锁错误不重试。
func TestOAuthTransactionWithRetry(t *testing.T) {
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	repo := NewOAuthRepository(db)

	attempts := 0
	err = repo.TransactionWithRetry(func(tx *gorm.DB) error {
		attempts++
		if attempts < 3 {
			return errors.New("database is locked (5) (SQLITE_BUSY_SNAPSHOT)")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("锁冲突应重试到成功: attempts=%d err=%v", attempts, err)
	}

	attempts = 0
	sentinel := errors.New("boom")
	err = repo.TransactionWithRetry(func(tx *gorm.DB) error {
		attempts++
		return sentinel
	})
	if !errors.Is(err, sentinel) || attempts != 1 {
		t.Fatalf("非锁错误不应重试: attempts=%d err=%v", attempts, err)
	}
}
