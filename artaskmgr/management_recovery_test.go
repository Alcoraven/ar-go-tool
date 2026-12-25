package artaskmgr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// 只用于串行测试。重试通知发生在连接归还之后，便于精确插入另一个实例的操作。
type retryLog struct {
	testLog
	retry func()
	probe func()
}

func (l *retryLog) Info(args ...any) {
	if l.probe != nil {
		l.probe()
	}
	l.testLog.Info(args...)
	if l.retry != nil && strings.Contains(fmt.Sprint(args...), "次重试") {
		l.retry()
	}
}

func TestMySQLCloseDuringConfirmation(t *testing.T) {
	for _, phase := range []string{"claim", "failure", "panic-rebuild", "detail-conflict", "time-conflict", "owner-conflict"} {
		phase := phase
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			log := &retryLog{}
			cause := errors.New("业务计算错误")
			tasks := taskDefinitions(1)
			calls := 0
			tasks[0].Handler = func(string) error {
				calls++
				if phase == "claim" {
					return nil
				}
				if phase == "panic-rebuild" {
					panic(cause)
				}
				return cause
			}
			m := testManager(t, r, 1, tasks, WithLogger(log))
			checkError(t, m.AddTaskConfig(taskInput(1)), nil)
			checkError(t, m.Refresh(), nil)
			other := testManager(t, peerRepo(t, r), 2, tasks)
			id, err := m.CreateBatch(manualInput([]int{1}, "2024-01-01", 1))
			checkError(t, err, nil)
			effects := []commitEffect{normalCommit, loseCommitReply}
			if phase == "claim" {
				effects = []commitEffect{loseCommitReply, normalCommit}
			}
			commits := injectCommits(t, r.db, effects...)
			log.retry = func() {
				if phase == "panic-rebuild" {
					_, err := other.RebuildBatch(RebuildBatchInput{BatchID: id})
					checkError(t, err, nil)
				} else {
					checkError(t, other.CloseBatch(id), nil)
				}
				changes := map[string]string{"detail-conflict": "detail", "time-conflict": "finished_at", "owner-conflict": "run_instance_id"}
				if col, ok := changes[phase]; ok {
					checkError(t, other.repo.db.Table(r.tasks).Where("batch_id = ?", id).Update(col, 99).Error, nil)
				}
			}
			err = m.Run()
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			b := readRows[batchRow](t, r.db, r.batches, "id")[0]
			if calls != 1 || commits.Load() != 2 || b.Status != BatchStatusClosed {
				t.Fatal(calls, commits.Load(), b, rows)
			}
			if strings.HasSuffix(phase, "conflict") {
				checkError(t, err, ErrTaskStateConflict)
			} else if phase == "claim" {
				checkError(t, err, nil)
				if b.SuccessCount != 1 || rows[0].Status != TaskStatusSuccess {
					t.Fatal(b, rows)
				}
			} else {
				checkError(t, err, cause)
				if phase == "failure" {
					checkError(t, err, ErrTaskExecute)
				} else {
					checkError(t, err, ErrTaskPanic)
				}
				if b.SuccessCount != 0 || rows[0].Status != TaskStatusClosed || !strings.Contains(rows[0].Detail, cause.Error()) || rows[0].FinishedAt == 0 || len(log.failures) != 1 {
					t.Fatal(b, rows, log)
				}
			}
		})
	}
}

func TestMySQLCloseRetryBoundary(t *testing.T) {
	for _, phase := range []string{"before-commit", "unknown", "confirmed-rollback", "closing", "last", "not-committed", "zero", "retry-commit"} {
		phase := phase
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			log := &retryLog{}
			m := testManager(t, r, 1, nil, WithLogger(log))
			other := testManager(t, peerRepo(t, r), 2, nil)
			row := taskRow{TaskID: 1}
			if phase == "closing" || phase == "zero" {
				row.Status = TaskStatusRunning
				row.RunInstanceID = 2
				row.StartedAt = 1
			}
			seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning, StartedAt: 1}, row)
			var effects []commitEffect
			switch phase {
			case "zero":
				effects = []commitEffect{normalCommit}
			case "retry-commit":
				effects = []commitEffect{rollbackAndLoseReply, normalCommit}
			case "unknown", "confirmed-rollback":
				effects = []commitEffect{rollbackAndLoseReply}
			case "closing":
				effects = []commitEffect{loseCommitReply}
			case "last", "not-committed":
				effects = []commitEffect{rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply}
				if phase == "not-committed" {
					effects[3] = rollbackAndLoseReply
				}
			}
			commits := injectCommits(t, r.db, effects...)
			tries := 0
			log.retry = func() {
				tries++
				if phase == "unknown" || phase == "before-commit" || phase == "confirmed-rollback" && tries == 2 {
					checkError(t, other.CloseBatch("B"), nil)
				}
			}
			checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:fail_before_commit", func(tx *gorm.DB) {
				if phase == "before-commit" || phase == "confirmed-rollback" && tries == 1 {
					tx.AddError(io.ErrUnexpectedEOF)
				}
			}), nil)
			err := m.CloseBatch("B")
			wantLogs := 1
			switch phase {
			case "before-commit", "confirmed-rollback":
				checkError(t, err, ErrBatchClosed)
				wantLogs = 0
			case "not-committed":
				checkError(t, err, ErrDatabase)
				checkError(t, err, errNotCommitted)
				wantLogs = 0
			default:
				checkError(t, err, nil)
			}
			if commits.Load() != int32(len(effects)) || strings.Count(strings.Join(log.info, "\n"), "主动关闭成功") != wantLogs {
				t.Fatal(commits.Load(), log.info)
			}
			b := readRows[batchRow](t, r.db, r.batches, "id")[0]
			// 只有明确提交成功才报告本次关闭数，0 也是有效值。复查只报告当前状态。
			if wantLogs == 1 {
				want := "主动关闭成功，原批次 ID=B"
				switch phase {
				case "zero":
					want += "，关闭任务数=0"
				case "retry-commit":
					want += "，关闭任务数=1"
				}
				if phase == "closing" || phase == "zero" {
					want += "，剩余执行中=1，批次状态=4"
				} else {
					want += "，剩余执行中=0，批次状态=5"
				}
				if got := log.info[len(log.info)-1]; got != want {
					t.Fatalf("成功日志 = %q，期望 %q", got, want)
				}
			}
			if phase == "closing" || phase == "zero" {
				checkError(t, m.CloseBatch("B"), ErrBatchClosing)
			} else if phase == "not-committed" {
				if b.Status != BatchStatusRunning || readRows[taskRow](t, r.db, r.tasks, "id")[0].Status != TaskStatusWaiting {
					t.Fatal(b)
				}
			} else if b.Status != BatchStatusClosed {
				t.Fatal(b)
			}
		})
	}
}

func TestMySQLRebuildConfirmation(t *testing.T) {
	for _, phase := range []string{
		"claimed", "settled", "changed-config", "changed-source", "other-closed", "other-running", "disabled",
		"missing-task", "changed-task", "changed-batch", "old-open", "read-retry", "read-failure", "unlock", "confirm-unlock", "last", "not-committed",
	} {
		phase := phase
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			log := &retryLog{}
			tasks := taskDefinitions(1, 2)
			clockCalls := 0
			m := testManager(t, r, 1, tasks, WithLogger(log), WithNowFunc(func() time.Time { clockCalls++; return time.Unix(100, 0) }))
			checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
			peer := peerRepo(t, r)
			other := testManager(t, peer, 2, tasks, fixedClock(time.Unix(150, 0)))
			seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusRunning, StartedAt: 1, Mode: BatchModeContinue}, taskRow{TaskID: 1}, taskRow{TaskID: 2})
			effects := []commitEffect{loseCommitReply}
			switch phase {
			case "last", "not-committed":
				effects = []commitEffect{rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply}
				if phase == "not-committed" {
					effects[3] = rollbackAndLoseReply
				}
			case "changed-source", "other-closed", "other-running", "disabled":
				effects = []commitEffect{rollbackAndLoseReply, normalCommit}
			case "unlock":
				effects = []commitEffect{normalCommit}
			}
			commits := injectCommits(t, r.db, effects...)
			var attempts []batchRow
			checkError(t, r.db.Callback().Create().Before("gorm:create").Register("test:plans", func(db *gorm.DB) {
				if db.Statement.Table == r.batches {
					attempts = append(attempts, *db.Statement.Dest.(*batchRow))
				}
			}), nil)
			retries := 0
			log.retry = func() {
				retries++
				if retries != 1 {
					return
				}
				id := attempts[0].BatchID
				switch phase {
				case "settled":
					checkError(t, other.Run(), nil)
				case "other-running":
					if row := mustClaim(t, other); row.BatchID != "old" {
						t.Fatal(row)
					}
				case "claimed":
					if row := mustClaim(t, other); row.BatchID != id {
						t.Fatal(row)
					}
				case "changed-config", "disabled":
					c := taskInput(1)
					c.Config.Enabled = false
					checkError(t, other.SaveTaskConfig(c), nil)
				case "changed-source":
					row := mustClaim(t, other)
					checkError(t, other.settle(row, taskResult{TaskStatusSuccess, 200, ""}), nil)
				case "other-closed":
					checkError(t, other.CloseBatch("old"), nil)
				case "missing-task":
					checkError(t, peer.db.Table(r.tasks).Where("batch_id = ? AND task_id=2", id).Delete(&taskRow{}).Error, nil)
				case "changed-task":
					checkError(t, peer.db.Table(r.tasks).Where("batch_id = ?", id).Update("sort", 89).Error, nil)
				case "changed-batch":
					checkError(t, peer.db.Table(r.batches).Where("batch_id = ?", id).Update("name", "不符").Error, nil)
				case "old-open":
					checkError(t, peer.db.Table(r.batches).Where("batch_id = ?", "old").Update("status", BatchStatusRunning).Error, nil)
				}
			}
			checkError(t, r.db.Callback().Query().Before("gorm:query").Register("test:read", func(tx *gorm.DB) {
				if retries > 0 && (phase == "read-failure" || phase == "read-retry" && retries == 1) {
					tx.AddError(io.ErrUnexpectedEOF)
				}
			}), nil)
			checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:unlock", func(tx *gorm.DB) {
				if tx.Statement.SQL.String() == "UNLOCK TABLES" &&
					(phase == "unlock" && retries == 0 || phase == "confirm-unlock" && retries == 1) {
					tx.AddError(io.ErrUnexpectedEOF)
				}
			}), nil)
			id, err := m.RebuildBatch(RebuildBatchInput{BatchID: "old", CreatorID: 1})
			if clockCalls != 1 || len(attempts) == 0 || len(attempts) != int(commits.Load()) {
				t.Fatal(clockCalls, attempts, commits.Load())
			}
			want := attempts[0].BatchID
			for _, b := range attempts {
				if b.BatchID != want || b.CreatedAt != 100 || b.Name != "重建批次_"+want {
					t.Fatal(attempts)
				}
			}
			batches := readRows[batchRow](t, peer.db, r.batches, "id")
			rows := readRows[taskRow](t, peer.db, r.tasks, "id")
			logged := strings.Count(strings.Join(log.info, "\n"), "重建成功")
			switch phase {
			case "other-closed", "other-running", "disabled", "missing-task", "changed-task", "changed-batch", "old-open", "read-failure", "not-committed":
				rejected := map[string]error{"other-closed": ErrBatchClosed, "other-running": ErrBatchHasRunningTasks, "disabled": ErrTaskConfigNotFound}
				if want, ok := rejected[phase]; ok {
					checkError(t, err, want)
				} else {
					checkError(t, err, ErrDatabase)
				}
				if id != "" || logged != 0 || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "old") {
					t.Fatal(id, err, log.info)
				}
				if phase == "not-committed" {
					checkError(t, err, errNotCommitted)
					if len(batches) != 1 || batches[0].Status != BatchStatusRunning || len(rows) != 2 || commits.Load() != 4 {
						t.Fatal(batches, rows)
					}
				} else if phase == "other-running" || phase == "disabled" {
					if len(batches) != 1 || batches[0].Status != BatchStatusRunning || len(rows) != 2 || commits.Load() != 1 {
						t.Fatal(batches, rows)
					}
				} else if phase == "other-closed" {
					if len(batches) != 1 || batches[0].Status != BatchStatusClosed {
						t.Fatal(batches)
					}
				} else if len(batches) != 2 || commits.Load() != 1 {
					t.Fatal(batches)
				}
			default:
				checkError(t, err, nil)
				if id != want || logged != 1 || len(batches) != 2 || batches[0].Status != BatchStatusClosed || batches[1].BatchID != id ||
					len(rows) != 2+batches[1].TaskCount || rows[2].BatchID != id {
					t.Fatal(id, batches, rows, log.info)
				}
				if phase == "changed-source" && (len(attempts) != 2 || batches[1].TaskCount != 1 || rows[2].TaskID != 2 || batches[0].FinishedAt != 200) {
					t.Fatal(attempts, batches, rows)
				}
				if phase == "settled" && (batches[1].Status != BatchStatusFinished || batches[1].SuccessCount != 2 || commits.Load() != 1) {
					t.Fatal(batches, rows)
				}
				if phase == "claimed" && rows[2].Status != TaskStatusRunning || phase == "last" && commits.Load() != 4 ||
					(phase == "read-retry" || phase == "confirm-unlock") && retries != 2 {
					t.Fatal(commits.Load(), retries, rows)
				}
			}
		})
	}
}

func TestMySQLClosingCommitRecovery(t *testing.T) {
	for _, phase := range []string{"success", "failure", "restart"} {
		phase := phase
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			log := &retryLog{}
			clock := fixedClock(time.Unix(12, 0))
			m := testManager(t, r, 1, nil, clock, WithLogger(log))
			row := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusClosing, StartedAt: 2},
				taskRow{TaskID: 1, Status: TaskStatusRunning, StartedAt: 3, RunInstanceID: 1},
				taskRow{TaskID: 2, Status: TaskStatusClosed, StartedAt: 5, FinishedAt: 20, Detail: "已关闭的失败"})[0]
			commits := injectCommits(t, r.db, loseCommitReply)
			wantSuccess := 0
			switch phase {
			case "success":
				checkError(t, m.settle(row, taskResult{TaskStatusSuccess, 10, ""}), nil)
				row.Status, row.FinishedAt = TaskStatusSuccess, 10
				wantSuccess = 1
			case "failure":
				checkError(t, m.settle(row, taskResult{TaskStatusFailed, 10, "失败"}), nil)
				row.Status, row.FinishedAt, row.Detail = TaskStatusClosed, 10, "失败"
			case "restart":
				testManager(t, r, 1, nil, clock, WithLogger(log))
				row.Status = TaskStatusClosed
			}
			msg := strings.Join(log.info, "\n")
			b := readRows[batchRow](t, r.db, r.batches, "id")[0]
			got := readRows[taskRow](t, r.db, r.tasks, "id")[0]
			if got != row || b.Status != BatchStatusClosed || b.SuccessCount != wantSuccess || b.FinishedAt != 20 ||
				commits.Load() != 1 || strings.Count(msg, "批次关闭完成") != 1 ||
				phase == "restart" && strings.Count(msg, "已关闭遗留占用") != 1 {
				t.Fatal(b, got, msg)
			}
		})
	}
}

// 在锁内各次读取时注入错误，尤其是已插入新批次、已更新旧任务之后的读取。
func TestMySQLManagementReadRollback(t *testing.T) {
	for _, phase := range []string{"batch", "running", "count", "tasks", "configs", "finish", "close-count", "close-finish"} {
		t.Run(phase, func(t *testing.T) {
			r := testRepo(t)
			m := testManager(t, r, 1, taskDefinitions(1))
			checkError(t, m.AddTaskConfig(taskInput(1)), nil)
			rows := seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusRunning, StartedAt: 20}, taskRow{TaskID: 1, Status: TaskStatusFailed, Detail: "失败"})
			before := readRows[batchRow](t, r.db, r.batches, "id")
			armed := true
			checkError(t, r.db.Callback().Query().Before("gorm:query").Register("test:reject_query", func(tx *gorm.DB) {
				if !armed {
					return
				}
				_, count := tx.Statement.Dest.(*int64)
				table := tx.Statement.Table
				if phase == "batch" && table == r.batches || phase == "configs" && table == r.configs ||
					table == r.tasks && (strings.HasSuffix(phase, "count") && count || phase == "tasks" && !count) {
					armed = false
					tx.AddError(errors.New("读取被拒绝"))
				}
			}), nil)
			checkError(t, r.db.Callback().Row().Before("gorm:row").Register("test:reject_row", func(tx *gorm.DB) {
				if !armed || tx.Statement.Table != r.tasks || len(tx.Statement.Selects) != 1 {
					return
				}
				column := tx.Statement.Selects[0]
				if phase == "running" && column == "1" || strings.HasSuffix(phase, "finish") && column == "MAX(finished_at)" {
					armed = false
					tx.Statement.Selects[0] = "missing_management_column"
				}
			}), nil)
			var err error
			if strings.HasPrefix(phase, "close-") {
				err = m.CloseBatch("old")
			} else {
				_, err = m.RebuildBatch(RebuildBatchInput{BatchID: "old"})
			}
			checkError(t, err, ErrDatabase)
			if armed || !reflect.DeepEqual(before, readRows[batchRow](t, r.db, r.batches, "id")) || !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) {
				t.Fatal(phase, err)
			}
			checkError(t, m.CloseBatch("old"), nil)
		})
	}
}

func TestMySQLManagementCallbacks(t *testing.T) {
	r := testRepo(t)
	pool, err := r.db.DB()
	checkError(t, err, nil)
	pool.SetMaxOpenConns(1)
	calls := 0
	probe := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var auto int
		checkError(t, pool.QueryRowContext(ctx, "SELECT @@autocommit").Scan(&auto), nil)
		if auto != 1 {
			t.Fatal(auto)
		}
		calls++
	}
	log := &retryLog{probe: probe}
	m := testManager(t, r, 1, taskDefinitions(1), WithLogger(log), WithNowFunc(func() time.Time { probe(); return time.Unix(20, 0) }))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	for _, id := range []string{"A", "B"} {
		seedBatch(t, r, batchRow{BatchID: id, Status: BatchStatusRunning, StartedAt: 1}, taskRow{TaskID: 1})
	}
	injectCommits(t, r.db, loseCommitReply, loseCommitReply)
	checkError(t, m.CloseBatch("A"), nil)
	_, err = m.RebuildBatch(RebuildBatchInput{BatchID: "B"})
	checkError(t, err, nil)
	if calls < 7 || pool.Stats().InUse != 0 {
		t.Fatal(calls, pool.Stats())
	}
}
