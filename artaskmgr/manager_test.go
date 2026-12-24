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

func taskDefinitions(ids ...int64) []Task {
	tasks := make([]Task, 0, len(ids))
	for _, id := range ids {
		tasks = append(tasks, Task{ID: id, Name: fmt.Sprintf("任务%d", id), Handler: func(string) error { return nil }})
	}
	return tasks
}

func testManager(t *testing.T, r repository, id int, tasks []Task, opts ...Option) *Manager {
	t.Helper()
	options := []Option{WithTablePrefix(strings.TrimSuffix(r.configs, "task_config")), WithLogger(&testLog{})}
	m, err := New(r.db, id, tasks, append(options, opts...)...)
	checkError(t, err, nil)
	return m
}

func seedBatch(t *testing.T, r repository, batch batchRow, tasks ...taskRow) []taskRow {
	t.Helper()
	batch.TaskCount = len(tasks)
	if batch.Priority == 0 {
		batch.Priority = 1
	}
	if batch.Mode == 0 {
		batch.Mode = BatchModeInterrupt
	}
	for i := range tasks {
		row := &tasks[i]
		row.BatchID = batch.BatchID
		row.Priority = batch.Priority
		if row.InstanceIDs == "" {
			row.InstanceIDs = "1,2"
		}
		if row.TaskDate == "" {
			row.TaskDate = "2026-01-01"
		}
		if row.Sort == 0 {
			row.Sort = 10
		}
		if row.Status == TaskStatusSuccess {
			batch.SuccessCount++
		}
	}
	checkError(t, r.db.Table(r.batches).Create(&batch).Error, nil)
	checkError(t, r.db.Table(r.tasks).Create(&tasks).Error, nil)
	return tasks
}

func TestInvalidDB(t *testing.T) {
	for _, db := range []*gorm.DB{nil, {}, {Config: &gorm.Config{}}} {
		_, err := New(db, 1, nil)
		checkError(t, err, ErrInvalidArgument)
	}
}

func TestMySQLNew(t *testing.T) {
	db := testDB(t)
	prefix := testPrefix()
	r := newRepository(db, prefix)
	cleanTables(t, r)
	tasks := taskDefinitions(1, 2)
	_, err := New(db, 1, tasks, WithTablePrefix(prefix))
	checkError(t, err, ErrDatabase)
	if db.Migrator().HasTable(r.configs) {
		t.Fatal("implicit migration")
	}
	tx := db.Begin()
	_, err = New(tx, 1, tasks, WithTablePrefix(prefix))
	checkError(t, err, ErrInvalidArgument)
	checkError(t, tx.Rollback().Error, nil)
	capture := &testLog{}
	m := testManager(t, r, 1, tasks, WithAutoMigrate(true), WithLogger(capture))
	if len(m.snapshot.configs) != 0 || countRows(t, db, r.configs) != 0 || len(capture.info) != 1 {
		t.Fatal(capture.info)
	}
	rows := []configRow{configFixture(1, "2-0"), configFixture(2, ""), configFixture(3, "")}
	rows[1].InstanceIDs = "2"
	rows[2].Enabled = 0
	checkError(t, db.Table(r.configs).Create(&rows).Error, nil)
	_, err = New(db, 1, tasks[:1], WithTablePrefix(prefix))
	checkError(t, err, ErrTaskNotRegistered)
	checkError(t, m.Refresh(), nil)
	if len(m.snapshot.configs) != 3 || len(m.snapshot.dependencies[1]) != 1 {
		t.Fatal(m.snapshot)
	}
	checkError(t, db.Table(r.configs).Where("task_id = 2").Update("dependencies", "1-0").Error, nil)
	_, err = New(db, 1, tasks, WithTablePrefix(prefix))
	checkError(t, err, ErrCircularDependency)
}

func TestMySQLRecovery(t *testing.T) {
	r := testRepo(t)
	rows := seedBatch(t, r, batchRow{BatchID: "A", Mode: BatchModeInterrupt, Status: BatchStatusRunning, StartedAt: 100},
		taskRow{TaskID: 1, Status: TaskStatusRunning, StartedAt: 101, RunInstanceID: 1},
		taskRow{TaskID: 2, Status: TaskStatusRunning, StartedAt: 102, RunInstanceID: 2},
		taskRow{TaskID: 3, Status: TaskStatusSuccess, StartedAt: 103, FinishedAt: 104, RunInstanceID: 1},
		taskRow{TaskID: 4, Status: TaskStatusFailed, StartedAt: 105, FinishedAt: 106, RunInstanceID: 1, Detail: "failure"},
		taskRow{TaskID: 5, Status: TaskStatusClosed},
	)
	more := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning, StartedAt: 110},
		taskRow{TaskID: 6, Status: TaskStatusRunning, StartedAt: 111, RunInstanceID: 1})
	batches := readRows[batchRow](t, r.db, r.batches, "id")
	want := append(rows, more...)
	for _, i := range []int{0, 5} {
		want[i].Status = TaskStatusWaiting
		want[i].RunInstanceID = 0
		want[i].StartedAt = 0
	}
	capture := &testLog{}
	testManager(t, r, 1, taskDefinitions(1, 2, 3, 4, 5, 6), WithLogger(capture))
	got := readRows[taskRow](t, r.db, r.tasks, "id")
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(batches, readRows[batchRow](t, r.db, r.batches, "id")) {
		t.Fatal(got, want)
	}
	if len(capture.info) != 3 || !strings.Contains(capture.info[0], "任务1") || !strings.Contains(capture.info[1], "批次 ID=B") {
		t.Fatal(capture.info)
	}
	cause := errors.New("update failed")
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:fail", func(db *gorm.DB) { db.AddError(cause) }), nil)
	m, err := New(r.db, 2, nil, WithTablePrefix(strings.TrimSuffix(r.tasks, "batch_task")))
	checkError(t, err, ErrDatabase)
	checkError(t, err, cause)
	if m != nil || !reflect.DeepEqual(got, readRows[taskRow](t, r.db, r.tasks, "id")) {
		t.Fatal(m)
	}
}

func TestMySQLRefresh(t *testing.T) {
	r := testRepo(t)
	cfg := configFixture(1, "")
	checkError(t, r.db.Table(r.configs).Create(&cfg).Error, nil)
	m := testManager(t, r, 1, taskDefinitions(1))
	old := m.snapshot
	checkError(t, r.db.Table(r.configs).Where("task_id=1").Update("dependencies", "1-0").Error, nil)
	checkError(t, m.Refresh(), ErrCircularDependency)
	if m.snapshot != old {
		t.Fatal("cycle replaced snapshot")
	}
	checkError(t, r.db.Table(r.configs).Where("task_id=1").Update("dependencies", "").Error, nil)
	cfg = configFixture(2, "")
	checkError(t, r.db.Table(r.configs).Create(&cfg).Error, nil)
	checkError(t, m.Refresh(), ErrTaskNotRegistered)
	if m.snapshot != old {
		t.Fatal("missing handler replaced snapshot")
	}
	checkError(t, r.db.Table(r.configs).Where("task_id=2").Update("enabled", 0).Error, nil)
	m.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- m.Refresh() }()
	select {
	case err := <-done:
		checkError(t, err, nil)
	case <-time.After(time.Second):
		m.mu.Unlock()
		t.Fatal("blocked Refresh")
	}
	m.mu.Unlock()
	if m.snapshot != old {
		t.Fatal("busy refresh replaced snapshot")
	}
	checkError(t, m.Refresh(), nil)
	if m.snapshot == old || len(m.snapshot.configs) != 2 || countRows(t, r.db, r.batches) != 0 {
		t.Fatal(m.snapshot)
	}
	old = m.snapshot
	checkError(t, r.db.Exec("DROP TABLE `"+r.configs+"`").Error, nil)
	checkError(t, m.Refresh(), ErrDatabase)
	if m.snapshot != old {
		t.Fatal("failed query replaced snapshot")
	}
}
