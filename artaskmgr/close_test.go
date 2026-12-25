package artaskmgr

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestMySQLBatchClaimEligibility(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, nil)
	for _, status := range []BatchStatus{BatchStatusFinished, BatchStatusFailed, BatchStatusClosing, BatchStatusClosed} {
		// 单独构造仍属等待的旧候选，确保批次门槛不依赖任务状态。
		target := seedBatch(t, r, batchRow{BatchID: fmt.Sprint(status), Status: status}, taskRow{TaskID: 1})[0]
		_, outcome, err := m.claim(target, nil)
		checkError(t, err, nil)
		if outcome != claimLost {
			t.Fatal(status, outcome)
		}
	}
}

func TestMySQLClosingRecovery(t *testing.T) {
	r := testRepo(t)
	log := &testLog{}
	clock := fixedClock(time.Unix(20, 0))
	m := testManager(t, r, 1, nil)
	rows := seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusClosing, StartedAt: 1},
		taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 2},
		taskRow{TaskID: 2, Status: TaskStatusRunning, RunInstanceID: 2, StartedAt: 3},
		taskRow{TaskID: 3, Status: TaskStatusClosed, RunInstanceID: 3, StartedAt: 4, FinishedAt: 30, Detail: "failed"})
	checkError(t, m.Run(), ErrTaskStateConflict)
	for i := 0; i < 2; i++ {
		testManager(t, r, i+1, nil, clock, WithLogger(log))
		rows[i].Status = TaskStatusClosed
		got := readRows[taskRow](t, r.db, r.tasks, "id")
		b := readRows[batchRow](t, r.db, r.batches, "id")[0]
		if !reflect.DeepEqual(rows, got) || b.SuccessCount != 0 || i == 0 && (b.Status != BatchStatusClosing || b.FinishedAt != 0) ||
			i == 1 && (b.Status != BatchStatusClosed || b.FinishedAt != 30) {
			t.Fatal(got, b)
		}
	}
	messages := strings.Join(log.info, "\n")
	if strings.Count(messages, "已关闭遗留占用") != 2 || strings.Count(messages, "批次关闭完成") != 1 ||
		!strings.Contains(messages, "成功数量=0，任务总数=3") {
		t.Fatal(messages)
	}
}

func TestMySQLClosingConcurrentResults(t *testing.T) {
	r := testRepo(t)
	first := testManager(t, r, 1, nil, fixedClock(time.Unix(10, 0)))
	second := testManager(t, peerRepo(t, r), 2, nil, fixedClock(time.Unix(20, 0)))
	rows := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusClosing, StartedAt: 1},
		taskRow{TaskID: 1, Status: TaskStatusRunning, RunInstanceID: 1, StartedAt: 2},
		taskRow{TaskID: 2, Status: TaskStatusRunning, RunInstanceID: 2, StartedAt: 3})
	gate := newGate(t)
	defer gate.open()
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:pause", func(tx *gorm.DB) {
		if tx.Statement.Table == r.tasks {
			gate.pause()
		}
	}), nil)
	done := make(chan error, 2)
	go func() { done <- first.settle(rows[0], taskResult{TaskStatusSuccess, 10, ""}) }()
	awaitTest(t, gate.reached)
	started := make(chan struct{})
	beforeFirstClaim(t, second.repo, func() { close(started) })
	go func() { done <- second.settle(rows[1], taskResult{TaskStatusSuccess, 20, ""}) }()
	awaitTest(t, started)
	gate.open()
	for i := 0; i < 2; i++ {
		checkError(t, awaitTest(t, done), nil)
	}
	b := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if b.SuccessCount != 2 || b.Status != BatchStatusClosed || b.FinishedAt != 20 {
		t.Fatal(b)
	}
}

func TestMySQLCloseRunning(t *testing.T) {
	for _, want := range []error{nil, ErrTaskExecute, ErrTaskPanic} {
		t.Run(fmt.Sprint(want), func(t *testing.T) {
			r := testRepo(t)
			gate := newGate(t)
			defer gate.open()
			cause := errors.New("业务失败")
			tasks := taskDefinitions(1)
			tasks[0].Handler = func(string) error {
				gate.pause()
				if want == ErrTaskPanic {
					panic(cause)
				}
				if want != nil {
					return cause
				}
				return nil
			}
			log := &testLog{}
			m := testManager(t, r, 1, tasks, WithLogger(log), fixedClock(time.Unix(50, 0)))
			checkError(t, m.AddTaskConfig(taskInput(1)), nil)
			checkError(t, m.Refresh(), nil)
			rows := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning, StartedAt: 1},
				taskRow{TaskID: 1}, taskRow{TaskID: 2, Status: TaskStatusSuccess, RunInstanceID: 2, StartedAt: 3, FinishedAt: 5},
				taskRow{TaskID: 3, Status: TaskStatusFailed, RunInstanceID: 3, StartedAt: 4, FinishedAt: 6, Detail: "原失败"}, taskRow{TaskID: 4})
			done := runAsync(m)
			awaitTest(t, gate.reached)
			checkError(t, m.CloseBatch("B"), nil)
			checkError(t, m.CloseBatch("B"), ErrBatchClosing)
			b := readRows[batchRow](t, r.db, r.batches, "id")[0]
			rows[2].Status, rows[3].Status = TaskStatusClosed, TaskStatusClosed
			got := readRows[taskRow](t, r.db, r.tasks, "id")
			if b.Status != BatchStatusClosing || b.FinishedAt != 0 || b.SuccessCount != 1 || got[0].Status != TaskStatusRunning || !reflect.DeepEqual(got[1:], rows[1:]) {
				t.Fatal(b, got)
			}
			gate.open()
			err := awaitTest(t, done)
			checkError(t, err, want)
			row := readRows[taskRow](t, r.db, r.tasks, "id")[0]
			b = readRows[batchRow](t, r.db, r.batches, "id")[0]
			if b.Status != BatchStatusClosed || b.FinishedAt != 50 || row.RunInstanceID != 1 || row.StartedAt != 50 || row.FinishedAt != 50 {
				t.Fatal(b, row)
			}
			if want != nil {
				checkError(t, err, cause)
				if b.SuccessCount != 1 || row.Status != TaskStatusClosed || !strings.Contains(row.Detail, cause.Error()) || len(log.failures) != 1 {
					t.Fatal(row, b, log)
				}
			} else if row.Status != TaskStatusSuccess || b.SuccessCount != 2 {
				t.Fatal(row, b)
			}
			messages := strings.Join(log.info, "\n")
			if strings.Count(messages, "主动关闭成功") != 1 || !strings.Contains(messages, "原批次 ID=B，关闭任务数=2，剩余执行中=1，批次状态=4") || strings.Count(messages, "批次关闭完成") != 1 {
				t.Fatal(messages)
			}
		})
	}
}

func TestMySQLCloseFinishedFailure(t *testing.T) {
	r := testRepo(t)
	log := &testLog{}
	m := testManager(t, r, 1, nil, WithLogger(log))
	row := seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusFailed, StartedAt: 20, FinishedAt: 30},
		taskRow{TaskID: 1, Status: TaskStatusFailed, StartedAt: 20, FinishedAt: 25, RunInstanceID: 7, Detail: "保留"})[0]
	before := readRows[batchRow](t, r.db, r.batches, "id")[0]
	inject := true
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:fail", func(tx *gorm.DB) {
		if inject && tx.Statement.Table == r.batches {
			tx.AddError(errors.New("拒绝批次更新"))
		}
	}), nil)
	checkError(t, m.CloseBatch("old"), ErrDatabase)
	if row != readRows[taskRow](t, r.db, r.tasks, "id")[0] || before != readRows[batchRow](t, r.db, r.batches, "id")[0] {
		t.Fatal("部分关闭")
	}
	inject = false
	checkError(t, m.CloseBatch("old"), nil)
	checkError(t, m.CloseBatch("old"), ErrBatchClosed)
	row.Status = TaskStatusClosed
	before.Status = BatchStatusClosed
	if row != readRows[taskRow](t, r.db, r.tasks, "id")[0] || before != readRows[batchRow](t, r.db, r.batches, "id")[0] ||
		len(log.info) != 2 || !strings.Contains(log.info[1], "关闭任务数=1，剩余执行中=0，批次状态=5") {
		t.Fatal(log)
	}
}
