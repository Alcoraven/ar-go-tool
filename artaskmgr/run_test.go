package artaskmgr

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestHandlerBoundary(t *testing.T) {
	for _, value := range []any{nil, "panic", errors.New("panic error")} {
		err, stack := callHandler(func(string) error { panic(value) }, "2026-01-01")
		checkError(t, err, ErrTaskPanic)
		if len(stack) == 0 || !strings.Contains(string(stack), "TestHandlerBoundary") {
			t.Fatal(string(stack))
		}
	}
	message := strings.Repeat("异常", 12000) + string([]byte{0xff})
	detail := failureDetail(message)
	if !utf8.ValidString(detail) || len(detail) > maxTextBytes || !strings.HasSuffix(detail, "…") {
		t.Fatal(len(detail))
	}
}

func TestMySQLRunSuccess(t *testing.T) {
	r := testRepo(t)
	var calls []string
	tasks := taskDefinitions(1, 2)
	for i := range tasks {
		id := tasks[i].ID
		tasks[i].Handler = func(day string) error { calls = append(calls, fmt.Sprintf("%d/%s", id, day)); return nil }
	}
	capture := &testLog{}
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	m := testManager(t, r, 1, tasks, fixedClock(now), WithLogger(capture))
	checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0}), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	high := manualInput([]int{1}, "2026-03-01", 1)
	high.Priority = 1
	_, err := m.CreateBatch(high)
	checkError(t, err, nil)
	_, err = m.CreateBatch(manualInput([]int{1}, "2026-03-01", 2))
	checkError(t, err, nil)
	_, err = m.CreateBatch(manualInput([]int{1}, "2026-03-02", 1))
	checkError(t, err, nil)
	log := traceManager(m)
	checkError(t, m.Run(), nil)
	if !reflect.DeepEqual(calls, []string{"2/2026-03-01", "1/2026-03-01"}) {
		t.Fatal(calls)
	}
	reads := 0
	for _, stmt := range log.sql {
		if strings.HasPrefix(stmt, "SELECT "+scheduleColumns) {
			reads++
		}
	}
	if reads != 3 || len(capture.info) != 5 || len(capture.failures) != 0 {
		t.Fatal(reads, capture.info)
	}
	if !strings.Contains(capture.info[2], "任务成功") || !strings.Contains(capture.info[2], "耗时=") {
		t.Fatal(capture.info)
	}
	checkError(t, m.Run(), nil)
	if len(capture.info) != 5 {
		t.Fatal(capture.info)
	}
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if rows[0].Status != TaskStatusSuccess || rows[0].FinishedAt != now.Unix() || rows[1].Status != TaskStatusSuccess || rows[2].Status != TaskStatusWaiting {
		t.Fatal(rows)
	}
}

func TestMySQLRunFailureModes(t *testing.T) {
	for _, mode := range []BatchMode{BatchModeContinue, BatchModeInterrupt} {
		for _, panics := range []bool{true, false} {
			t.Run(fmt.Sprintf("mode=%d/panic=%t", mode, panics), func(t *testing.T) {
				r := testRepo(t)
				capture := &testLog{}
				tasks := taskDefinitions(1, 2)
				cause := errors.New("calculate failed")
				calls := 0
				tasks[0].Handler = func(string) error {
					calls++
					if panics {
						panic(cause)
					}
					return cause
				}
				tasks[1].Handler = func(string) error { calls++; return nil }
				m := testManager(t, r, 1, tasks, WithLogger(capture))
				checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
				checkError(t, m.Refresh(), nil)
				input := manualInput([]int{1}, "2024-01-01", 1, 2)
				input.Mode = mode
				batchID, err := m.CreateBatch(input)
				checkError(t, err, nil)
				err = m.Run()
				checkError(t, err, cause)
				if panics {
					checkError(t, err, ErrTaskPanic)
				} else {
					checkError(t, err, ErrTaskExecute)
				}
				if calls != 1 || len(capture.failures) != 1 || !strings.Contains(err.Error(), batchID) {
					t.Fatal(calls, capture.failures, err)
				}
				for _, part := range []string{"实例 ID=1", batchID, "任务 ID=1", "任务1", "2024-01-01", "耗时=", "calculate failed"} {
					if !strings.Contains(capture.failures[0], part) {
						t.Fatal(capture.failures)
					}
				}
				if panics != strings.Contains(capture.failures[0], "runtime/debug.Stack") {
					t.Fatal(capture.failures)
				}
				got := readRows[taskRow](t, r.db, r.tasks, "id")
				if got[0].Status != TaskStatusFailed || !strings.Contains(got[0].Detail, "calculate failed") || strings.Contains(got[0].Detail, "debug.Stack") {
					t.Fatal(got)
				}
				if mode == BatchModeInterrupt && got[1].Status != TaskStatusClosed || mode == BatchModeContinue && got[1].Status != TaskStatusWaiting {
					t.Fatal(got)
				}
				checkError(t, m.Run(), nil)
				want := 1
				if mode == BatchModeContinue {
					want = 2
				}
				if calls != want || readRows[batchRow](t, r.db, r.batches, "id")[0].Status != BatchStatusFinished {
					t.Fatal(calls)
				}
			})
		}
	}
}

func TestMySQLRunBusy(t *testing.T) {
	r := testRepo(t)
	pool, err := r.db.DB()
	checkError(t, err, nil)
	pool.SetMaxOpenConns(1)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	defer resume()
	tasks := taskDefinitions(1, 2)
	tasks[0].Handler = func(string) error { close(entered); <-release; return nil }
	m := testManager(t, r, 1, tasks)
	checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	peer := testManager(t, peerRepo(t, r), 2, tasks)
	_, err = m.CreateBatch(manualInput([]int{1}, "2024-01-01", 1))
	checkError(t, err, nil)
	done := make(chan error, 1)
	go func() { done <- m.Run() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("unexpected Run: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	old := m.snapshot
	concurrent := make(chan error, 1)
	go func() {
		if err := m.Run(); err != nil {
			concurrent <- err
			return
		}
		if err := m.Refresh(); err != nil {
			concurrent <- err
			return
		}
		// 同一 Manager 的唯一数据库连接也应已释放。
		if _, err := m.CreateBatch(manualInput([]int{2}, "2024-01-02", 2)); err != nil {
			concurrent <- err
			return
		}
		concurrent <- peer.Run()
	}()
	select {
	case err := <-concurrent:
		checkError(t, err, nil)
	case <-time.After(4 * time.Second):
		t.Fatal("blocked on manager or SQL lock")
	}
	if m.snapshot != old {
		t.Fatal("busy refresh replaced snapshot")
	}
	got := readRows[taskRow](t, r.db, r.tasks, "id")
	if got[0].Status != TaskStatusRunning || got[1].Status != TaskStatusSuccess || got[1].RunInstanceID != 2 {
		t.Fatal(got)
	}
	resume()
	checkError(t, <-done, nil)
	checkError(t, m.Refresh(), nil)
	if m.snapshot == old {
		t.Fatal("instance lock not released")
	}
}

func TestMySQLRunStaleOwnership(t *testing.T) {
	r := testRepo(t)
	tasks := taskDefinitions(1, 2)
	calls := 0
	tasks[0].Handler = func(string) error { calls++; return nil }
	m := testManager(t, r, 1, tasks)
	checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	rows := seedBatch(t, r, batchRow{BatchID: "A"}, taskRow{TaskID: 1}, taskRow{TaskID: 2, RunInstanceID: 1, Status: TaskStatusRunning})
	log := traceManager(m)
	for i := 0; i < 2; i++ {
		checkError(t, m.Run(), ErrTaskStateConflict)
	}
	if calls != 0 || len(log.sql) != 2 || !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) {
		t.Fatal(calls, log.sql)
	}
	checkError(t, r.db.Table(r.tasks).Where("id = ?", rows[1].ID).Update("run_instance_id", 2).Error, nil)
	checkError(t, m.Run(), nil)
	if calls != 1 {
		t.Fatal(calls)
	}
}
