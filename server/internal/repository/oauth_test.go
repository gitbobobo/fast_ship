package repository

import (
	"context"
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

// TransactionWithRetryContext：ctx 已取消时一次尝试都不启动。
func TestOAuthTransactionWithRetryContextCancelBeforeAttempt(t *testing.T) {
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	repo := NewOAuthRepository(db)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts := 0
	err = repo.TransactionWithRetryContext(ctx, func(tx *gorm.DB) error {
		attempts++
		return nil
	})
	if !errors.Is(err, context.Canceled) || attempts != 0 {
		t.Fatalf("已取消 ctx 不应启动尝试: attempts=%d err=%v", attempts, err)
	}
}

// 重试退避中取消：不再启动下一次尝试，返回 ctx.Err()。
func TestOAuthTransactionWithRetryContextCancelDuringBackoff(t *testing.T) {
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	repo := NewOAuthRepository(db)

	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	err = repo.TransactionWithRetryContext(ctx, func(tx *gorm.DB) error {
		attempts++
		cancel() // 首次锁失败后进入退避：ctx 已取消
		return errors.New("database is locked")
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("退避中取消不应再尝试: attempts=%d err=%v", attempts, err)
	}
}

// 锁重试耗尽：返回 ErrOAuthTxRetryExhausted 且错误链保留底层锁错误；
// TransactionWithRetry（Background 委托）同样如此。
func TestOAuthTransactionWithRetryContextExhausted(t *testing.T) {
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	repo := NewOAuthRepository(db)

	attempts := 0
	lockErr := errors.New("database is locked")
	err = repo.TransactionWithRetryContext(context.Background(), func(tx *gorm.DB) error {
		attempts++
		return lockErr
	})
	if attempts != 3 {
		t.Fatalf("应重试到上限: attempts=%d", attempts)
	}
	if !errors.Is(err, ErrOAuthTxRetryExhausted) || !errors.Is(err, lockErr) {
		t.Fatalf("耗尽应保留哨兵与底层错误链: %v", err)
	}
}
