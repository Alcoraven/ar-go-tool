package artaskmgr

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

func TestWriteRetry(t *testing.T) {
	logger := &testLog{}
	cause := databaseError("test", &mysql.MySQLError{Number: 1213})
	calls := 0
	start := time.Now()
	err := retryWrite(logger, "deadlock", true, func(mode writeMode) error {
		calls++
		if mode != writeInitial {
			t.Fatal("deadlock is not an uncertain commit")
		}
		return cause
	})
	checkError(t, err, cause)
	if calls != 4 || len(logger.info) != 3 || time.Since(start) < 3*time.Second {
		t.Fatal(calls, logger.info)
	}
	for _, permanent := range []error{
		ErrInvalidArgument, ErrTaskStateConflict, ErrInvalidTaskConfig, ErrTableLockTimeout,
		databaseError("duplicate", &mysql.MySQLError{Number: 1062}),
		fmt.Errorf("%w: %w: %w", ErrDatabase, errCommitUnknown, io.EOF),
	} {
		calls = 0
		err := retryWrite(logger, "config", false, func(writeMode) error { calls++; return permanent })
		checkError(t, err, permanent)
		if calls != 1 {
			t.Fatal(calls)
		}
	}
	for _, transient := range []error{driver.ErrBadConn, io.ErrUnexpectedEOF, mysql.ErrInvalidConn, &mysql.MySQLError{Number: 1205}} {
		if !retryable(databaseError("connection", transient)) {
			t.Fatal(transient)
		}
	}
}

func TestCleanupRetryCause(t *testing.T) {
	transient := databaseError("写入", io.ErrUnexpectedEOF)
	permanent := databaseError("核对内容不符", errors.New("不可变字段不匹配"))
	for _, tc := range []struct {
		result, cleanup error
		retry           bool
	}{
		{ErrBatchNotStarted, transient, false},
		{fmt.Errorf("配置: %w", ErrTaskConfigNotFound), transient, false},
		{ErrTaskStateConflict, transient, false},
		{permanent, transient, false},
		{transient, permanent, true},
		{errNoWrite, transient, true},
		{errNoWrite, permanent, false},
	} {
		err := fmt.Errorf("事务: %w", &transactionCleanupError{tc.result, tc.cleanup})
		checkError(t, err, tc.result)
		checkError(t, err, tc.cleanup)
		if retryable(err) != tc.retry {
			t.Fatalf("工作=%v，清理=%v，期望重试=%t", tc.result, tc.cleanup, tc.retry)
		}
	}
}

// 清理失败要保留两个原因。原工作已明确拒绝时，不能为此重新尝试写入。
func TestMySQLRejectedCleanup(t *testing.T) {
	for _, tc := range []struct {
		op, failure string
		want        error
	}{
		{"close", "ROLLBACK", ErrBatchNotStarted},
		{"rebuild", "ROLLBACK", ErrBatchHasRunningTasks},
		{"config", "UNLOCK TABLES", ErrNoMatchingInstance},
		{"config", "SET SESSION lock_wait_timeout=", ErrNoMatchingInstance},
		{"add", "UNLOCK TABLES", ErrCircularDependency},
		{"save", "SET SESSION lock_wait_timeout=", ErrTaskConfigNotFound},
	} {
		tc := tc
		t.Run(tc.op+"/"+tc.failure, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			pool, err := r.db.DB()
			checkError(t, err, nil)
			pool.SetMaxOpenConns(1)
			log := &testLog{}
			m := testManager(t, r, 1, taskDefinitions(1, 2), WithLogger(log))
			checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0})), nil)
			seedBatch(t, r, batchRow{BatchID: "waiting"}, taskRow{TaskID: 1})
			seedBatch(t, r, batchRow{BatchID: "running", Status: BatchStatusRunning, StartedAt: 1},
				taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 2, StartedAt: 1})
			seedBatch(t, r, batchRow{BatchID: "other", Status: BatchStatusFailed, FinishedAt: 2},
				taskRow{TaskID: 1, Status: TaskStatusFailed, InstanceIDs: "3"})
			var before, after uint64
			checkError(t, r.db.Raw("SELECT CONNECTION_ID()").Row().Scan(&before), nil)
			attempts, commits := 0, 0
			fired := false
			checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:cleanup", func(tx *gorm.DB) {
				sql := tx.Statement.SQL.String()
				if sql == "START TRANSACTION" || strings.HasPrefix(sql, "LOCK TABLES ") {
					attempts++
				}
				if sql == "COMMIT" {
					commits++
				}
				if !fired && strings.HasPrefix(sql, tc.failure) {
					fired = true
					tx.AddError(io.ErrUnexpectedEOF)
				}
			}), nil)
			var id string
			switch tc.op {
			case "close":
				err = m.CloseBatch("waiting")
			case "rebuild":
				id, err = m.RebuildBatch(RebuildBatchInput{BatchID: "running"})
			case "config":
				id, err = m.RebuildBatch(RebuildBatchInput{BatchID: "other"})
			case "add":
				err = m.AddTaskConfig(taskInput(2, TaskDependency{1, 0}))
			case "save":
				err = m.SaveTaskConfig(taskInput(1), taskInput(2))
			}
			checkError(t, err, tc.want)
			checkError(t, err, ErrDatabase)
			checkError(t, err, io.ErrUnexpectedEOF)
			checkError(t, r.db.Raw("SELECT CONNECTION_ID()").Row().Scan(&after), nil)
			if !fired || attempts != 1 || commits != 0 || id != "" || len(log.info) != 1 ||
				before == after || pool.Stats().InUse != 0 || countRows(t, r.db, r.batches) != 3 || countRows(t, r.db, r.configs) != 1 {
				t.Fatal(fired, attempts, commits, id, log.info, before, after)
			}
		})
	}
}

func TestMySQLTransactionCleanup(t *testing.T) {
	r := testRepo(t)
	pool, err := r.db.DB()
	checkError(t, err, nil)
	pool.SetMaxOpenConns(1)
	checkError(t, r.db.Exec("SET SESSION lock_wait_timeout=47, SESSION innodb_lock_wait_timeout=23").Error, nil)
	settings := func() string {
		var value string
		checkError(t, r.db.Raw("SELECT CONCAT_WS(',',CONNECTION_ID(),@@autocommit,@@lock_wait_timeout,@@innodb_lock_wait_timeout)").Row().Scan(&value), nil)
		return value
	}
	original := settings()
	work := func(tx *gorm.DB) error {
		if err := tx.Table(r.batches).Create(&batchRow{BatchID: "batch", Priority: 1, Mode: 1, TaskCount: 2}).Error; err != nil {
			return err
		}
		row := taskRow{BatchID: "batch", TaskID: 1, Priority: 1, TaskDate: "2026-01-01", InstanceIDs: "1"}
		if err := tx.Table(r.tasks).Create(&row).Error; err != nil {
			return err
		}
		return tx.Table(r.tasks).Create(&row).Error // 重复主键，前两笔都须回滚。
	}
	for _, write := range []func(func(*gorm.DB) error) error{r.transaction, func(work func(*gorm.DB) error) error { return r.write(r.batchLock(), work) }} {
		var server *mysql.MySQLError
		if err := write(work); !errors.As(err, &server) || server.Number != 1062 {
			t.Fatal(err)
		}
		if countRows(t, r.db, r.batches) != 0 || countRows(t, r.db, r.tasks) != 0 || settings() != original {
			t.Fatal("rollback or restore failed", settings(), original)
		}
	}
	checkError(t, r.write(r.configLock(), func(tx *gorm.DB) error {
		var autocommit int
		if err := tx.Raw("SELECT @@autocommit").Row().Scan(&autocommit); err != nil {
			return err
		}
		if autocommit != 0 {
			return fmt.Errorf("autocommit=%d", autocommit)
		}
		c := configFixture(1, "")
		return tx.Table(r.configs).Create(&c).Error
	}), nil)
	if countRows(t, r.db, r.configs) != 1 || settings() != original {
		t.Fatal(settings(), original)
	}
	checkError(t, r.db.Exec("SET SESSION autocommit=0").Error, nil)
	old := settings()
	checkError(t, r.write(r.configLock(), func(*gorm.DB) error { return errNoWrite }), nil)
	if settings() != old {
		t.Fatal(settings(), old)
	}
	checkError(t, r.db.Exec("SET SESSION autocommit=1").Error, nil)
}

func lockTestRow(t *testing.T, r repository) *gorm.DB {
	t.Helper()
	other := testDB(t)
	tx := other.Begin()
	checkError(t, tx.Error, nil)
	t.Cleanup(func() { tx.Rollback() })
	var id uint64
	checkError(t, tx.Raw("SELECT id FROM `"+r.tasks+"` WHERE id=1 FOR UPDATE").Row().Scan(&id), nil)
	return tx
}

func TestMySQLRowAndTableLocks(t *testing.T) {
	r := testRepo(t)
	var version, isolation string
	var enabled int
	checkError(t, r.db.Raw("SELECT VERSION(),@@tx_isolation,@@innodb_table_locks").Row().Scan(&version, &isolation, &enabled), nil)
	t.Logf("MySQL %s, %s, innodb_table_locks=%d", version, isolation, enabled)
	checkError(t, r.db.Table(r.tasks).Create(&taskRow{ID: 1, TaskID: 1, TaskDate: "2026-01-01", InstanceIDs: "1", Priority: 1}).Error, nil)
	locking := make(chan struct{}, 2)
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:locking", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "LOCK TABLES") {
			locking <- struct{}{}
		}
	}), nil)
	for _, commit := range []bool{true, false} {
		tx := lockTestRow(t, r)
		done := make(chan error, 1)
		start := time.Now()
		go func() {
			done <- r.write(r.batchLock(), func(*gorm.DB) error { return nil })
		}()
		select {
		case <-locking:
		case err := <-done:
			t.Fatal(err)
		case <-time.After(3 * time.Second):
			t.Fatal("no lock attempt")
		}
		select {
		case err := <-done:
			t.Fatalf("锁提前返回: %v", err)
		case <-time.After(180 * time.Millisecond):
		}
		if commit {
			checkError(t, tx.Commit().Error, nil)
		} else {
			checkError(t, tx.Rollback().Error, nil)
		}
		checkError(t, <-done, nil)
		t.Logf("commit=%t 表锁等待 %v", commit, time.Since(start))
	}
}

func TestMySQLTableLockTimeout(t *testing.T) {
	r := testRepo(t)
	pool, err := r.db.DB()
	checkError(t, err, nil)
	pool.SetMaxOpenConns(1)
	var before, after uint64
	checkError(t, r.db.Raw("SELECT CONNECTION_ID()").Row().Scan(&before), nil)
	checkError(t, r.db.Table(r.tasks).Create(&taskRow{ID: 1, TaskID: 1, TaskDate: "2026-01-01", InstanceIDs: "1", Priority: 1}).Error, nil)
	tx := lockTestRow(t, r)
	start := time.Now()
	attempts := 0
	lock := r.batchLock()
	err = retryOperation(&testLog{}, "lock", true, lock, func(writeMode) error {
		attempts++
		return r.write(lock, func(*gorm.DB) error { return errors.New("unexpected write") })
	})
	elapsed := time.Since(start)
	t.Logf("双表申请 %v，尝试 %d 次", elapsed, attempts)
	checkError(t, err, ErrTableLockTimeout)
	checkError(t, err, ErrDatabase)
	if elapsed < 9*time.Second || elapsed > 13*time.Second || attempts != 1 {
		t.Fatal(elapsed, attempts)
	}
	checkError(t, tx.Rollback().Error, nil)
	checkError(t, r.db.Raw("SELECT CONNECTION_ID()").Row().Scan(&after), nil)
	if before == after || countRows(t, r.db, r.batches) != 0 {
		t.Fatal(before, after)
	}
	checkError(t, r.write(r.batchLock(), func(*gorm.DB) error { return nil }), nil)
}

func TestMySQLDiscardAfterUnlockError(t *testing.T) {
	r := testRepo(t)
	pool, err := r.db.DB()
	checkError(t, err, nil)
	pool.SetMaxOpenConns(1)
	var before, after uint64
	checkError(t, r.db.Raw("SELECT CONNECTION_ID()").Row().Scan(&before), nil)
	var once sync.Once
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:unlock", func(tx *gorm.DB) {
		if tx.Statement.SQL.String() == "UNLOCK TABLES" {
			once.Do(func() { tx.AddError(io.ErrUnexpectedEOF) })
		}
	}), nil)
	err = r.write(r.configLock(), func(tx *gorm.DB) error {
		c := configFixture(1, "")
		return tx.Table(r.configs).Create(&c).Error
	})
	checkError(t, err, ErrDatabase)
	checkError(t, err, io.ErrUnexpectedEOF)
	checkError(t, r.db.Raw("SELECT CONNECTION_ID()").Row().Scan(&after), nil)
	if before == after || countRows(t, r.db, r.configs) != 1 {
		t.Fatal(before, after)
	}
	checkError(t, r.write(r.configLock(), func(*gorm.DB) error { return nil }), nil)
}
