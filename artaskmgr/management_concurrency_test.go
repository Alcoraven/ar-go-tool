package artaskmgr

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

// 在数据库收到 COMMIT 之前暂停。此时事务内已完成所有写入，锁仍在。
func pauseManagementCommit(t *testing.T, r repository) *testGate {
	t.Helper()
	gate := newGate(t)
	var once sync.Once
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:before_management_commit", func(db *gorm.DB) {
		if db.Statement.SQL.String() == "COMMIT" {
			once.Do(gate.pause)
		}
	}), nil)
	return gate
}

func manageAsync(m *Manager, id string, rebuild bool) <-chan error {
	done := make(chan error, 1)
	go func() {
		if rebuild {
			_, err := m.RebuildBatch(RebuildBatchInput{BatchID: id})
			done <- err
		} else {
			done <- m.CloseBatch(id)
		}
	}()
	return done
}

func TestMySQLManagementRace(t *testing.T) {
	for _, first := range []bool{false, true} {
		for _, second := range []bool{false, true} {
			t.Run(fmt.Sprintf("rebuild=%t,%t", first, second), func(t *testing.T) {
				r := testRepo(t)
				one := testManager(t, r, 1, taskDefinitions(1))
				checkError(t, one.AddTaskConfig(taskInput(1)), nil)
				two := testManager(t, peerRepo(t, r), 2, taskDefinitions(1))
				seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusRunning, StartedAt: 1}, taskRow{TaskID: 1})
				gate := pauseManagementCommit(t, r)
				defer gate.open()
				winner := manageAsync(one, "old", first)
				awaitTest(t, gate.reached)
				started := make(chan struct{})
				var once sync.Once
				checkError(t, two.repo.db.Callback().Raw().Before("gorm:raw").Register("test:second", func(db *gorm.DB) {
					if s := db.Statement.SQL.String(); s == "START TRANSACTION" || strings.HasPrefix(s, "LOCK TABLES") {
						once.Do(func() { close(started) })
					}
				}), nil)
				loser := manageAsync(two, "old", second)
				awaitTest(t, started)
				gate.open()
				checkError(t, awaitTest(t, winner), nil)
				checkError(t, awaitTest(t, loser), ErrBatchClosed)
				want := 1
				if first {
					want++
				}
				batches := readRows[batchRow](t, r.db, r.batches, "id")
				rows := readRows[taskRow](t, r.db, r.tasks, "id")
				if len(batches) != want || len(rows) != want || batches[0].Status != BatchStatusClosed || rows[0].Status != TaskStatusClosed {
					t.Fatal(batches, rows)
				}
			})
		}
	}
}

func TestMySQLCloseBeforeClaim(t *testing.T) {
	r := testRepo(t)
	calls := 0
	tasks := taskDefinitions(1)
	tasks[0].Handler = func(string) error { calls++; return nil }
	admin := testManager(t, r, 1, tasks)
	checkError(t, admin.AddTaskConfig(taskInput(1)), nil)
	worker := testManager(t, peerRepo(t, r), 2, tasks)
	seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusRunning, StartedAt: 1}, taskRow{TaskID: 1})
	adminSQL, workerSQL := traceManager(admin), traceManager(worker)
	gate := pauseManagementCommit(t, r)
	defer gate.open()
	closing := manageAsync(admin, "old", false)
	awaitTest(t, gate.reached)
	// 关闭尚未提交，普通读仍能筛出旧任务。锁定读应等待并看到最新状态。
	started := make(chan struct{})
	beforeFirstClaim(t, worker.repo, func() { close(started) })
	done := runAsync(worker)
	awaitTest(t, started)
	select {
	case err := <-done:
		t.Fatal("未等待关闭事务", err)
	case <-time.After(100 * time.Millisecond):
	}
	gate.open()
	checkError(t, awaitTest(t, closing), nil)
	checkError(t, awaitTest(t, done), nil)
	sql := strings.Join(adminSQL.sql, "\n")
	if calls != 0 || strings.Contains(sql, "LOCK TABLES") || !strings.Contains(sql, "FOR UPDATE") ||
		strings.Count(strings.Join(workerSQL.sql, "\n"), "SELECT "+scheduleColumns) != 1 {
		t.Fatal(calls, sql, workerSQL.sql)
	}
}

func TestMySQLRebuildClaimFirst(t *testing.T) {
	r := testRepo(t)
	tasks := taskDefinitions(1)
	gate := newGate(t)
	defer gate.open()
	tasks[0].Handler = func(string) error { gate.pause(); return nil }
	m := testManager(t, r, 1, tasks)
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	checkError(t, m.Refresh(), nil)
	other := testManager(t, peerRepo(t, r), 2, tasks)
	id, err := m.CreateBatch(manualInput([]int{1}, "2024-01-01", 1))
	checkError(t, err, nil)
	done := runAsync(m)
	awaitTest(t, gate.reached)
	before := readRows[taskRow](t, r.db, r.tasks, "id")
	for _, admin := range []*Manager{other, m} {
		next, err := admin.RebuildBatch(RebuildBatchInput{BatchID: id})
		checkError(t, err, ErrBatchHasRunningTasks)
		if next != "" || !reflect.DeepEqual(before, readRows[taskRow](t, r.db, r.tasks, "id")) || countRows(t, r.db, r.batches) != 1 {
			t.Fatal(next)
		}
	}
	gate.open()
	checkError(t, awaitTest(t, done), nil)
	_, err = m.RebuildBatch(RebuildBatchInput{BatchID: id})
	checkError(t, err, ErrBatchFinished)
}

func TestMySQLManagementDuringRefresh(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 3, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	for _, id := range []string{"a", "b"} {
		seedBatch(t, r, batchRow{BatchID: id, Status: BatchStatusRunning}, taskRow{TaskID: 1})
	}
	gate := newGate(t)
	defer gate.open()
	var once sync.Once
	checkError(t, r.db.Callback().Query().Before("gorm:query").Register("test:refresh", func(db *gorm.DB) {
		if db.Statement.Table == r.configs && len(db.Statement.Selects) == 0 {
			once.Do(gate.pause)
		}
	}), nil)
	done := make(chan error, 1)
	go func() { done <- m.Refresh() }()
	awaitTest(t, gate.reached)
	checkError(t, awaitTest(t, manageAsync(m, "a", false)), nil)
	checkError(t, awaitTest(t, manageAsync(m, "b", true)), nil)
	gate.open()
	checkError(t, awaitTest(t, done), nil)
	batches := readRows[batchRow](t, r.db, r.batches, "id")
	if len(batches) != 3 || batches[0].Status != BatchStatusClosed || batches[1].Status != BatchStatusClosed || batches[2].Status != BatchStatusWaiting {
		t.Fatal(batches)
	}
}

func TestMySQLRebuildConfigLock(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	peer := testManager(t, peerRepo(t, r), 2, taskDefinitions(1))
	seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning}, taskRow{TaskID: 1})
	gate := pauseManagementCommit(t, r)
	defer gate.open()
	var locks []string
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:locks", func(db *gorm.DB) {
		if s := db.Statement.SQL.String(); strings.HasPrefix(s, "LOCK TABLES") || s == "START TRANSACTION" {
			locks = append(locks, s)
		}
	}), nil)
	rebuilt := manageAsync(m, "B", true)
	awaitTest(t, gate.reached)
	waiting := make(chan struct{})
	checkError(t, peer.repo.db.Callback().Raw().Before("gorm:raw").Register("test:write", func(db *gorm.DB) {
		if strings.HasPrefix(db.Statement.SQL.String(), "LOCK TABLES") {
			close(waiting)
		}
	}), nil)
	writer := make(chan error, 1)
	c := taskInput(1)
	c.Config.Enabled = false
	go func() { writer <- peer.SaveTaskConfig(c) }()
	awaitTest(t, waiting)
	select {
	case err := <-writer:
		t.Fatal("配置写入没有等待", err)
	case <-time.After(150 * time.Millisecond):
	}
	gate.open()
	checkError(t, awaitTest(t, rebuilt), nil)
	checkError(t, awaitTest(t, writer), nil)
	want := fmt.Sprintf("LOCK TABLES `%s` READ, `%s` WRITE, `%s` WRITE", r.configs, r.batches, r.tasks)
	if len(locks) != 1 || locks[0] != want || readRows[configRow](t, r.db, r.configs, "task_id")[0].Enabled != 0 {
		t.Fatal(locks)
	}
	t.Log(locks)
}

func TestMySQLCloseDependencyRelease(t *testing.T) {
	r := testRepo(t)
	tasks := taskDefinitions(1, 2, 3, 4, 5, 6)
	var calls []int64
	for i := range tasks {
		id := tasks[i].ID
		tasks[i].Handler = func(string) error { calls = append(calls, id); return nil }
	}
	admin := testManager(t, r, 2, tasks)
	checkError(t, admin.AddTaskConfig(taskInput(1, TaskDependency{4, 0}), taskInput(2, TaskDependency{5, 0}), taskInput(3, TaskDependency{6, 0}),
		taskInput(4), taskInput(5), taskInput(6)), nil)
	worker := testManager(t, peerRepo(t, r), 1, tasks)
	seedBatch(t, r, batchRow{BatchID: "A"}, taskRow{TaskID: 1}, taskRow{TaskID: 2}, taskRow{TaskID: 3})
	rows := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning},
		taskRow{TaskID: 4, Status: TaskStatusFailed}, taskRow{TaskID: 5, InstanceIDs: "2"}, taskRow{TaskID: 6, Status: TaskStatusRunning, RunInstanceID: 2, StartedAt: 4})
	seedBatch(t, r, batchRow{BatchID: "C", Status: BatchStatusFailed, FinishedAt: 10}, taskRow{TaskID: 4, Status: TaskStatusFailed})
	checkError(t, worker.Run(), nil)
	if len(calls) != 0 {
		t.Fatal(calls)
	}
	checkError(t, admin.CloseBatch("B"), nil)
	checkError(t, worker.Run(), nil)
	if !reflect.DeepEqual(calls, []int64{2}) {
		t.Fatal(calls)
	}
	checkError(t, admin.CloseBatch("C"), nil)
	checkError(t, worker.Run(), nil)
	if !reflect.DeepEqual(calls, []int64{2, 1}) {
		t.Fatal(calls)
	}
	checkError(t, admin.settle(rows[2], taskResult{TaskStatusFailed, 12, "失败"}), nil)
	checkError(t, worker.Run(), nil)
	if !reflect.DeepEqual(calls, []int64{2, 1, 3}) {
		t.Fatal(calls)
	}
}

func TestMySQLRebuildDependencyHandoff(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("new_failure=%t", fail), func(t *testing.T) {
			r := testRepo(t)
			calls := []string{}
			tasks := taskDefinitions(1, 2)
			tasks[0].Handler = func(string) error { calls = append(calls, "A"); return nil }
			cause := errors.New("B failed")
			tasks[1].Handler = func(string) error {
				calls = append(calls, "B")
				if fail {
					return cause
				}
				return nil
			}
			admin := testManager(t, r, 3, tasks)
			a, b := taskInput(1, TaskDependency{2, 0}), taskInput(2)
			a.Config.InstanceIDs, b.Config.InstanceIDs = []int{1}, []int{2}
			checkError(t, admin.AddTaskConfig(a, b), nil)
			one := testManager(t, peerRepo(t, r), 1, tasks)
			two := testManager(t, peerRepo(t, r), 2, tasks)
			seedBatch(t, r, batchRow{BatchID: "A"}, taskRow{TaskID: 1})
			// 在旧 B 生效前已读到 A。进入抢占时必须重新检查，不能仅依赖初筛。
			target, keys := firstCandidate(t, one)
			old := taskRow{TaskID: 2}
			if fail {
				old.Status = TaskStatusFailed
			}
			seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning, StartedAt: 1}, old)
			checkError(t, one.Run(), nil)
			if len(calls) != 0 {
				t.Fatal(calls)
			}
			gate := pauseManagementCommit(t, r)
			defer gate.open()
			rebuild := manageAsync(admin, "B", true)
			awaitTest(t, gate.reached)
			started := make(chan struct{})
			beforeFirstClaim(t, one.repo, func() { close(started) })
			type result struct {
				state claimResult
				err   error
			}
			claim := make(chan result, 1)
			go func() {
				_, state, err := one.claim(target, keys)
				claim <- result{state, err}
			}()
			awaitTest(t, started)
			select {
			case got := <-claim:
				t.Fatal("重建提交前已返回", got)
			case <-time.After(100 * time.Millisecond):
			}
			gate.open()
			checkError(t, awaitTest(t, rebuild), nil)
			got := awaitTest(t, claim)
			checkError(t, got.err, nil)
			if got.state != claimBlocked {
				t.Fatal(got)
			}
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if len(rows) != 3 || rows[0].Status != TaskStatusWaiting || rows[1].Status != TaskStatusClosed || rows[2].Status != TaskStatusWaiting || rows[2].BatchID == "B" {
				t.Fatal(rows)
			}
			checkError(t, one.Run(), nil)
			if len(calls) != 0 {
				t.Fatal(calls)
			}
			err := two.Run()
			if fail {
				checkError(t, err, cause)
			} else {
				checkError(t, err, nil)
			}
			checkError(t, one.Run(), nil)
			want := []string{"B"}
			if !fail {
				want = append(want, "A")
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatal(calls)
			}
			t.Logf("原记录=%d 新批次=%s 抢占复查=%d 调用=%v", old.Status, rows[2].BatchID, got.state, calls)
		})
	}
}

func TestMySQLAlreadyClaimedDownstream(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%t", split), func(t *testing.T) {
			r := testRepo(t)
			gate := newGate(t)
			defer gate.open()
			tasks := taskDefinitions(1, 2, 3, 4)
			var calls []int
			tasks[0].Handler = func(string) error { calls = append(calls, 1); gate.pause(); return nil }
			tasks[2].Handler = func(string) error { calls = append(calls, 3); return nil }
			admin := testManager(t, r, 2, tasks)
			dep := TaskDependency{2, 0}
			checkError(t, admin.AddTaskConfig(taskInput(1, dep), taskInput(2), taskInput(3, dep), taskInput(4)), nil)
			worker := testManager(t, peerRepo(t, r), 1, tasks)
			seedBatch(t, r, batchRow{BatchID: "A"}, taskRow{TaskID: 1}, taskRow{TaskID: 3})
			if split {
				seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusFailed, FinishedAt: 20}, taskRow{TaskID: 2, Status: TaskStatusFailed})
				checkError(t, worker.Run(), nil)
				checkError(t, admin.CloseBatch("B"), nil)
			} else {
				seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusFailed, FinishedAt: 20},
					taskRow{TaskID: 2, Status: TaskStatusClosed, InstanceIDs: "2"}, taskRow{TaskID: 4, Status: TaskStatusFailed, InstanceIDs: "2"})
			}
			done := runAsync(worker)
			awaitTest(t, gate.reached)
			var err error
			if split {
				_, err = admin.CreateBatch(manualInput([]int{2}, "2026-01-01", 2))
			} else {
				_, err = admin.RebuildBatch(RebuildBatchInput{BatchID: "B"})
			}
			checkError(t, err, nil)
			gate.open()
			checkError(t, awaitTest(t, done), nil)
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if !reflect.DeepEqual(calls, []int{1}) || rows[0].Status != TaskStatusSuccess || rows[1].Status != TaskStatusWaiting {
				t.Fatal(rows, calls)
			}
			t.Logf("下游调用=%v，另一项仍等待，状态=%d", calls, rows[1].Status)
		})
	}
}
