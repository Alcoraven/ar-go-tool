package artaskmgr

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

const (
	tableLockWait = 10 * time.Second
	maxRetries    = 3
)

var (
	errCommitUnknown = errors.New("提交结果待核对")
	errNotCommitted  = errors.New("最后一次写入未提交")
	errNoWrite       = errors.New("只读复查结束")
)

type writeMode uint8

const (
	writeInitial writeMode = iota
	confirmAndRetry
	confirmOnly
)

// 事务工作与清理都失败时，调用方可核对两个原因。清理断连不能改变原工作的重试资格。
type transactionCleanupError struct {
	result  error
	cleanup error
}

func (e *transactionCleanupError) Error() string {
	return e.result.Error() + "\n" + e.cleanup.Error()
}

func (e *transactionCleanupError) Unwrap() []error {
	return []error{e.result, e.cleanup}
}

func retryable(err error) bool {
	if errors.Is(err, ErrTableLockTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var failure *transactionCleanupError
	if errors.As(err, &failure) {
		err = failure.result
		if err == errNoWrite {
			// 只读复查本身成功，只有清理失败，仍按数据库错误处理。
			err = failure.cleanup
		}
	}
	if !errors.Is(err, ErrDatabase) {
		return false
	}
	var server *mysql.MySQLError
	if errors.As(err, &server) {
		switch server.Number {
		case 1040, 1053, 1158, 1159, 1160, 1161, 1205, 1213, 2006, 2013:
			return true
		}
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) || errors.Is(err, mysql.ErrInvalidConn) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func retryWrite(logger Logger, operation string, canConfirm bool, attempt func(writeMode) error) error {
	return retryOperation(logger, operation, canConfirm, nil, attempt)
}

// 同一次尚未成功的锁表申请共用截止时间。拿到锁后，写入和提交确认独立处理。
func (m *Manager) retryTableWrite(lock *tableLock, operation string, canConfirm bool, work func(*gorm.DB, writeMode) error) error {
	return retryOperation(m.logger, operation, canConfirm, lock, func(mode writeMode) error {
		return m.repo.write(lock, func(tx *gorm.DB) error { return work(tx, mode) })
	})
}

// 确认标记仅在本次写入内传递。复查途中的连接错误不能丢掉先前的提交疑问。
func retryOperation(logger Logger, operation string, canConfirm bool, lock *tableLock, attempt func(writeMode) error) error {
	mode := writeInitial
	for n := 0; ; n++ {
		err := attempt(mode)
		if err == nil {
			return nil
		}
		if errors.Is(err, errCommitUnknown) {
			if !canConfirm {
				return err
			}
			if n == maxRetries {
				// 最后一次提交也可能已经生效。只读核对，不再执行任何写入。
				if checkErr := attempt(confirmOnly); checkErr != nil {
					return errors.Join(err, checkErr)
				}
				return nil
			}
			mode = confirmAndRetry
		} else if n == maxRetries || !retryable(err) {
			return err
		}
		logger.Info(fmt.Sprintf("%s，第 %d 次重试，原因=%v", operation, n+1, err))
		// 退避及重连仍计入尚未结束的这次表锁申请。
		if lock != nil && !lock.deadline.IsZero() {
			if remaining := time.Until(lock.deadline); remaining <= time.Second {
				time.Sleep(remaining)
				return lock.timeout(err)
			}
		}
		time.Sleep(time.Second)
	}
}

// 生命周期限于一次建批或配置写入，不在不同调用之间共享。
type tableLock struct {
	tables   string
	deadline time.Time
	previous error
}

func (l *tableLock) expired() bool {
	return l != nil && !l.deadline.IsZero() && time.Until(l.deadline) <= 0
}

func (l *tableLock) timeout(cause error) error {
	if cause == nil {
		cause = context.DeadlineExceeded
	}
	if l.previous != nil && !errors.Is(cause, l.previous) {
		cause = fmt.Errorf("%w，前次申请: %w", cause, l.previous)
	}
	return fmt.Errorf("%w，表=%s: %w", ErrTableLockTimeout, l.tables, cause)
}

type sessionSettings struct {
	autocommit   int
	metadataWait int
	innodbWait   int
}

func (s *sessionSettings) lock(db *gorm.DB, lock *tableLock) error {
	err := db.Raw("SELECT @@SESSION.autocommit, @@SESSION.lock_wait_timeout, @@SESSION.innodb_lock_wait_timeout").
		Row().Scan(&s.autocommit, &s.metadataWait, &s.innodbWait)
	if err != nil {
		return databaseError("读取锁表前会话设置", err)
	}
	if err := db.Exec("SET SESSION autocommit=0, SESSION lock_wait_timeout=10, SESSION innodb_lock_wait_timeout=10").Error; err != nil {
		return databaseError("设置锁表会话", err)
	}

	// 从第一次实际申请开始计时。驱动提前断开后，新连接只能使用剩余时间。
	if lock.deadline.IsZero() {
		lock.deadline = time.Now().Add(tableLockWait)
	}
	if lock.expired() {
		return lock.timeout(context.DeadlineExceeded)
	}
	ctx, cancel := context.WithDeadline(db.Statement.Context, lock.deadline)
	defer cancel()
	err = db.WithContext(ctx).Exec("LOCK TABLES " + lock.tables).Error
	// 即使驱动在截止点附近返回成功，也不能在超时后开始写入。
	if lock.expired() {
		return lock.timeout(err)
	}
	if err != nil {
		var server *mysql.MySQLError
		if errors.As(err, &server) && server.Number == 1205 {
			return lock.timeout(err)
		}
		lock.previous = err
		return databaseError("申请表锁 "+lock.tables, err)
	}
	lock.deadline = time.Time{}
	lock.previous = nil
	return nil
}

func (s sessionSettings) unlock(db *gorm.DB) error {
	if err := db.Exec("UNLOCK TABLES").Error; err != nil {
		return databaseError("释放表锁", err)
	}
	restore := fmt.Sprintf("SET SESSION lock_wait_timeout=%d, SESSION innodb_lock_wait_timeout=%d, SESSION autocommit=%d",
		s.metadataWait, s.innodbWait, s.autocommit)
	if err := db.Exec(restore).Error; err != nil {
		return databaseError("恢复会话设置", err)
	}
	return nil
}

func (r repository) transaction(work func(*gorm.DB) error) error {
	return r.write(nil, work)
}

func (r repository) configLock() *tableLock {
	return &tableLock{tables: "`" + r.configs + "` WRITE"}
}

func (r repository) batchLock() *tableLock {
	return &tableLock{tables: "`" + r.batches + "` WRITE, `" + r.tasks + "` WRITE"}
}

func (r repository) rebuildLock() *tableLock {
	return &tableLock{tables: "`" + r.configs + "` READ, " + r.batchLock().tables}
}

// 在独占连接上显式控制事务边界。LOCK TABLES 后再 BEGIN 会丢失表锁。
// 只有明确结束事务、解锁并恢复原参数后，物理连接才可以复用。
func (r repository) write(lock *tableLock, work func(*gorm.DB) error) error {
	db := r.db
	parent := db.Statement.Context
	reconnecting := lock != nil && !lock.deadline.IsZero()
	if reconnecting {
		if lock.expired() {
			return lock.timeout(context.DeadlineExceeded)
		}
		ctx, cancel := context.WithDeadline(parent, lock.deadline)
		defer cancel()
		db = db.WithContext(ctx)
	}
	connected := false
	err := db.Connection(func(pinned *gorm.DB) error {
		connected = true
		conn := pinned.Statement.ConnPool.(*sql.Conn)
		reusable := false
		defer func() {
			if !reusable {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		tx := pinned.Session(&gorm.Session{NewDB: true, SkipDefaultTransaction: true})
		var settings sessionSettings
		if lock == nil {
			if err := tx.Exec("START TRANSACTION").Error; err != nil {
				return databaseError("开启事务", err)
			}
		} else if err := settings.lock(tx, lock); err != nil {
			return err
		} else if reconnecting {
			// 此后继续使用同一物理连接，但解除重连阶段的锁等待期限。
			tx = tx.Session(&gorm.Session{NewDB: true, Context: parent})
		}

		result := work(tx)
		if result == nil {
			if err := tx.Exec("COMMIT").Error; err != nil {
				return fmt.Errorf("%w，%w: %w", ErrDatabase, errCommitUnknown, err)
			}
		} else if err := tx.Exec("ROLLBACK").Error; err != nil {
			return &transactionCleanupError{result, databaseError("回滚事务", err)}
		}
		if lock != nil {
			if err := settings.unlock(tx); err != nil {
				if result == nil {
					// 写入已提交。后续处理只能核对原结果，不能盲目重放。
					return fmt.Errorf("%w: %w", errCommitUnknown, err)
				}
				return &transactionCleanupError{result, err}
			}
		}
		reusable = true
		if result == errNoWrite {
			return nil
		}
		return result
	})
	if lock.expired() && !errors.Is(err, ErrTableLockTimeout) {
		return lock.timeout(err)
	}
	if !connected && err != nil {
		return databaseError("获取独占连接", err)
	}
	return err
}
