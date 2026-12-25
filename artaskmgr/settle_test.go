package artaskmgr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

type commitEffect uint8

const (
	normalCommit commitEffect = iota
	loseCommitReply
	rollbackAndLoseReply
)

// 只在测试连接的 COMMIT 回调注入故障。先由 MySQL 真实执行提交或回滚，再丢弃响应。
func injectCommits(t *testing.T, db *gorm.DB, effects ...commitEffect) *atomic.Int32 {
	t.Helper()
	n := &atomic.Int32{}
	checkError(t, db.Callback().Raw().Before("gorm:raw").Register("test:commit", func(tx *gorm.DB) {
		if tx.Statement.SQL.String() != "COMMIT" {
			return
		}
		i := int(n.Add(1)) - 1
		if i >= len(effects) || effects[i] == normalCommit {
			return
		}
		if effects[i] == rollbackAndLoseReply {
			tx.Statement.SQL.Reset()
			tx.Statement.SQL.WriteString("ROLLBACK")
		}
		tx.Statement.Settings.Store("test:lost", true)
	}), nil)
	checkError(t, db.Callback().Raw().After("gorm:raw").Register("test:lost", func(tx *gorm.DB) {
		if _, lost := tx.Statement.Settings.Load("test:lost"); lost && tx.Error == nil {
			tx.AddError(io.ErrUnexpectedEOF)
		}
	}), nil)
	return n
}

func TestMySQLSettleInterrupt(t *testing.T) {
	r := testRepo(t)
	first := testManager(t, r, 1, nil, fixedClock(time.Unix(10, 0)))
	second := testManager(t, peerRepo(t, r), 2, nil, fixedClock(time.Unix(15, 0)))
	rows := seedBatch(t, r, batchRow{BatchID: "B", Mode: BatchModeInterrupt, Status: BatchStatusRunning, StartedAt: 1},
		taskRow{TaskID: 1, Status: TaskStatusSuccess, RunInstanceID: 1, StartedAt: 1, FinishedAt: 2},
		taskRow{TaskID: 2, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 3},
		taskRow{TaskID: 3, Status: TaskStatusRunning, RunInstanceID: 2, StartedAt: 4},
		taskRow{TaskID: 4}, taskRow{TaskID: 5})
	seedBatch(t, r, batchRow{BatchID: "other"}, taskRow{TaskID: 6})
	checkError(t, first.settle(rows[1], taskResult{TaskStatusFailed, 10, "业务异常"}), nil)
	got := readRows[taskRow](t, r.db, r.tasks, "id")
	b := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if b.SuccessCount != 1 || b.Status != BatchStatusRunning || b.FinishedAt != 0 {
		t.Fatal(b)
	}
	if got[0] != rows[0] || got[1].Status != TaskStatusFailed || got[1].Detail != "业务异常" || got[1].FinishedAt != 10 || got[2] != rows[2] ||
		got[3].Status != TaskStatusClosed || got[4].Status != TaskStatusClosed || got[5].Status != TaskStatusWaiting {
		t.Fatal(got)
	}
	checkError(t, second.settle(rows[2], taskResult{TaskStatusSuccess, 15, ""}), nil)
	b = readRows[batchRow](t, r.db, r.batches, "id")[0]
	if b.Status != BatchStatusFailed || b.StartedAt != 1 || b.FinishedAt != 15 || b.SuccessCount != 2 || b.TaskCount != 5 {
		t.Fatal(b)
	}
}

func TestMySQLSettleContinue(t *testing.T) {
	for _, success := range []int{99, 90} {
		t.Run(fmt.Sprint(success), func(t *testing.T) {
			r := testRepo(t)
			m := testManager(t, r, 1, nil, fixedClock(time.Unix(99, 0)))
			rows := make([]taskRow, 100)
			for i := range rows {
				rows[i].TaskID = int64(i + 1)
				if i < success {
					rows[i].Status = TaskStatusSuccess
				}
			}
			rows[success].Status = TaskStatusRunning
			rows[success].RunInstanceID = 1
			rows[success].StartedAt = 10
			rows = seedBatch(t, r, batchRow{BatchID: "B", Mode: BatchModeContinue, Status: BatchStatusRunning}, rows...)
			checkError(t, m.settle(rows[success], taskResult{TaskStatusFailed, 99, "error"}), nil)
			b := readRows[batchRow](t, r.db, r.batches, "id")[0]
			got := readRows[taskRow](t, r.db, r.tasks, "id")
			if b.SuccessCount != success || got[success].Status != TaskStatusFailed {
				t.Fatal(b, got[success])
			}
			if success == 99 && (b.Status != BatchStatusFailed || b.FinishedAt != 99) {
				t.Fatal(b)
			}
			if success == 90 && (b.Status != BatchStatusRunning || b.FinishedAt != 0 || !reflect.DeepEqual(got[91:], rows[91:])) {
				t.Fatal(b)
			}
		})
	}
}

func TestMySQLSettleConfirm(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, nil, fixedClock(time.Unix(10, 0)))
	rows := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning}, taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 1})
	result := taskResult{TaskStatusSuccess, 10, ""}
	calls := injectCommits(t, r.db, loseCommitReply)
	checkError(t, m.settle(rows[0], result), nil)
	if calls.Load() != 1 {
		t.Fatal("repeated write", calls.Load())
	}
	checkError(t, m.settle(rows[0], result), ErrTaskStateConflict)
	b := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if b.SuccessCount != 1 || b.Status != BatchStatusFinished || b.FinishedAt != 10 {
		t.Fatal(b)
	}
}

func TestMySQLSettleRollback(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, nil)
	other := testManager(t, peerRepo(t, r), 2, nil)
	rows := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning}, taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 2}, taskRow{TaskID: 2})
	batches := readRows[batchRow](t, r.db, r.batches, "id")
	result := taskResult{TaskStatusFailed, 42, "test"}
	checkError(t, other.settle(rows[0], result), ErrTaskStateConflict)
	wrong := rows[0]
	wrong.StartedAt = 8
	checkError(t, m.settle(wrong, result), ErrTaskStateConflict)
	cause := errors.New("settlement rejected")
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:fail_batch", func(tx *gorm.DB) {
		if tx.Statement.Table == r.batches {
			tx.AddError(cause)
		}
	}), nil)
	err := m.settle(rows[0], result)
	checkError(t, err, ErrDatabase)
	checkError(t, err, cause)
	if !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) || !reflect.DeepEqual(batches, readRows[batchRow](t, r.db, r.batches, "id")) {
		t.Fatal("partial settlement")
	}
}

// 在写回失败结果、关闭等待项之后使最后一次读取失败，验证三项变更仍然原子提交。
func TestMySQLBatchFinishReadRollback(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, nil, fixedClock(time.Unix(90, 0)))
	rows := seedBatch(t, r, batchRow{BatchID: "B", Mode: BatchModeInterrupt, Status: BatchStatusRunning, StartedAt: 1},
		taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 1}, taskRow{TaskID: 2})
	before := readRows[batchRow](t, r.db, r.batches, "id")
	inject := true
	checkError(t, r.db.Callback().Row().Before("gorm:row").Register("test:fail_finish_read", func(tx *gorm.DB) {
		if inject && len(tx.Statement.Selects) == 1 && tx.Statement.Selects[0] == "MAX(finished_at)" {
			tx.Statement.Selects[0] = "MAX(missing_finished_at)"
			inject = false
		}
	}), nil)
	result := taskResult{TaskStatusFailed, 42, "业务异常"}
	err := m.settle(rows[0], result)
	checkError(t, err, ErrDatabase)
	var server *mysql.MySQLError
	if !errors.As(err, &server) || server.Number != 1054 {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) ||
		!reflect.DeepEqual(before, readRows[batchRow](t, r.db, r.batches, "id")) {
		t.Fatal("读取失败后仍有部分结算结果")
	}
	checkError(t, m.settle(rows[0], result), nil)
	got := readRows[taskRow](t, r.db, r.tasks, "id")
	batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if got[0].Status != TaskStatusFailed || got[0].FinishedAt != 42 || got[1].Status != TaskStatusClosed ||
		batch.Status != BatchStatusFailed || batch.FinishedAt != 90 || batch.SuccessCount != 0 {
		t.Fatal(got, batch)
	}
}

// 任务 1 已完成，且已在事务外取过结算时间，但尚未开始事务。
// 任务 2 后完成、先提交，最后结算时必须看到任务 2 的实际结束时间。
func TestMySQLBatchFinishOrder(t *testing.T) {
	for _, failLater := range []bool{false, true} {
		t.Run(fmt.Sprintf("laterFailure=%t", failLater), func(t *testing.T) {
			r := testRepo(t)
			peer := peerRepo(t, r)
			start := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
			now := start
			clock := WithNowFunc(func() time.Time { return now })
			tasks := taskDefinitions(1, 2)
			wantStatus := BatchStatusFinished
			wantSuccess := 2
			if failLater {
				tasks[1].Handler = func(string) error { return errors.New("later failure") }
				wantSuccess = 1
				wantStatus = BatchStatusFailed
			}
			one := testManager(t, r, 1, tasks, clock)
			a, b := taskInput(1), taskInput(2)
			a.Config.InstanceIDs, b.Config.InstanceIDs = []int{1}, []int{2}
			checkError(t, one.AddTaskConfig(a, b), nil)
			checkError(t, one.Refresh(), nil)
			two := testManager(t, peer, 2, tasks, clock)
			input := manualInput([]int{1, 2}, start.Format(time.DateOnly), 1, 2)
			input.Mode = BatchModeContinue
			_, err := one.CreateBatch(input)
			checkError(t, err, nil)
			gate := newGate(t)
			defer gate.open()
			begin := 0
			checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:defer_settlement", func(db *gorm.DB) {
				if db.Statement.SQL.String() == "START TRANSACTION" {
					begin++
					if begin == 2 {
						gate.pause()
					}
				}
			}), nil)
			done := runAsync(one)
			awaitTest(t, gate.reached)
			now = start.Add(time.Minute)
			err = two.Run()
			if failLater {
				checkError(t, err, ErrTaskExecute)
			} else {
				checkError(t, err, nil)
			}
			partial := readRows[batchRow](t, peer.db, peer.batches, "id")[0]
			if partial.Status != BatchStatusRunning || partial.FinishedAt != 0 || partial.SuccessCount != wantSuccess-1 {
				t.Fatal(partial)
			}
			gate.open()
			checkError(t, awaitTest(t, done), nil)
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
			if len(rows) != 2 || rows[0].FinishedAt != start.Unix() || rows[1].FinishedAt != now.Unix() ||
				batch.FinishedAt != now.Unix() || batch.Status != wantStatus || batch.SuccessCount != wantSuccess {
				t.Fatal(rows, batch)
			}
		})
	}
}

// 最终提交使用结算时钟。确认原结果时不能把批次结束时间改成核对时刻。
func TestMySQLBatchFinishRetry(t *testing.T) {
	for _, effect := range []commitEffect{loseCommitReply, rollbackAndLoseReply} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			r := testRepo(t)
			pool, err := r.db.DB()
			checkError(t, err, nil)
			pool.SetMaxOpenConns(1)
			var calls int64
			clock := WithNowFunc(func() time.Time {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				var n int
				checkError(t, pool.QueryRowContext(ctx, "SELECT 1").Scan(&n), nil)
				calls++
				return time.Unix(10+calls*60, 0)
			})
			m := testManager(t, r, 1, nil, clock)
			row := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning, StartedAt: 1},
				taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 1})[0]
			commits := injectCommits(t, r.db, effect)
			checkError(t, m.settle(row, taskResult{TaskStatusSuccess, 10, ""}), nil)
			got := readRows[taskRow](t, r.db, r.tasks, "id")[0]
			batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
			wantEnd, wantCommits := int64(70), int32(1)
			if effect == rollbackAndLoseReply {
				wantEnd, wantCommits = 130, 2
			}
			if got.FinishedAt != 10 || batch.FinishedAt != wantEnd || batch.SuccessCount != 1 ||
				batch.Status != BatchStatusFinished || commits.Load() != wantCommits {
				t.Fatal(got, batch, commits.Load())
			}
		})
	}
}
