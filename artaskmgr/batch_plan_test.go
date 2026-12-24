package artaskmgr

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func planningSnapshot(t *testing.T) *snapshot {
	t.Helper()
	rows := []configRow{configFixture(1, ""), configFixture(2, "1-0"), configFixture(3, ""), configFixture(4, ""), configFixture(5, "")}
	for i := range rows {
		rows[i].AutoCreate = 1
	}
	rows[0].GroupID = 2
	rows[0].Sort = 50
	rows[0].StartMinute = 75
	rows[2].AutoCreate = 0
	rows[3].Enabled = 0
	rows[4].InstanceIDs = "42"
	s, err := buildSnapshot(rows, nil)
	checkError(t, err, nil)
	return s
}

func TestDailyPlans(t *testing.T) {
	s := planningSnapshot(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	count := 0
	next := func() string { count++; return fmt.Sprint(count) }
	plans, err := dailyPlans(s, "2026-01-01", now, next)
	checkError(t, err, nil)
	if count != 2 || len(plans) != 2 || plans[0].batch.TaskCount != 2 || plans[1].batch.TaskCount != 1 {
		t.Fatal(plans)
	}
	if plans[0].tasks[0].TaskID != 2 || plans[0].tasks[1].TaskID != 5 || plans[0].tasks[1].InstanceIDs != "42" {
		t.Fatal(plans)
	}
	task := plans[1].tasks[0]
	if task.Sort != 50 || task.TaskID != 1 || task.ExecutableAt != time.Date(2025, 12, 31, 17, 15, 0, 0, time.UTC).Unix() {
		t.Fatal(task)
	}
	for _, plan := range plans {
		b := plan.batch
		if b.Name != "自动批次_"+b.BatchID || b.Mode != BatchModeContinue || b.CreatorID != 0 || b.Priority != 1 || b.CreatedAt != now.Unix() {
			t.Fatal(b)
		}
		for _, task := range plan.tasks {
			if task.BatchID != b.BatchID || task.TaskDate != "2026-01-01" || task.Priority != 1 {
				t.Fatal(task)
			}
		}
	}
	empty, err := dailyPlans(&snapshot{}, "2026-01-01", now, next)
	checkError(t, err, nil)
	if empty == nil || len(empty) != 0 || count != 2 {
		t.Fatal(empty, count)
	}
	_, err = dailyPlans(&snapshot{}, "2026-02-29", now, next)
	checkError(t, err, ErrInvalidArgument)
}

func TestManualPlan(t *testing.T) {
	s := planningSnapshot(t)
	now := time.Date(2026, 6, 1, 1, 2, 3, 0, time.FixedZone("UTC-5", -5*3600))
	input := CreateBatchInput{CreatorID: 7, CreatorName: "运营", InstanceIDs: []int{2, 3}, Tasks: []CreateTaskInput{
		{1, "2024-02-28", "2024-03-01"}, {3, "2024-03-01", "2024-03-01"}, {1, "2024-03-03", "2024-03-03"},
	}}
	next := func() string { return "manual" }
	plan, err := manualPlan(s, input, now, next)
	checkError(t, err, nil)
	want := batchRow{BatchID: "manual", Name: "手动批次_manual", CreatorID: 7, CreatorName: "运营", Mode: BatchModeInterrupt, Priority: 3, TaskCount: 5, CreatedAt: now.Unix()}
	if plan.batch != want {
		t.Fatal(plan.batch)
	}
	if plan.tasks[0].ExecutableAt != time.Date(2024, 2, 28, 6, 15, 0, 0, time.UTC).Unix() {
		t.Fatal(plan.tasks[0])
	}
	var dates []string
	for _, task := range plan.tasks {
		if task.InstanceIDs != "2,3" || task.Priority != 3 {
			t.Fatal(task)
		}
		dates = append(dates, task.TaskDate)
	}
	if !reflect.DeepEqual(dates, []string{"2024-02-28", "2024-02-29", "2024-03-01", "2024-03-01", "2024-03-03"}) {
		t.Fatal(dates)
	}
	input.Mode = BatchModeContinue
	input.Priority = 7
	input.Name = "补算"
	plan, err = manualPlan(s, input, now, next)
	checkError(t, err, nil)
	if plan.batch.Priority != 7 || plan.tasks[0].Priority != 7 || plan.batch.Mode != BatchModeContinue || plan.batch.Name != "补算" {
		t.Fatal(plan.batch)
	}
	input.Tasks[2].StartDate = "2024-03-01"
	_, err = manualPlan(s, input, now, next)
	checkError(t, err, ErrDuplicateBatchTask)
	if !strings.Contains(err.Error(), "2024-03-01") || !strings.Contains(err.Error(), "ID=1") {
		t.Fatal(err)
	}
	input.Tasks[2].TaskID = 5
	_, err = manualPlan(s, input, now, next)
	checkError(t, err, ErrNoMatchingInstance)
	for _, part := range []string{"ID=5", "[42]", "[2 3]"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatal(err)
		}
	}
}

func TestManualInputValidation(t *testing.T) {
	s := planningSnapshot(t)
	next := func() string { return "x" }
	for _, change := range []func(*CreateBatchInput){
		func(i *CreateBatchInput) { i.InstanceIDs = nil },
		func(i *CreateBatchInput) { i.InstanceIDs = []int{0} },
		func(i *CreateBatchInput) { i.Tasks = nil },
		func(i *CreateBatchInput) { i.Priority = -1 },
		func(i *CreateBatchInput) { i.Mode = 3 },
		func(i *CreateBatchInput) { i.Tasks[0].EndDate = "" },
		func(i *CreateBatchInput) { i.Tasks[0].StartDate = "" },
		func(i *CreateBatchInput) { i.Tasks[0].EndDate = "2026-01-01" },
		func(i *CreateBatchInput) { i.Name = strings.Repeat("批", 256) },
		func(i *CreateBatchInput) { i.CreatorName = strings.Repeat("人", 101) },
	} {
		input := CreateBatchInput{InstanceIDs: []int{1}, Tasks: []CreateTaskInput{{1, "2026-01-02", "2026-01-02"}}}
		change(&input)
		_, err := manualPlan(s, input, time.Now(), next)
		checkError(t, err, ErrInvalidArgument)
	}
	for _, id := range []int64{4, 99} {
		_, err := manualPlan(s, CreateBatchInput{InstanceIDs: []int{1}, Tasks: []CreateTaskInput{{id, "2026-01-01", "2026-01-01"}}}, time.Now(), next)
		checkError(t, err, ErrTaskConfigNotFound)
	}
}
