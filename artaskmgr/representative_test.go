package artaskmgr

import (
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// 两个实例竞争日常任务，第三个实例按可控的本地业务日期逐小时触发。
func TestMySQLClockedInstances(t *testing.T) {
	r := testRepo(t)
	loc := time.FixedZone("UTC+8", 8*3600)
	start := time.Date(2026, 12, 24, 0, 0, 0, 0, loc)
	date := start.Format(time.DateOnly)
	var clock atomic.Int64
	clock.Store(start.Unix())
	now := WithNowFunc(func() time.Time { return time.Unix(clock.Load(), 0).In(loc) })
	dailyEntered := make(chan int64, 2)
	released := newGate(t)
	var hourly []int
	tasks := taskDefinitions(1, 2)
	inputs := []TaskConfigInput{taskInput(1), taskInput(2)}
	for i := range tasks {
		id := tasks[i].ID
		tasks[i].Handler = func(day string) error {
			if day != date {
				return fmt.Errorf("unexpected date %s", day)
			}
			dailyEntered <- id
			<-released.released
			return nil
		}
	}
	for h := 0; h < 24; h++ {
		hour := h
		id := int64(100 + hour)
		c := taskInput(id, TaskDependency{1, 0})
		c.Config.InstanceIDs = []int{3}
		c.Config.GroupID = 1
		c.Config.StartMinute = hour * 60
		inputs = append(inputs, c)
		tasks = append(tasks, Task{ID: id, Name: fmt.Sprintf("%02d 点", hour), Handler: func(day string) error {
			if day != date || clock.Load() != start.Add(time.Duration(hour)*time.Hour).Unix() {
				return fmt.Errorf("执行时刻或业务日期有误 %d %s", hour, day)
			}
			hourly = append(hourly, hour)
			return nil
		}})
	}
	one := testManager(t, r, 1, tasks, now)
	checkError(t, one.AddTaskConfig(inputs...), nil)
	checkError(t, one.Refresh(), nil)
	two := testManager(t, peerRepo(t, r), 2, tasks, now)
	three := testManager(t, peerRepo(t, r), 3, tasks, now)
	ids, err := three.CreateDailyBatch(date)
	checkError(t, err, nil)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	first, second := runAsync(one), runAsync(two)
	if awaitTest(t, dailyEntered) == awaitTest(t, dailyEntered) {
		t.Fatal("重复执行")
	}
	checkError(t, three.Run(), nil)
	if len(hourly) != 0 {
		t.Fatal("跨实例依赖未阻塞", hourly)
	}
	released.open()
	checkError(t, awaitTest(t, first), nil)
	checkError(t, awaitTest(t, second), nil)
	for h := 0; h < 24; h++ {
		executable := start.Add(time.Duration(h) * time.Hour).Unix()
		clock.Store(executable - 1)
		checkError(t, three.Run(), nil)
		if len(hourly) != h {
			t.Fatal("提前执行", h, hourly)
		}
		clock.Store(executable)
		checkError(t, three.Run(), nil)
		if len(hourly) != h+1 || hourly[h] != h {
			t.Fatal("到点未执行", h, hourly)
		}
	}
	batches := readRows[batchRow](t, r.db, r.batches, "id")
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(rows) != 26 || len(batches) != 2 || batches[0].SuccessCount != 2 || batches[1].SuccessCount != 24 ||
		batches[0].Status != BatchStatusFinished || batches[1].Status != BatchStatusFinished || rows[0].RunInstanceID == rows[1].RunInstanceID {
		t.Fatal(batches, rows)
	}
	for i, row := range rows {
		if row.Status != TaskStatusSuccess || row.StartedAt != row.ExecutableAt || row.FinishedAt != row.StartedAt ||
			(i >= 2 && row.RunInstanceID != 3) || (i < 2 && row.RunInstanceID != 1 && row.RunInstanceID != 2) {
			t.Fatal(row)
		}
	}
	t.Logf("日常任务执行实例 %d、%d，实例 3 按小时执行 %v", rows[0].RunInstanceID, rows[1].RunInstanceID, hourly)
}

// 同一任务、同一天的两条记录分别保留旧范围和新范围，依赖随实例刷新生效。
func TestMySQLConfigurationLifecycle(t *testing.T) {
	r := testRepo(t)
	now := fixedClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	const date = "2026-12-24"
	var calls []int64
	tasks := taskDefinitions(1, 2)
	for i := range tasks {
		id := tasks[i].ID
		tasks[i].Handler = func(string) error { calls = append(calls, id); return nil }
	}
	one := testManager(t, r, 1, tasks, now)
	a, b := taskInput(1), taskInput(2)
	a.Config.AutoCreate, b.Config.AutoCreate = false, false
	a.Config.InstanceIDs = []int{1}
	checkError(t, one.AddTaskConfig(a, b), nil)
	checkError(t, one.Refresh(), nil)
	_, err := one.CreateBatch(manualInput([]int{1}, date, 1))
	checkError(t, err, nil)
	old := readRows[taskRow](t, r.db, r.tasks, "id")[0]
	a.Config.Enabled = false
	checkError(t, one.SaveTaskConfig(a), nil)
	checkError(t, one.Refresh(), nil)
	checkError(t, one.Run(), nil)
	ids, err := one.CreateDailyBatch(date)
	checkError(t, err, nil)
	if len(calls) != 0 || len(ids) != 0 {
		t.Fatal(calls, ids)
	}

	a.Config.Enabled, a.Config.AutoCreate = true, true
	a.Config.InstanceIDs = []int{2}
	a.Config.StartMinute, a.Config.Sort = 75, 4
	a.Dependencies = []TaskDependency{{TaskID: 2}}
	checkError(t, one.SaveTaskConfig(a), nil)
	checkError(t, one.Refresh(), nil)
	two := testManager(t, peerRepo(t, r), 2, tasks, now)
	if countRows(t, r.db, r.tasks) != 1 {
		t.Fatal("刷新或初始化自动补建了任务")
	}
	ids, err = two.CreateDailyBatch(date)
	checkError(t, err, nil)
	_, err = one.CreateBatch(manualInput([]int{1}, date, 2))
	checkError(t, err, nil)
	checkError(t, two.Run(), nil)
	if len(calls) != 0 {
		t.Fatal("未等待新增前置", calls)
	}
	checkError(t, one.Run(), nil)
	checkError(t, two.Run(), nil)
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(rows) != 3 || len(ids) != 1 || rows[0] != old || rows[1].BatchID != ids[0] ||
		rows[1].RunInstanceID != 2 || rows[1].InstanceIDs != "2" || rows[1].Sort != 4 ||
		rows[1].ExecutableAt != old.ExecutableAt+75*60 || !reflect.DeepEqual(calls, []int64{2, 1}) {
		t.Fatal(rows, ids, calls)
	}
	a.Config.InstanceIDs = []int{1, 2}
	checkError(t, one.SaveTaskConfig(a), nil)
	checkError(t, one.Run(), nil)
	if len(calls) != 2 {
		t.Fatal("未刷新即改变了调度资格", calls)
	}
	checkError(t, one.Refresh(), nil)
	checkError(t, one.Run(), nil)
	got := readRows[taskRow](t, r.db, r.tasks, "id")[0]
	if got.Status != TaskStatusSuccess || got.RunInstanceID != 1 || got.InstanceIDs != "1" ||
		got.ExecutableAt != old.ExecutableAt || got.Sort != old.Sort || !reflect.DeepEqual(calls, []int64{2, 1, 1}) {
		t.Fatal(got, calls)
	}
}

// 每个 30 天窗口仅有一条失败记录，分别命中 0～29 天偏移，另留一个空窗口作对照。
func TestMySQLThirtyFailedDates(t *testing.T) {
	r := testRepo(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	businessErr := errors.New("前置任务失败")
	var calls []string
	tasks := []Task{
		{ID: 1, Name: "下游", Handler: func(day string) error { calls = append(calls, day); return nil }},
		{ID: 2, Name: "前置", Handler: func(string) error { return businessErr }},
	}
	m := testManager(t, r, 1, tasks, fixedClock(now))
	pre := CreateBatchInput{Mode: BatchModeContinue, InstanceIDs: []int{1}}
	downstream := manualInput([]int{1}, now.Format(time.DateOnly), 1)
	deps := make([]TaskDependency, 30)
	for offset := range deps {
		deps[offset] = TaskDependency{TaskID: 2, DiffDay: offset}
		target := now.AddDate(0, 0, -31*(offset+1))
		day := target.Format(time.DateOnly)
		failedDay := target.AddDate(0, 0, -offset).Format(time.DateOnly)
		pre.Tasks = append(pre.Tasks, CreateTaskInput{2, failedDay, failedDay})
		downstream.Tasks = append(downstream.Tasks, CreateTaskInput{1, day, day})
	}
	checkError(t, m.AddTaskConfig(taskInput(1, deps...), taskInput(2)), nil)
	checkError(t, m.Refresh(), nil)
	_, err := m.CreateBatch(pre)
	checkError(t, err, nil)
	for range deps {
		checkError(t, m.Run(), businessErr)
	}
	id, err := m.CreateBatch(downstream)
	checkError(t, err, nil)
	checkError(t, m.Run(), nil)
	_, total, err := m.GetBatchTaskList(BatchTaskQuery{BatchIDs: []string{id}, Statuses: []TaskStatus{TaskStatusWaiting}})
	checkError(t, err, nil)
	if total != 30 || !reflect.DeepEqual(calls, []string{now.Format(time.DateOnly)}) {
		t.Fatal(total, calls)
	}
}
