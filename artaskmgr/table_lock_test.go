package artaskmgr

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// 用另一连接池触发真实的驱动读超时，持锁连接和校验连接不受影响。
func shortReadManager(t *testing.T, r repository, timeout time.Duration) *Manager {
	t.Helper()
	cfg, err := driver.ParseDSN(testDSN(t))
	checkError(t, err, nil)
	cfg.ReadTimeout = timeout
	r.db = openTestDB(t, cfg.FormatDSN())
	return testManager(t, r, 2, taskDefinitions(1, 2))
}

func TestMySQLTableLockReadTimeout(t *testing.T) {
	for _, name := range []string{"manual", "daily", "add", "save", "rebuild"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			admin := testManager(t, r, 1, taskDefinitions(1, 2))
			checkError(t, admin.AddTaskConfig(taskInput(1)), nil)
			input := manualInput([]int{1}, "2024-03-01", 1)
			old, err := admin.CreateBatch(input)
			checkError(t, err, nil)
			if name == "rebuild" {
				checkError(t, r.db.Table(r.batches).Where("batch_id = ?", old).Updates(map[string]any{"status": BatchStatusRunning, "started_at": 1}).Error, nil)
			}
			batches := readRows[batchRow](t, r.db, r.batches, "id")
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			m := shortReadManager(t, r, 3*time.Second)
			table := r.tasks
			if name == "add" || name == "save" {
				table = r.configs
			}
			apply := func() error {
				switch name {
				case "rebuild":
					_, err := m.RebuildBatch(RebuildBatchInput{BatchID: old})
					return err
				case "add":
					return m.AddTaskConfig(taskInput(2))
				case "save":
					c := taskInput(1)
					c.Config.Sort = 91
					return m.SaveTaskConfig(c)
				case "daily":
					_, err := m.CreateDailyBatch("2024-03-02")
					return err
				default:
					_, err := m.CreateBatch(input)
					return err
				}
			}
			var deadlines []time.Time
			checkError(t, m.repo.db.Callback().Raw().Before("gorm:raw").Register("test:deadlines", func(db *gorm.DB) {
				if strings.HasPrefix(db.Statement.SQL.String(), "LOCK TABLES") {
					deadline, _ := db.Statement.Context.Deadline()
					deadlines = append(deadlines, deadline)
				}
			}), nil)

			before := readRows[configRow](t, r.db, r.configs, "task_id")
			tx := r.db.Begin()
			checkError(t, tx.Error, nil)
			defer tx.Rollback()
			var id int64
			checkError(t, tx.Raw("SELECT task_id FROM `"+table+"` LIMIT 1 FOR UPDATE").Row().Scan(&id), nil)
			start := time.Now()
			err = apply()
			elapsed := time.Since(start)
			checkError(t, tx.Rollback().Error, nil)
			t.Logf("申请 %d 次，耗时 %v", len(deadlines), elapsed)
			checkError(t, err, ErrTableLockTimeout)
			checkError(t, err, ErrDatabase)
			checkError(t, err, driver.ErrInvalidConn)
			if len(deadlines) < 2 || len(deadlines) > 3 || deadlines[0].IsZero() || elapsed < 9*time.Second || elapsed > 12*time.Second {
				t.Fatal(deadlines, elapsed)
			}
			for _, d := range deadlines[1:] {
				if !d.Equal(deadlines[0]) {
					t.Fatal("重连重置了截止时间", deadlines)
				}
			}
			if !reflect.DeepEqual(before, readRows[configRow](t, r.db, r.configs, "task_id")) ||
				!reflect.DeepEqual(batches, readRows[batchRow](t, r.db, r.batches, "id")) || !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) {
				t.Fatal("超时后发生写入")
			}
			checkError(t, apply(), nil)
			if !deadlines[len(deadlines)-1].After(deadlines[0]) {
				t.Fatal("独立调用沿用了旧申请的截止时间")
			}
		})
	}
}

func TestMySQLTableLockReconnect(t *testing.T) {
	r := testRepo(t)
	m := shortReadManager(t, r, 500*time.Millisecond)
	hold := r.db.Begin()
	checkError(t, hold.Error, nil)
	defer hold.Rollback()
	checkError(t, hold.Exec("SELECT task_id FROM `"+r.configs+"` FOR UPDATE").Error, nil)
	var deadlines []time.Time
	checkError(t, m.repo.db.Callback().Raw().After("gorm:raw").Register("test:release", func(db *gorm.DB) {
		if !strings.HasPrefix(db.Statement.SQL.String(), "LOCK TABLES") {
			return
		}
		deadline, _ := db.Statement.Context.Deadline()
		deadlines = append(deadlines, deadline)
		if len(deadlines) == 1 {
			checkError(t, db.Error, driver.ErrInvalidConn)
			checkError(t, hold.Rollback().Error, nil)
		}
	}), nil)
	checkError(t, m.repo.db.Callback().Create().Before("gorm:create").Register("test:work", func(db *gorm.DB) {
		if _, limited := db.Statement.Context.Deadline(); limited {
			t.Error("持锁写入仍受申请截止时间限制")
		}
	}), nil)
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	if len(deadlines) != 2 || deadlines[0].IsZero() || !deadlines[0].Equal(deadlines[1]) || countRows(t, r.db, r.configs) != 1 {
		t.Fatal(deadlines)
	}
}

// 在剩余预算小于退避时间的场景下，不得开始下一次写入。
func TestLockRetryDeadline(t *testing.T) {
	lock := &tableLock{tables: "test", deadline: time.Now().Add(100 * time.Millisecond)}
	calls := 0
	err := retryOperation(&testLog{}, "lock", false, lock, func(writeMode) error {
		calls++
		return databaseError("lock", io.ErrUnexpectedEOF)
	})
	checkError(t, err, ErrTableLockTimeout)
	checkError(t, err, io.ErrUnexpectedEOF)
	if calls != 1 || !lock.expired() {
		t.Fatal(calls, err)
	}
}

func TestMySQLTableLockConnectionWait(t *testing.T) {
	r := testRepo(t)
	pool, err := r.db.DB()
	checkError(t, err, nil)
	pool.SetMaxOpenConns(1)
	held, err := pool.Conn(context.Background())
	checkError(t, err, nil)
	defer held.Close()

	// 前一次读超时后，剩余预算应覆盖连接池等待。
	lock := r.batchLock()
	lock.previous = driver.ErrInvalidConn
	lock.deadline = time.Now().Add(150 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r.db = r.db.WithContext(ctx)
	err = r.write(lock, func(*gorm.DB) error { return errors.New("连接不可用时发生写入") })
	checkError(t, err, ErrTableLockTimeout)
	checkError(t, err, context.DeadlineExceeded)
	checkError(t, err, driver.ErrInvalidConn)
	if ctx.Err() != nil {
		t.Fatal("重连阶段没有遵守表锁截止时间")
	}
}

func TestMySQLTableLockTransport(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	// 每次申请都立即断开。重试次数先耗尽时保留连接错误。
	attempts := 0
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:transport", func(db *gorm.DB) {
		if strings.HasPrefix(db.Statement.SQL.String(), "LOCK TABLES") {
			attempts++
			db.AddError(io.ErrUnexpectedEOF)
		}
	}), nil)
	err := m.AddTaskConfig(taskInput(1))
	checkError(t, err, ErrDatabase)
	checkError(t, err, io.ErrUnexpectedEOF)
	if attempts != 4 || errors.Is(err, ErrTableLockTimeout) || countRows(t, r.db, r.configs) != 0 {
		t.Fatal(attempts, err)
	}
}
