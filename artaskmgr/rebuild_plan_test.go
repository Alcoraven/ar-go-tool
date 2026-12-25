package artaskmgr

import (
	"reflect"
	"strings"
	"testing"
)

func TestRebuildPlan(t *testing.T) {
	old := batchRow{BatchID: "old", Priority: 6, Mode: BatchModeContinue, TaskCount: 3, SuccessCount: 1}
	next := batchRow{BatchID: "new", Name: "重算", CreatorID: 77, CreatorName: "负责人", CreatedAt: 100}
	rows := []taskRow{
		{ID: 1, BatchID: "old", TaskID: 7, TaskDate: "2026-12-01", Priority: 6, Sort: 4, ExecutableAt: 50, InstanceIDs: "1,2", Status: TaskStatusFailed, StartedAt: 60, FinishedAt: 80, RunInstanceID: 1, Detail: "失败"},
		{ID: 3, BatchID: "old", TaskID: 7, TaskDate: "2026-12-03", Priority: 6, Sort: 9, ExecutableAt: 70, InstanceIDs: "3", Status: TaskStatusClosed},
	}
	registered, err := register(taskDefinitions(7))
	checkError(t, err, nil)
	c := configRow{TaskID: 7, Enabled: 1, InstanceIDs: "2,3", Sort: 89, StartMinute: 200}
	configs := map[int64]configRow{7: c}
	plan, err := rebuildPlan(old, next, rows, configs, registered)
	checkError(t, err, nil)
	want := next
	want.TaskCount, want.Mode, want.Priority = 2, BatchModeContinue, 6
	if plan.batch != want || !reflect.DeepEqual(plan.tasks, []taskRow{
		{BatchID: "new", TaskID: 7, TaskDate: "2026-12-01", Priority: 6, Sort: 4, ExecutableAt: 50, InstanceIDs: "1,2"},
		{BatchID: "new", TaskID: 7, TaskDate: "2026-12-03", Priority: 6, Sort: 9, ExecutableAt: 70, InstanceIDs: "3"},
	}) {
		t.Fatal(plan)
	}
	for _, tc := range []struct {
		enabled int8
		ids     string
		want    error
	}{
		{0, "2,3", ErrTaskConfigNotFound}, {2, "2,3", ErrInvalidTaskConfig}, {1, "a", ErrInvalidTaskConfig}, {1, "2", ErrNoMatchingInstance},
	} {
		c.Enabled, c.InstanceIDs = tc.enabled, tc.ids
		configs[7] = c
		got, err := rebuildPlan(old, next, rows, configs, registered)
		checkError(t, err, tc.want)
		if len(got.tasks) != 0 || !strings.Contains(err.Error(), "任务 ID=7") || tc.want == ErrNoMatchingInstance && !strings.Contains(err.Error(), "2026-12-03") {
			t.Fatal(got, err)
		}
	}
	_, err = rebuildPlan(old, next, rows, configs, nil)
	checkError(t, err, ErrTaskNotRegistered)
	_, err = rebuildPlan(old, next, rows, nil, registered)
	checkError(t, err, ErrTaskConfigNotFound)
}

func TestManagementInput(t *testing.T) {
	var m Manager
	for _, id := range []string{"", "  ", string([]byte{255}), strings.Repeat("字", 65)} {
		checkError(t, m.CloseBatch(id), ErrInvalidArgument)
		got, err := m.RebuildBatch(RebuildBatchInput{BatchID: id})
		checkError(t, err, ErrInvalidArgument)
		if got != "" {
			t.Fatal(got)
		}
	}
	checkError(t, validateBatchNames(strings.Repeat("字", 255), strings.Repeat("字", 100)), nil)
	for _, in := range []RebuildBatchInput{
		{BatchID: "old", Name: strings.Repeat("名", 256)}, {BatchID: "old", CreatorName: strings.Repeat("名", 101)},
		{BatchID: "old", Name: string([]byte{255})}, {BatchID: "old", CreatorName: string([]byte{255})},
	} {
		got, err := m.RebuildBatch(in)
		checkError(t, err, ErrInvalidArgument)
		if got != "" {
			t.Fatal(got)
		}
	}
}
