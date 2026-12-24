package artaskmgr

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestMySQLBackfill(t *testing.T) {
	const date = "2026-12-01"
	for _, scenario := range []string{"through-day", "previous-day", "after-claim", "failure-persists"} {
		t.Run(scenario, func(t *testing.T) {
			r := testRepo(t)
			clock := fixedClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
			var aCalls, bCalls []string
			var peer *Manager
			createB := func(start, end string) error {
				_, err := peer.CreateBatch(CreateBatchInput{InstanceIDs: []int{2}, Tasks: []CreateTaskInput{{2, start, end}}})
				return err
			}
			tasks := taskDefinitions(1, 2)
			tasks[0].Handler = func(day string) error {
				aCalls = append(aCalls, day)
				if scenario == "after-claim" {
					return createB(day, day)
				}
				return nil
			}
			cause := errors.New("first backfill failed")
			tasks[1].Handler = func(day string) error {
				bCalls = append(bCalls, day)
				if scenario == "failure-persists" && len(bCalls) == 1 {
					return cause
				}
				return nil
			}
			m := testManager(t, r, 1, tasks, clock)
			a := taskInput(1, TaskDependency{2, 0})
			b := taskInput(2, TaskDependency{2, 1})
			a.Config.InstanceIDs = []int{1}
			b.Config.InstanceIDs = []int{2}
			checkError(t, m.AddTaskConfig(a, b), nil)
			checkError(t, m.Refresh(), nil)
			peer = testManager(t, peerRepo(t, r), 2, tasks, clock)
			original := seedBatch(t, r, batchRow{BatchID: "original", Status: BatchStatusFinished},
				taskRow{TaskID: 2, TaskDate: date, RunInstanceID: 2, Status: TaskStatusSuccess})
			input := manualInput([]int{1}, date, 1)
			input.Priority = 1
			_, err := m.CreateBatch(input)
			checkError(t, err, nil)

			switch scenario {
			case "through-day":
				checkError(t, createB("2026-01-01", date), nil)
				checkError(t, m.Run(), nil)
				if len(aCalls) != 0 {
					t.Fatal(aCalls)
				}
				checkError(t, peer.Run(), nil)
				if len(bCalls) != 335 {
					t.Fatal(len(bCalls))
				}
				start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				for i, day := range bCalls {
					want := start.AddDate(0, 0, i).Format(time.DateOnly)
					if day != want {
						t.Fatal(i, day, want)
					}
				}
			case "previous-day":
				checkError(t, createB("2026-01-01", "2026-11-30"), nil)
			case "failure-persists":
				checkError(t, createB(date, date), nil)
				checkError(t, peer.Run(), cause)
				checkError(t, createB(date, date), nil)
				checkError(t, peer.Run(), nil)
			}
			checkError(t, m.Run(), nil)
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if rows[0] != original[0] || rows[1].TaskID != 1 {
				t.Fatal(rows[:2])
			}
			if scenario == "failure-persists" {
				if len(aCalls) != 0 || !reflect.DeepEqual(bCalls, []string{date, date}) || rows[1].Status != TaskStatusWaiting ||
					rows[2].Status != TaskStatusFailed || rows[3].Status != TaskStatusSuccess {
					t.Fatal(rows, aCalls, bCalls)
				}
				batches := readRows[batchRow](t, r.db, r.batches, "id")
				if batches[2].Status != BatchStatusFinished {
					t.Fatal(batches)
				}
				return
			}
			if !reflect.DeepEqual(aCalls, []string{date}) || rows[1].Status != TaskStatusSuccess || rows[1].RunInstanceID != 1 {
				t.Fatal(aCalls, rows[1])
			}
			for i, row := range rows[2:] {
				if scenario == "through-day" {
					if row.Status != TaskStatusSuccess || row.RunInstanceID != 2 || row.TaskDate != bCalls[i] {
						t.Fatal(i, row)
					}
				} else if row.Status != TaskStatusWaiting || row.RunInstanceID != 0 {
					t.Fatal(i, row)
				}
			}
			if scenario == "after-claim" && (len(rows) != 3 || rows[2].TaskDate != date) {
				t.Fatal(rows)
			}
			if scenario == "previous-day" && (len(rows) != 336 || rows[len(rows)-1].TaskDate != "2026-11-30") {
				t.Fatal(len(rows))
			}
			t.Logf("A 调用 %d，B 调用 %d，含原成功记录共 %d 行", len(aCalls), len(bCalls), len(rows))
		})
	}
}
