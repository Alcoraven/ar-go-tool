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

// 只在测试里设置屏障。每个连接池独立注册回调，不改变生产路径的锁序。
type testGate struct {
	reached  chan struct{}
	released chan struct{}
	once     sync.Once
}

func newGate(t *testing.T) *testGate {
	t.Helper()
	gate := &testGate{reached: make(chan struct{}), released: make(chan struct{})}
	t.Cleanup(gate.open)
	return gate
}

func (g *testGate) pause() {
	close(g.reached)
	<-g.released
}

func (g *testGate) open() { g.once.Do(func() { close(g.released) }) }

func awaitTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(15 * time.Second):
		t.Fatal("等待测试同步信号超时")
	}
	var zero T
	return zero
}

func runAsync(m *Manager) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.Run() }()
	return done
}

func beforeFirstClaim(t *testing.T, r repository, action func()) {
	t.Helper()
	var once sync.Once
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:claim_barrier", func(db *gorm.DB) {
		if db.Statement.SQL.String() == "START TRANSACTION" {
			once.Do(action)
		}
	}), nil)
}

func TestMySQLBusyRefresh(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	_, err := m.CreateBatch(manualInput([]int{1}, "2024-01-01", 1))
	checkError(t, err, nil)
	gate := newGate(t)
	var once sync.Once
	checkError(t, r.db.Callback().Query().Before("gorm:query").Register("test:loading", func(db *gorm.DB) {
		if db.Statement.Table == r.configs {
			once.Do(gate.pause)
		}
	}), nil)
	done := make(chan error, 1)
	go func() { done <- m.Refresh() }()
	awaitTest(t, gate.reached)
	other := make(chan error, 1)
	go func() { other <- m.Refresh() }()
	checkError(t, awaitTest(t, runAsync(m)), nil)
	checkError(t, awaitTest(t, other), nil)
	if len(m.snapshot.configs) != 0 || readRows[taskRow](t, r.db, r.tasks, "id")[0].Status != TaskStatusWaiting {
		t.Fatal("刷新尚未完成时发生快照切换或抢占")
	}
	gate.open()
	checkError(t, awaitTest(t, done), nil)
	checkError(t, m.Run(), nil)
	if readRows[taskRow](t, r.db, r.tasks, "id")[0].Status != TaskStatusSuccess {
		t.Fatal("刷新完成后未执行")
	}
}

func TestMySQLConcurrentClaims(t *testing.T) {
	r := testRepo(t)
	admin := testManager(t, r, 3, taskDefinitions(1, 2))
	checkError(t, admin.AddTaskConfig(taskInput(1), taskInput(2)), nil)
	batchID, err := admin.CreateBatch(manualInput([]int{1, 2}, "2024-01-01", 1, 2))
	checkError(t, err, nil)
	type execution struct {
		record   uint64
		instance int
		task     int64
	}
	events := make(chan execution, 4)
	release := newGate(t)
	var gates []*testGate
	var done []<-chan error
	var logs []*statementLog
	for id := 1; id <= 2; id++ {
		repo := peerRepo(t, r)
		var worker *Manager
		tasks := taskDefinitions(1, 2)
		for i := range tasks {
			taskID := tasks[i].ID
			tasks[i].Handler = func(day string) error {
				rows, n, err := worker.GetBatchTaskList(BatchTaskQuery{BatchIDs: []string{batchID}, RunInstanceIDs: []int{worker.instanceID}, Statuses: []TaskStatus{TaskStatusRunning}})
				if err != nil || n != 1 || len(rows) != 1 || rows[0].TaskDate != day || rows[0].TaskID != taskID {
					return fmt.Errorf("业务调用与执行中记录不一致: %v %v", rows, err)
				}
				events <- execution{rows[0].ID, worker.instanceID, taskID}
				<-release.released
				return nil
			}
		}
		worker = testManager(t, repo, id, tasks)
		gate := newGate(t)
		beforeFirstClaim(t, repo, gate.pause)
		gates = append(gates, gate)
		logs = append(logs, traceManager(worker))
		done = append(done, runAsync(worker))
	}
	for _, g := range gates {
		awaitTest(t, g.reached)
	}
	for _, g := range gates {
		g.open()
	}
	first, second := awaitTest(t, events), awaitTest(t, events)
	if first.record == second.record || first.instance == second.instance || first.task == second.task {
		t.Fatal(first, second)
	}
	running := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(running) != 2 || running[0].Status != TaskStatusRunning || running[1].Status != TaskStatusRunning {
		t.Fatal(running)
	}
	release.open()
	for _, ch := range done {
		checkError(t, awaitTest(t, ch), nil)
	}
	got := readRows[taskRow](t, r.db, r.tasks, "id")
	b := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if len(events) != 0 || b.Status != BatchStatusFinished || b.SuccessCount != 2 || b.FinishedAt == 0 {
		t.Fatal(got, b)
	}
	want := map[uint64]execution{first.record: first, second.record: second}
	for _, row := range got {
		if row.Status != TaskStatusSuccess || want[row.ID] != (execution{row.ID, row.RunInstanceID, row.TaskID}) {
			t.Fatal(want, row)
		}
	}
	for _, log := range logs {
		reads := 0
		for _, stmt := range log.sql {
			if strings.HasPrefix(stmt, "SELECT "+scheduleColumns) {
				reads++
			}
		}
		if reads != 2 {
			t.Fatal("竞争失败应继续原列表", log.sql)
		}
	}
	t.Logf("记录和实例对应 %+v %+v，成功数=%d", first, second, b.SuccessCount)
}

func TestMySQLInterruptInterleaving(t *testing.T) {
	for _, claimFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("claimFirst=%t", claimFirst), func(t *testing.T) {
			r := testRepo(t)
			admin := testManager(t, r, 3, taskDefinitions(1, 2, 3))
			a, b, c := taskInput(1), taskInput(2), taskInput(3)
			a.Config.InstanceIDs = []int{1}
			b.Config.InstanceIDs = []int{2}
			c.Config.InstanceIDs = []int{3}
			checkError(t, admin.AddTaskConfig(a, b, c), nil)
			_, err := admin.CreateBatch(manualInput([]int{1, 2, 3}, "2024-01-01", 1, 2, 3))
			checkError(t, err, nil)
			tasks := taskDefinitions(1, 2, 3)
			failed, beforeB, runningB := newGate(t), newGate(t), newGate(t)
			cause := errors.New("A failed")
			tasks[0].Handler = func(string) error { failed.pause(); return cause }
			tasks[1].Handler = func(string) error { runningB.pause(); return nil }
			one := testManager(t, peerRepo(t, r), 1, tasks)
			two := testManager(t, peerRepo(t, r), 2, tasks)
			beforeFirstClaim(t, two.repo, beforeB.pause)
			first := runAsync(one)
			awaitTest(t, failed.reached)
			second := runAsync(two)
			awaitTest(t, beforeB.reached)
			if claimFirst {
				beforeB.open()
				awaitTest(t, runningB.reached)
			}
			failed.open()
			checkError(t, awaitTest(t, first), cause)
			middle := readRows[taskRow](t, r.db, r.tasks, "id")
			if middle[0].Status != TaskStatusFailed || middle[0].RunInstanceID != 1 || middle[2].Status != TaskStatusClosed {
				t.Fatal(middle)
			}
			if claimFirst {
				if middle[1].Status != TaskStatusRunning || middle[1].RunInstanceID != 2 {
					t.Fatal(middle)
				}
				runningB.open()
			} else {
				if middle[1].Status != TaskStatusClosed || middle[1].RunInstanceID != 0 {
					t.Fatal(middle)
				}
				beforeB.open()
			}
			checkError(t, awaitTest(t, second), nil)
			got := readRows[taskRow](t, r.db, r.tasks, "id")
			batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
			if batch.Status != BatchStatusFinished || got[0] != middle[0] || got[2] != middle[2] {
				t.Fatal(got, batch)
			}
			if claimFirst {
				if got[1].Status != TaskStatusSuccess || batch.SuccessCount != 1 {
					t.Fatal(got, batch)
				}
			} else if !reflect.DeepEqual(got, middle) || batch.SuccessCount != 0 {
				t.Fatal(got, batch)
			}
		})
	}
}

func TestMySQLRescanAfterNewDependency(t *testing.T) {
	r := testRepo(t)
	var order []int64
	tasks := taskDefinitions(1, 2, 3)
	for i := range tasks {
		id := tasks[i].ID
		tasks[i].Handler = func(string) error { order = append(order, id); return nil }
	}
	m := testManager(t, r, 1, tasks)
	checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0}), taskInput(2), taskInput(3)), nil)
	checkError(t, m.Refresh(), nil)
	peer := testManager(t, peerRepo(t, r), 2, tasks)
	create := func(id int64, priority int) error {
		input := manualInput([]int{1}, "2024-01-01", id)
		input.Priority = priority
		_, err := peer.CreateBatch(input)
		return err
	}
	checkError(t, create(1, 1), nil)
	checkError(t, create(3, 3), nil)
	beforeFirstClaim(t, r, func() { checkError(t, create(2, 2), nil) })
	log := traceManager(m)
	checkError(t, m.Run(), nil)
	if !reflect.DeepEqual(order, []int64{2, 1, 3}) {
		t.Fatal(order)
	}
	reads := 0
	for _, stmt := range log.sql {
		if strings.HasPrefix(stmt, "SELECT "+scheduleColumns) {
			reads++
		}
	}
	if reads != 5 {
		t.Fatal(reads)
	}
}

func TestMySQLCreateAfterClaimLock(t *testing.T) {
	r := testRepo(t)
	locked, handler, request := newGate(t), newGate(t), newGate(t)
	tasks := taskDefinitions(1, 2)
	tasks[0].Handler = func(string) error { handler.pause(); return nil }
	m := testManager(t, r, 1, tasks)
	checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0}), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	peer := testManager(t, peerRepo(t, r), 2, tasks)
	_, err := m.CreateBatch(manualInput([]int{1}, "2024-02-01", 1))
	checkError(t, err, nil)
	var once sync.Once
	checkError(t, r.db.Callback().Query().After("gorm:query").Register("test:locked", func(tx *gorm.DB) {
		if tx.Statement.Table == r.tasks && strings.HasSuffix(tx.Statement.SQL.String(), "FOR UPDATE") {
			once.Do(locked.pause)
		}
	}), nil)
	checkError(t, peer.repo.db.Callback().Raw().Before("gorm:raw").Register("test:writing", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "LOCK TABLES") {
			request.pause()
		}
	}), nil)
	done := runAsync(m)
	awaitTest(t, locked.reached)
	created := make(chan error, 1)
	go func() {
		_, err := peer.CreateBatch(manualInput([]int{2}, "2024-02-01", 2))
		created <- err
	}()
	awaitTest(t, request.reached)
	request.open()
	select {
	case err := <-created:
		t.Fatal("建批越过了抢占行锁", err)
	case <-time.After(150 * time.Millisecond):
	}
	locked.open()
	awaitTest(t, handler.reached)
	checkError(t, awaitTest(t, created), nil)
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(rows) != 2 || rows[0].Status != TaskStatusRunning || rows[1].Status != TaskStatusWaiting {
		t.Fatal(rows)
	}
	handler.open()
	checkError(t, awaitTest(t, done), nil)
	if got := readRows[taskRow](t, r.db, r.tasks, "id"); got[0].Status != TaskStatusSuccess || got[1] != rows[1] {
		t.Fatal(got)
	}
}
