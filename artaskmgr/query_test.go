package artaskmgr

import (
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestMySQLConfigQueries(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(101, 102, 103, 104))
	a := taskInput(101, TaskDependency{102, 0}, TaskDependency{102, 1}, TaskDependency{104, 0})
	a.Config.GroupID = 3
	a.Config.AutoCreate = false
	b := taskInput(102, TaskDependency{103, 0})
	c := taskInput(103, TaskDependency{103, 1})
	d := taskInput(104, TaskDependency{101, 0})
	d.Config.Enabled = false
	e := taskInput(105)
	e.Config.Enabled = false
	e.Config.AutoCreate = false
	checkError(t, m.AddTaskConfig(e, d, c, b, a), nil)
	log := traceManager(m)
	list, total, err := m.GetTaskConfigList(TaskConfigQuery{TaskName: "missing"})
	checkError(t, err, nil)
	if list == nil || total != 0 || len(list) != 0 || len(log.sql) != 0 {
		t.Fatal(list, total, log.sql)
	}
	off, on := false, true
	q := TaskConfigQuery{TaskIDs: []int64{101, 102}, TaskName: "务10", GroupIDs: []int64{2, 3}, Dependencies: "2-1,104", Enabled: &on, AutoCreate: &off}
	list, total, err = m.GetTaskConfigList(q)
	checkError(t, err, nil)
	if total != 1 || len(list) != 1 || list[0].TaskName != "任务101" || !reflect.DeepEqual(list[0].Dependencies, a.Dependencies) {
		t.Fatal(list, total)
	}
	if len(log.sql) != 2 || !strings.Contains(log.sql[0], "count(*)") || !strings.Contains(log.sql[1], "ORDER BY task_id ASC") {
		t.Fatal(log.sql)
	}
	list[0].InstanceIDs[0] = 50
	list[0].Dependencies[0].TaskID = 55
	list, total, err = m.GetTaskConfigList(TaskConfigQuery{Enabled: &off})
	checkError(t, err, nil)
	if total != 2 || list[0].TaskID != 104 || list[1].TaskName != "" || list[1].TaskID != 105 {
		t.Fatal(list, total)
	}
	list, total, err = m.GetTaskConfigList(TaskConfigQuery{PageSize: 2, Page: 2})
	checkError(t, err, nil)
	if total != 5 || len(list) != 2 || list[0].TaskID != 103 || list[1].TaskID != 104 {
		t.Fatal(list, total)
	}
	if len(m.snapshot.configs) != 0 {
		t.Fatal("unexpected implicit refresh")
	}
	for _, test := range []struct {
		get       func(int64, bool) ([]int64, error)
		id        int64
		recursive bool
		want      []int64
	}{
		{m.GetTaskDependencies, 101, false, []int64{102}},
		{m.GetTaskDependencies, 101, true, []int64{102, 103}},
		{m.GetTaskDependencies, 103, true, []int64{103}},
		{m.GetTaskDependents, 103, false, []int64{102, 103}},
		{m.GetTaskDependents, 103, true, []int64{101, 102, 103}},
		{m.GetTaskDependents, 101, false, []int64{}},
	} {
		ids, err := test.get(test.id, test.recursive)
		checkError(t, err, nil)
		if !reflect.DeepEqual(ids, test.want) {
			t.Fatal(ids, test.want)
		}
	}
	for _, id := range []int64{104, 404} {
		_, err := m.GetTaskDependencies(id, false)
		checkError(t, err, ErrTaskConfigNotFound)
		_, err = m.GetTaskDependents(id, true)
		checkError(t, err, ErrTaskConfigNotFound)
	}
	_, err = m.CreateBatch(manualInput([]int{1}, "2024-01-01", 101))
	checkError(t, err, nil)
	checkError(t, m.Run(), nil)
	if got := readRows[taskRow](t, r.db, r.tasks, "id"); got[0].Status != TaskStatusWaiting {
		t.Fatal(got)
	}
	checkError(t, m.Refresh(), nil)
	checkError(t, m.Run(), nil)
	if got := readRows[taskRow](t, r.db, r.tasks, "id"); got[0].Status != TaskStatusSuccess {
		t.Fatal(got)
	}
}

func TestMySQLBatchQueries(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(10, 11))
	a := seedBatch(t, r, batchRow{BatchID: "A", Priority: 5, Name: "手动_10%", CreatedAt: 100, CreatorID: 7, CreatorName: "user", Mode: BatchModeContinue, Status: BatchStatusRunning},
		taskRow{TaskID: 10, TaskDate: "2025-12-31", StartedAt: 200, FinishedAt: 210, RunInstanceID: 2, Status: TaskStatusSuccess},
		taskRow{TaskID: 11, TaskDate: "2026-01-01", StartedAt: 250, RunInstanceID: 1, Status: TaskStatusRunning},
		taskRow{TaskID: 12, TaskDate: "2026-01-02", InstanceIDs: "2"})
	b := seedBatch(t, r, batchRow{BatchID: "B", Priority: 3, Name: "手动X10X", CreatedAt: 101, CreatorID: 8, Status: BatchStatusFinished},
		taskRow{TaskID: 10, TaskDate: "2026-01-01", StartedAt: 201, FinishedAt: 300, RunInstanceID: 1, Status: TaskStatusFailed, Detail: "reason"})
	log := traceManager(m)
	batches, total, err := m.GetBatchList(BatchQuery{BatchIDs: []string{"A", "B"}, Name: "_10%", CreatorIDs: []int64{7, 9}, Priorities: []int{5},
		Modes: []BatchMode{BatchModeContinue}, Statuses: []BatchStatus{BatchStatusRunning}, StartTime: 100, EndTime: 100})
	checkError(t, err, nil)
	if len(batches) != 1 || total != 1 || batches[0].BatchID != "A" || batches[0].CreatorName != "user" || batches[0].SuccessCount != 1 {
		t.Fatal(batches, total)
	}
	batches, total, err = m.GetBatchList(BatchQuery{Page: 1, PageSize: 1})
	checkError(t, err, nil)
	if len(batches) != 1 || total != 2 || batches[0].BatchID != "B" {
		t.Fatal(batches, total)
	}
	batches, total, err = m.GetBatchList(BatchQuery{Name: "_10%"})
	checkError(t, err, nil)
	if total != 1 || batches[0].BatchID != "A" {
		t.Fatal(batches, total)
	}
	batches, total, err = m.GetBatchList(BatchQuery{StartTime: 102})
	checkError(t, err, nil)
	if total != 0 || batches == nil || len(batches) != 0 {
		t.Fatal(batches, total)
	}
	cases := []struct {
		query BatchTaskQuery
		want  []uint64
	}{
		{BatchTaskQuery{TaskIDs: []int64{10}}, []uint64{b[0].ID, a[0].ID}},
		{BatchTaskQuery{StartDate: "2026-01-01", EndDate: "2026-01-01"}, []uint64{b[0].ID, a[1].ID}},
		{BatchTaskQuery{StartDate: "2026-01-02"}, []uint64{a[2].ID}},
		{BatchTaskQuery{EndDate: "2025-12-31"}, []uint64{a[0].ID}},
		{BatchTaskQuery{RunInstanceIDs: []int{2}}, []uint64{a[0].ID}},
		{BatchTaskQuery{RunInstanceIDs: []int{0}}, []uint64{a[2].ID}},
		{BatchTaskQuery{StartedAtTo: 201}, []uint64{b[0].ID, a[0].ID}},
		{BatchTaskQuery{FinishedAtTo: 210}, []uint64{a[0].ID}},
		{BatchTaskQuery{FinishedAtFrom: 211}, []uint64{b[0].ID}},
		{BatchTaskQuery{IDs: []uint64{a[0].ID, a[1].ID, b[0].ID}, BatchIDs: []string{"A"}, TaskIDs: []int64{10, 11},
			TaskName: "务1", RunInstanceIDs: []int{1, 2}, Priorities: []int{5}, Statuses: []TaskStatus{TaskStatusRunning, TaskStatusSuccess},
			StartedAtFrom: 200, StartedAtTo: 201, FinishedAtFrom: 210, FinishedAtTo: 210}, []uint64{a[0].ID}},
		{BatchTaskQuery{TaskName: "无匹配"}, []uint64{}},
	}
	for _, tc := range cases {
		rows, total, err := m.GetBatchTaskList(tc.query)
		checkError(t, err, nil)
		got := make([]uint64, 0)
		for _, row := range rows {
			got = append(got, row.ID)
		}
		if rows == nil || total != int64(len(tc.want)) || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%+v: %v %d want %v", tc.query, got, total, tc.want)
		}
	}
	rows, total, err := m.GetBatchTaskList(BatchTaskQuery{PageSize: 2})
	checkError(t, err, nil)
	if total != 4 || len(rows) != 2 || rows[0].TaskName != "任务10" || rows[0].Detail != "reason" || rows[1].TaskName != "" || !reflect.DeepEqual(rows[1].InstanceIDs, []int{2}) {
		t.Fatal(rows, total)
	}
	for _, stmt := range log.sql {
		if strings.Contains(stmt, " JOIN ") || strings.Contains(stmt, "GROUP BY") {
			t.Fatal(stmt)
		}
	}
}

func TestNormalizePage(t *testing.T) {
	for _, tc := range []struct{ page, size, offset, limit int }{
		{0, 0, 0, 10}, {0, 7, 0, 7}, {2, 0, 10, 10},
		{2, math.MaxInt, math.MaxInt, math.MaxInt},
		{math.MaxInt/2 + 1, 2, math.MaxInt - 1, 2},
	} {
		got, err := normalizePage(tc.page, tc.size)
		checkError(t, err, nil)
		if got.offset != tc.offset || got.limit != tc.limit {
			t.Fatalf("分页=%+v，实际=%+v", tc, got)
		}
	}
	for _, tc := range []struct{ page, size int }{
		{math.MinInt, 1}, {1, math.MinInt}, {math.MaxInt/2 + 2, 2}, {math.MaxInt/10 + 2, 0},
	} {
		_, err := normalizePage(tc.page, tc.size)
		checkError(t, err, ErrInvalidArgument)
	}
}

func TestMySQLListValidation(t *testing.T) {
	m := testManager(t, testRepo(t), 1, taskDefinitions(1))
	log := traceManager(m)
	for _, p := range []struct{ page, size int }{
		{-1, 0}, {0, -1}, {math.MaxInt/2 + 2, 2}, {math.MaxInt, 0},
	} {
		for _, name := range []string{"务1", "missing", ""} {
			_, _, err := m.GetTaskConfigList(TaskConfigQuery{TaskName: name, Page: p.page, PageSize: p.size})
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("配置列表 名称=%q 分页=%+v 错误=%v", name, p, err)
			}
			_, _, err = m.GetBatchTaskList(BatchTaskQuery{TaskName: name, Page: p.page, PageSize: p.size})
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("任务列表 名称=%q 分页=%+v 错误=%v", name, p, err)
			}
		}
		_, _, err := m.GetBatchList(BatchQuery{Page: p.page, PageSize: p.size})
		checkError(t, err, ErrInvalidArgument)
	}
	for _, q := range []BatchTaskQuery{
		{StartDate: "2025-02-29"}, {EndDate: "bad"}, {StartDate: "2026-01-02", EndDate: "2026-01-01"},
		{StartedAtFrom: 20, StartedAtTo: 10}, {FinishedAtFrom: 20, FinishedAtTo: 10},
	} {
		q.TaskName = "missing"
		_, _, err := m.GetBatchTaskList(q)
		checkError(t, err, ErrInvalidArgument)
	}
	configs, total, err := m.GetTaskConfigList(TaskConfigQuery{TaskName: "missing"})
	checkError(t, err, nil)
	if configs == nil || len(configs) != 0 || total != 0 {
		t.Fatal(configs, total)
	}
	tasks, total, err := m.GetBatchTaskList(BatchTaskQuery{TaskName: "missing", Page: 2, PageSize: math.MaxInt})
	checkError(t, err, nil)
	if tasks == nil || len(tasks) != 0 || total != 0 {
		t.Fatal(tasks, total)
	}
	if len(log.sql) != 0 {
		t.Fatal("非法参数或名称未命中时不应查询数据库", log.sql)
	}
}

func TestMySQLQueryBounds(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, nil)
	var input []TaskConfigInput
	for i := 1; i <= 11; i++ {
		c := taskInput(int64(i))
		c.Config.Enabled = false
		input = append(input, c)
		seedBatch(t, r, batchRow{BatchID: strconv.Itoa(i)}, taskRow{TaskID: int64(i)})
	}
	checkError(t, m.AddTaskConfig(input...), nil)
	for _, page := range []struct{ num, size, configID, batchID int }{
		{0, 10, 1, 11}, {1, 10, 1, 11}, {2, 1, 11, 1}, {3, 0, 0, 0},
	} {
		list, total, err := m.GetTaskConfigList(TaskConfigQuery{Page: page.num})
		checkError(t, err, nil)
		if list == nil || len(list) != page.size || total != 11 {
			t.Fatal(list, total)
		}
		batches, total, err := m.GetBatchList(BatchQuery{Page: page.num})
		checkError(t, err, nil)
		if batches == nil || len(batches) != page.size || total != 11 {
			t.Fatal(batches, total)
		}
		tasks, total, err := m.GetBatchTaskList(BatchTaskQuery{Page: page.num})
		checkError(t, err, nil)
		if tasks == nil || len(tasks) != page.size || total != 11 {
			t.Fatal(tasks, total)
		}
		// 配置按任务 ID 升序，批次与任务按记录主键降序。
		if page.size > 0 && (list[0].TaskID != int64(page.configID) ||
			batches[0].BatchID != strconv.Itoa(page.batchID) || tasks[0].TaskID != int64(page.batchID)) {
			t.Fatal(page, list[0], batches[0], tasks[0])
		}
	}
	for _, query := range []BatchTaskQuery{
		{Page: -1}, {PageSize: -1}, {Page: math.MaxInt, PageSize: 3},
		{StartedAtFrom: 20, StartedAtTo: 10}, {FinishedAtFrom: 20, FinishedAtTo: 10},
		{StartDate: "2025-02-29"}, {EndDate: "bad"}, {StartDate: "2026-01-02", EndDate: "2026-01-01"},
	} {
		_, _, err := m.GetBatchTaskList(query)
		checkError(t, err, ErrInvalidArgument)
	}
	_, _, err := m.GetBatchList(BatchQuery{StartTime: 2, EndTime: 1})
	checkError(t, err, ErrInvalidArgument)
	cause := errors.New("read failed")
	calls := 0
	checkError(t, r.db.Callback().Query().Before("gorm:query").Register("test:query", func(tx *gorm.DB) { calls++; tx.AddError(cause) }), nil)
	_, _, err = m.GetBatchList(BatchQuery{})
	checkError(t, err, ErrDatabase)
	checkError(t, err, cause)
	if calls != 1 {
		t.Fatal(calls)
	}
}
