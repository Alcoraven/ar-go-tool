package artaskmgr

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type statementLog struct {
	logger.Interface
	mu  sync.Mutex
	sql []string
}

func (l *statementLog) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	stmt, _ := fc()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sql = append(l.sql, stmt)
}

func traceManager(m *Manager) *statementLog {
	log := &statementLog{Interface: logger.Discard}
	m.repo.db = m.repo.db.Session(&gorm.Session{NewDB: true, Logger: log})
	return log
}

func runnableIDs(t *testing.T, m *Manager, now int64) []uint64 {
	t.Helper()
	round := &scheduleRound{}
	checkError(t, m.readRound(round), nil)
	ids := make([]uint64, 0)
	for _, row := range round.rows {
		_, ok, err := m.candidate(round, row, now)
		checkError(t, err, nil)
		if ok {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

func TestMySQLScheduleOwnership(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2))
	checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	rows := seedBatch(t, r, batchRow{BatchID: "owned"},
		taskRow{TaskID: 1}, taskRow{TaskID: 2, Status: TaskStatusRunning, RunInstanceID: 1, InstanceIDs: "9", ExecutableAt: 9000})
	log := traceManager(m)
	err := m.readRound(&scheduleRound{})
	checkError(t, err, ErrTaskStateConflict)
	if !strings.Contains(err.Error(), "owned") || !strings.Contains(err.Error(), "任务 ID=2") {
		t.Fatal(err)
	}
	want := "SELECT " + scheduleColumns + " FROM `" + r.tasks + "` WHERE status IN (0,1,3) ORDER BY " + scheduleOrder
	if len(log.sql) != 1 || log.sql[0] != want {
		t.Fatalf("got %v, want %s", log.sql, want)
	}
	if !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) {
		t.Fatal("unexpected change")
	}
	checkError(t, r.db.Table(r.tasks).Where("id = ?", rows[1].ID).Update("run_instance_id", 2).Error, nil)
	if got := runnableIDs(t, m, 0); !reflect.DeepEqual(got, []uint64{rows[0].ID}) {
		t.Fatal(got)
	}
	if len(log.sql) != 2 {
		t.Fatal(log.sql)
	}
}

func TestMySQLScheduleOrder(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2, 3))
	onlyOther := taskInput(3)
	onlyOther.Config.InstanceIDs = []int{2}
	checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2), onlyOther), nil)
	checkError(t, m.Refresh(), nil)
	low := seedBatch(t, r, batchRow{BatchID: "low", Priority: 3}, taskRow{TaskID: 1, TaskDate: "2025-01-01", Sort: 1})
	high := seedBatch(t, r, batchRow{BatchID: "high", Priority: 1, Status: BatchStatusFinished},
		taskRow{TaskID: 2, Sort: 30, TaskDate: "2026-01-03"},
		taskRow{TaskID: 2, Sort: 30},
		taskRow{TaskID: 1, Sort: 30, ExecutableAt: 100},
		taskRow{TaskID: 2, Sort: 10, TaskDate: "2026-01-02"},
		taskRow{TaskID: 1, Sort: 1, TaskDate: "2026-01-04", ExecutableAt: 101},
		taskRow{TaskID: 3, InstanceIDs: "1"}, taskRow{TaskID: 1, TaskDate: "2026-01-05", InstanceIDs: "2"})
	tie := seedBatch(t, r, batchRow{BatchID: "tie"}, taskRow{TaskID: 1, Sort: 30}, taskRow{TaskID: 2, Sort: 1, TaskDate: "2026-01-02"})
	want := []uint64{high[2].ID, tie[0].ID, high[1].ID, tie[1].ID, high[3].ID, high[0].ID, low[0].ID}
	if got := runnableIDs(t, m, 100); !reflect.DeepEqual(got, want) {
		t.Fatal(got, want)
	}
	if got := runnableIDs(t, m, 99); !reflect.DeepEqual(got, want[1:]) {
		t.Fatal(got)
	}
}

func TestMySQLScheduleBlocking(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2))
	checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0}), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	downstream := seedBatch(t, r, batchRow{BatchID: "downstream"}, taskRow{TaskID: 1})
	seedBatch(t, r, batchRow{BatchID: "done", Status: BatchStatusFinished}, taskRow{TaskID: 2, Status: TaskStatusSuccess})
	if got := runnableIDs(t, m, 0); !reflect.DeepEqual(got, []uint64{downstream[0].ID}) {
		t.Fatal(got)
	}
	blocker := seedBatch(t, r, batchRow{BatchID: "blocker", Priority: 3, Status: BatchStatusFinished},
		taskRow{TaskID: 2, Status: TaskStatusFailed, InstanceIDs: "2", ExecutableAt: 999})
	for _, state := range []TaskStatus{TaskStatusFailed, TaskStatusWaiting, TaskStatusRunning, TaskStatusClosed, TaskStatusSuccess} {
		checkError(t, r.db.Table(r.tasks).Where("id = ?", blocker[0].ID).Updates(map[string]any{"status": state, "run_instance_id": 2}).Error, nil)
		got := runnableIDs(t, m, 0)
		allowed := state == TaskStatusClosed || state == TaskStatusSuccess
		if (len(got) == 1) != allowed {
			t.Fatal(state, got)
		}
	}
	checkError(t, r.db.Table(r.tasks).Where("id = ?", blocker[0].ID).Updates(map[string]any{"status": 0, "run_instance_id": 0, "instance_ids": "1", "executable_at": 0}).Error, nil)
	if got := runnableIDs(t, m, 0); !reflect.DeepEqual(got, []uint64{blocker[0].ID}) {
		t.Fatal(got)
	}
	disabled := taskInput(2)
	disabled.Config.Enabled = false
	checkError(t, m.SaveTaskConfig(disabled), nil)
	checkError(t, m.Refresh(), nil)
	if got := runnableIDs(t, m, 0); !reflect.DeepEqual(got, []uint64{downstream[0].ID}) {
		t.Fatal(got)
	}
	disabled.Config.Enabled = true
	disabled.Config.InstanceIDs = []int{2}
	checkError(t, m.SaveTaskConfig(disabled), nil)
	checkError(t, m.Refresh(), nil)
	if got := runnableIDs(t, m, 0); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestScheduleThirtyDays(t *testing.T) {
	deps := make([]TaskDependency, 30)
	for i := range deps {
		deps[i] = TaskDependency{2, i}
	}
	c, err := encodeConfig(taskInput(1, deps...))
	checkError(t, err, nil)
	s, err := buildSnapshot([]configRow{c, configFixture(2, "")}, nil)
	checkError(t, err, nil)
	m := Manager{snapshot: s, instanceID: 1}
	round := &scheduleRound{blocking: make(map[taskKey]struct{})}
	row := taskRow{TaskID: 1, InstanceIDs: "1", TaskDate: "2024-03-14"}
	keys, ok, err := m.candidate(round, row, 0)
	if err != nil || !ok || len(keys) != 30 {
		t.Fatal(keys, ok, err)
	}
	for _, key := range keys {
		round.blocking[key] = struct{}{}
		_, ok, err := m.candidate(round, row, 0)
		if ok || err != nil {
			t.Fatal(key, ok, err)
		}
		delete(round.blocking, key)
	}
	row.InstanceIDs = ","
	row.ExecutableAt = 1
	_, ok, err = m.candidate(round, row, 0)
	if ok || err != nil {
		t.Fatal(ok, err)
	}
	_, ok, err = m.candidate(round, row, 1)
	if ok || !errors.Is(err, ErrInvalidTaskConfig) {
		t.Fatal(ok, err)
	}
}
