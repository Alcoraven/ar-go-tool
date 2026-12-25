package artaskmgr

import (
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMySQLManagementEligibility(t *testing.T) {
	r := testRepo(t)
	var printed strings.Builder
	sqlLogger := logger.New(log.New(&printed, "", 0), logger.Config{LogLevel: logger.Error})
	r.db = r.db.Session(&gorm.Session{NewDB: true, Logger: sqlLogger})
	capture := &testLog{}
	m := testManager(t, r, 1, nil, WithLogger(capture))
	for status, want := range map[BatchStatus]error{
		BatchStatusWaiting: ErrBatchNotStarted, BatchStatusFinished: ErrBatchFinished,
		BatchStatusClosing: ErrBatchClosing, BatchStatusClosed: ErrBatchClosed, -1: ErrBatchNotFound,
	} {
		id := fmt.Sprint("old-", status)
		if status >= 0 {
			seedBatch(t, r, batchRow{BatchID: id, Status: status}, taskRow{TaskID: 1})
		}
		before := readRows[batchRow](t, r.db, r.batches, "id")
		beforeRows := readRows[taskRow](t, r.db, r.tasks, "id")
		checkError(t, m.CloseBatch(id), want)
		next, err := m.RebuildBatch(RebuildBatchInput{BatchID: id})
		checkError(t, err, want)
		if next != "" || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "新批次 ID=") ||
			!reflect.DeepEqual(before, readRows[batchRow](t, r.db, r.batches, "id")) || !reflect.DeepEqual(beforeRows, readRows[taskRow](t, r.db, r.tasks, "id")) {
			t.Fatal(err, next)
		}
	}
	if len(capture.info) != 1 || len(capture.failures) > 0 || printed.Len() != 0 {
		t.Fatal(capture, printed.String())
	}
}

func TestMySQLRebuildRecords(t *testing.T) {
	r := testRepo(t)
	log := &testLog{}
	m := testManager(t, r, 9, taskDefinitions(1, 2), WithLogger(log), fixedClock(time.Unix(60, 0)))
	a, b := taskInput(1), taskInput(2)
	a.Config.InstanceIDs = []int{2, 3}
	a.Config.StartMinute, a.Config.Sort = 110, 13
	b.Config.GroupID, b.Config.AutoCreate = 77, false
	checkError(t, m.AddTaskConfig(a, b), nil)
	old := seedBatch(t, r, batchRow{BatchID: "B", Status: BatchStatusRunning, Priority: 7, StartedAt: 5, Mode: BatchModeContinue},
		taskRow{TaskID: 1, TaskDate: "2026-12-01", InstanceIDs: "1,2", Status: TaskStatusFailed, Sort: 4, ExecutableAt: 4, StartedAt: 5, FinishedAt: 70, RunInstanceID: 1, Detail: "失败"},
		taskRow{TaskID: 1, TaskDate: "2026-12-02", Status: TaskStatusSuccess, RunInstanceID: 1, StartedAt: 6, FinishedAt: 8},
		taskRow{TaskID: 1, TaskDate: "2026-12-03", InstanceIDs: "3", Sort: 9, ExecutableAt: 99},
		taskRow{TaskID: 2, Status: TaskStatusClosed, Sort: 2, ExecutableAt: 12},
		taskRow{TaskID: 3, Status: TaskStatusSuccess, StartedAt: 7, FinishedAt: 9, RunInstanceID: 3})
	before := readRows[batchRow](t, r.db, r.batches, "id")[0]
	id, err := m.RebuildBatch(RebuildBatchInput{BatchID: "B", CreatorID: 8, CreatorName: "管理员"})
	checkError(t, err, nil)
	if id == "" || id == "B" {
		t.Fatal(id)
	}
	_, err = m.RebuildBatch(RebuildBatchInput{BatchID: "B"})
	checkError(t, err, ErrBatchClosed)
	batches := readRows[batchRow](t, r.db, r.batches, "id")
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	before.Status, before.FinishedAt = BatchStatusClosed, 70
	want := batchRow{BatchID: id, Name: "重建批次_" + id, Priority: 7, Mode: BatchModeContinue, TaskCount: 3, CreatedAt: 60, CreatorID: 8, CreatorName: "管理员"}
	if len(batches) != 2 || batches[0] != before || len(rows) != 8 {
		t.Fatal(batches, rows)
	}
	want.ID = batches[1].ID
	if batches[1] != want || want.ID == before.ID {
		t.Fatal(batches)
	}
	old[0].Status, old[2].Status = TaskStatusClosed, TaskStatusClosed
	if !reflect.DeepEqual(rows[:5], old) {
		t.Fatal(rows)
	}
	for i, j := range []int{0, 2, 3} {
		src, dst := old[j], rows[i+5]
		if dst.ID <= old[4].ID || dst != (taskRow{ID: dst.ID, BatchID: id, TaskID: src.TaskID, TaskDate: src.TaskDate,
			Priority: src.Priority, Sort: src.Sort, InstanceIDs: src.InstanceIDs, ExecutableAt: src.ExecutableAt}) {
			t.Fatal(src, dst)
		}
	}
	if len(log.info) != 2 || !strings.Contains(log.info[1], "原批次 ID=B，新批次 ID="+id+"，重建任务数=3，创建人 ID=8，创建人=管理员") {
		t.Fatal(log)
	}
}

func TestMySQLRebuildSources(t *testing.T) {
	for _, daily := range []bool{false, true} {
		t.Run(fmt.Sprint(daily), func(t *testing.T) {
			r := testRepo(t)
			tasks := taskDefinitions(1, 2)
			tasks[0].Handler = func(string) error { return errors.New("首次失败") }
			m := testManager(t, r, 1, tasks)
			checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
			checkError(t, m.Refresh(), nil)
			day := "2024-03-01"
			var id string
			if daily {
				ids, err := m.CreateDailyBatch(day)
				checkError(t, err, nil)
				id = ids[0]
			} else {
				var err error
				id, err = m.CreateBatch(manualInput([]int{1, 2}, day, 1, 2))
				checkError(t, err, nil)
			}
			checkError(t, m.Run(), ErrTaskExecute)
			before := readRows[batchRow](t, r.db, r.batches, "id")[0]
			old := readRows[taskRow](t, r.db, r.tasks, "id")
			if daily && old[1].Status != TaskStatusWaiting || !daily && old[1].Status != TaskStatusClosed {
				t.Fatal(old)
			}
			newID, err := m.RebuildBatch(RebuildBatchInput{BatchID: id, Name: "指定名称"})
			checkError(t, err, nil)
			batches := readRows[batchRow](t, r.db, r.batches, "id")
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if len(batches) != 2 || batches[0].Status != BatchStatusClosed || !daily && batches[0].FinishedAt != before.FinishedAt ||
				batches[1].BatchID != newID || batches[1].Name != "指定名称" || batches[1].Mode != before.Mode || batches[1].Priority != before.Priority ||
				len(rows) != 4 || rows[2].TaskID != 1 || rows[3].TaskID != 2 || rows[2].Status != TaskStatusWaiting || rows[3].Status != TaskStatusWaiting {
				t.Fatal(batches, rows)
			}
		})
	}
}

func TestMySQLRebuildConfig(t *testing.T) {
	r := testRepo(t)
	log := &testLog{}
	m := testManager(t, r, 9, taskDefinitions(1, 2), WithLogger(log))
	other := testManager(t, peerRepo(t, r), 8, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	old := seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusRunning, StartedAt: 3},
		taskRow{TaskID: 1, Status: TaskStatusFailed}, taskRow{TaskID: 2, InstanceIDs: "1,2"}, taskRow{TaskID: 2, InstanceIDs: "3", TaskDate: "2026-01-02"})
	before := readRows[batchRow](t, r.db, r.batches, "id")
	reject := func(manager *Manager, want error) {
		t.Helper()
		id, err := manager.RebuildBatch(RebuildBatchInput{BatchID: "old"})
		checkError(t, err, want)
		if id != "" || !strings.Contains(err.Error(), "任务 ID=2") || !strings.Contains(err.Error(), "日期=") ||
			!reflect.DeepEqual(old, readRows[taskRow](t, r.db, r.tasks, "id")) || !reflect.DeepEqual(before, readRows[batchRow](t, r.db, r.batches, "id")) {
			t.Fatal(id, err)
		}
	}
	reject(m, ErrTaskConfigNotFound)
	c := taskInput(2)
	c.Config.Enabled = false
	checkError(t, m.AddTaskConfig(c), nil)
	reject(m, ErrTaskConfigNotFound)
	c.Config.Enabled = true
	checkError(t, m.SaveTaskConfig(c), nil)
	reject(other, ErrTaskNotRegistered)
	reject(m, ErrNoMatchingInstance)
	checkError(t, r.db.Table(r.configs).Where("task_id=2").Update("instance_ids", "a").Error, nil)
	reject(m, ErrInvalidTaskConfig)
	if len(log.info) != 1 || len(log.failures) > 0 {
		t.Fatal(log)
	}
}

func TestMySQLRebuildRollback(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	rows := make([]taskRow, 503)
	for i := range rows {
		rows[i] = taskRow{TaskID: 1, TaskDate: time.Date(2024, 1, i+1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)}
	}
	old := seedBatch(t, r, batchRow{BatchID: "old", Status: BatchStatusRunning, StartedAt: 1}, rows...)
	before := readRows[batchRow](t, r.db, r.batches, "id")
	cause := errors.New("拒绝后段写入")
	stage, parts := 0, 0
	checkError(t, r.db.Callback().Create().Before("gorm:create").Register("test:part", func(tx *gorm.DB) {
		if tx.Statement.Table == r.tasks {
			parts++
			if stage == 1 && parts == 3 {
				tx.AddError(cause)
			}
		}
	}), nil)
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:old", func(tx *gorm.DB) {
		if stage == 2 && tx.Statement.Table == r.batches {
			tx.AddError(cause)
		}
	}), nil)
	for stage = 1; stage <= 2; stage++ {
		parts = 0
		id, err := m.RebuildBatch(RebuildBatchInput{BatchID: "old"})
		checkError(t, err, ErrDatabase)
		checkError(t, err, cause)
		if id != "" || parts != 3 || !reflect.DeepEqual(old, readRows[taskRow](t, r.db, r.tasks, "id")) || !reflect.DeepEqual(before, readRows[batchRow](t, r.db, r.batches, "id")) {
			t.Fatal(stage, parts, id, err)
		}
	}
	parts = 0
	id, err := m.RebuildBatch(RebuildBatchInput{BatchID: "old"})
	checkError(t, err, nil)
	if id == "" || parts != 3 || countRows(t, r.db, r.tasks) != 1006 || countRows(t, r.db, r.batches) != 2 {
		t.Fatal(parts, id)
	}
}
