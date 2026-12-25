package artaskmgr

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestMySQLCreateCommitRecovery(t *testing.T) {
	for _, effect := range []commitEffect{loseCommitReply, rollbackAndLoseReply} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			r := testRepo(t)
			calls := 0
			m := testManager(t, r, 1, taskDefinitions(1, 2), WithNowFunc(func() time.Time { calls++; return time.Unix(int64(100+calls), 0) }))
			b := taskInput(2)
			b.Config.GroupID = 2
			checkError(t, m.AddTaskConfig(taskInput(1), b), nil)
			commits := injectCommits(t, r.db, effect)
			var attempted []batchRow
			checkError(t, r.db.Callback().Create().Before("gorm:create").Register("test:plan", func(db *gorm.DB) {
				if db.Statement.Table == r.batches {
					attempted = append(attempted, *db.Statement.Dest.(*batchRow))
				}
			}), nil)
			ids, err := m.CreateDailyBatch("2024-03-01")
			checkError(t, err, nil)
			if len(ids) != 2 || calls != 1 {
				t.Fatal(ids, calls)
			}
			if effect == loseCommitReply && (len(attempted) != 2 || commits.Load() != 1) {
				t.Fatal(attempted, commits.Load())
			}
			if effect == rollbackAndLoseReply && (len(attempted) != 4 || commits.Load() != 2 || !reflect.DeepEqual(attempted[:2], attempted[2:])) {
				t.Fatal(attempted, commits.Load())
			}
			batches := readRows[batchRow](t, r.db, r.batches, "id")
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if len(batches) != 2 || len(rows) != 2 {
				t.Fatal(batches, rows)
			}
			for i, id := range ids {
				if id != attempted[i].BatchID || id != batches[i].BatchID || rows[i].BatchID != id || rows[i].TaskID != int64(i+1) || batches[i].CreatedAt != 101 {
					t.Fatal(id, attempted, batches, rows)
				}
			}
			t.Logf("模拟=%d，提交请求=%d，组插入次数=%d，时钟采样=%d，最终批次=%d", effect, commits.Load(), len(attempted), calls, len(batches))
		})
	}
}

func TestMySQLRunCommitRecovery(t *testing.T) {
	cases := []struct {
		name        string
		effects     []commitEffect
		wantCommits int32
		fail        bool
	}{
		{"claim-committed", []commitEffect{loseCommitReply}, 2, false},
		{"claim-rolled-back", []commitEffect{rollbackAndLoseReply}, 3, false},
		{"result-committed", []commitEffect{normalCommit, loseCommitReply}, 2, false},
		{"result-rolled-back", []commitEffect{normalCommit, rollbackAndLoseReply}, 3, false},
		{"last-claim-committed", []commitEffect{rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply}, 5, false},
		{"last-result-committed", []commitEffect{normalCommit, rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply}, 5, false},
		{"interrupt-committed", []commitEffect{normalCommit, loseCommitReply}, 2, true},
		{"interrupt-rolled-back", []commitEffect{normalCommit, rollbackAndLoseReply}, 3, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testRepo(t)
			capture := &testLog{}
			cause := errors.New("failed once")
			calls := 0
			tasks := taskDefinitions(1, 2)
			tasks[0].Handler = func(string) error {
				calls++
				if tc.fail {
					return cause
				}
				return nil
			}
			m := testManager(t, r, 1, tasks, WithLogger(capture), fixedClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)))
			checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
			checkError(t, m.Refresh(), nil)
			input := manualInput([]int{1}, "2024-01-01", 1)
			if tc.fail {
				input = manualInput([]int{1}, "2024-01-01", 1, 2)
			}
			_, err := m.CreateBatch(input)
			checkError(t, err, nil)
			commits := injectCommits(t, r.db, tc.effects...)
			err = m.Run()
			if tc.fail {
				checkError(t, err, cause)
				checkError(t, err, ErrTaskExecute)
			} else {
				checkError(t, err, nil)
			}
			retries := 1
			if tc.wantCommits == 5 {
				retries = 3
			}
			if calls != 1 || commits.Load() != tc.wantCommits || strings.Count(strings.Join(capture.info, "\n"), "次重试") != retries {
				t.Fatal(calls, commits.Load(), capture.info)
			}
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
			wantStatus := BatchStatusFinished
			if tc.fail {
				wantStatus = BatchStatusFailed
			}
			if rows[0].RunInstanceID != 1 || rows[0].FinishedAt == 0 || batch.Status != wantStatus || batch.FinishedAt != rows[0].FinishedAt {
				t.Fatal(rows, batch)
			}
			if tc.fail {
				if batch.SuccessCount != 0 || rows[0].Status != TaskStatusFailed || rows[1].Status != TaskStatusClosed || !strings.Contains(rows[0].Detail, cause.Error()) {
					t.Fatal(rows, batch)
				}
			} else if batch.SuccessCount != 1 || rows[0].Status != TaskStatusSuccess {
				t.Fatal(rows, batch)
			}
			checkError(t, m.Run(), nil)
			if calls != 1 {
				t.Fatal(calls)
			}
			t.Logf("提交请求=%d，记录=%d，业务调用=%d，成功数=%d", commits.Load(), rows[0].ID, calls, batch.SuccessCount)
		})
	}
}

func TestMySQLLastCommitCheck(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	commits := injectCommits(t, r.db, rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply)
	id, err := m.CreateBatch(manualInput([]int{1}, "2024-01-01", 1))
	checkError(t, err, nil)
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if commits.Load() != 4 || len(rows) != 1 || rows[0].BatchID != id {
		t.Fatal(commits.Load(), rows, id)
	}
	// 模拟一次已提交的抢占，任务和所属批次都已启动。
	checkError(t, r.db.Table(r.batches).Where("batch_id = ?", id).
		Updates(map[string]any{"status": BatchStatusRunning, "started_at": 18}).Error, nil)
	checkError(t, r.db.Table(r.tasks).Where("id = ?", rows[0].ID).
		Updates(map[string]any{"status": TaskStatusRunning, "run_instance_id": 1, "started_at": 18}).Error, nil)
	peer := peerRepo(t, r)
	resets := injectCommits(t, peer.db, rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply)
	testManager(t, peer, 1, taskDefinitions(1))
	after := readRows[taskRow](t, r.db, r.tasks, "id")
	if resets.Load() != 4 || !reflect.DeepEqual(rows, after) {
		t.Fatal(resets.Load(), after)
	}
}

func TestMySQLConfigUnknownCommit(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	commits := injectCommits(t, r.db, loseCommitReply)
	changed := taskInput(1)
	changed.Config.Sort = 17
	err := m.SaveTaskConfig(changed)
	checkError(t, err, ErrDatabase)
	checkError(t, err, io.ErrUnexpectedEOF)
	actual := readRows[configRow](t, r.db, r.configs, "task_id")
	if commits.Load() != 1 || actual[0].Sort != 17 {
		t.Fatal(commits.Load(), actual)
	}
}

// 即使异常类型对关键写入可重试，普通读取仍应立即返回并释放实例锁。
func TestMySQLReadFailure(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	checkError(t, m.Refresh(), nil)
	snapshot := m.snapshot
	reads := 0
	failing := true
	reject := func(tx *gorm.DB) {
		if failing {
			reads++
			tx.AddError(io.ErrUnexpectedEOF)
		}
	}
	checkError(t, r.db.Callback().Query().Before("gorm:query").Register("test:read", reject), nil)
	checkError(t, r.db.Callback().Row().Before("gorm:row").Register("test:rows", reject), nil)
	for i, run := range []func() error{
		m.Refresh, m.Run,
		func() error { _, err := m.CreateDailyBatch("2026-01-01"); return err },
		func() error { _, err := m.CreateBatch(manualInput([]int{1}, "2026-01-01", 1)); return err },
		func() error { _, err := m.GetTaskDependencies(1, false); return err },
		func() error { _, err := m.GetTaskDependents(1, true); return err },
		func() error { _, _, err := m.GetTaskConfigList(TaskConfigQuery{}); return err },
	} {
		err := run()
		checkError(t, err, ErrDatabase)
		checkError(t, err, io.ErrUnexpectedEOF)
		if reads != i+1 || m.snapshot != snapshot {
			t.Fatal(i, reads)
		}
	}
	failing = false
	checkError(t, m.Refresh(), nil)
	if m.snapshot == snapshot || countRows(t, r.db, r.batches) != 0 {
		t.Fatal("读取错误后未能刷新，或错误建批")
	}
}

// 最后一次核对只读。分别验证建批、抢占、成功结算连续四次未提交的落库边界。
func TestMySQLNoCommitAfterRetries(t *testing.T) {
	for _, phase := range []string{"create", "claim", "result"} {
		t.Run(phase, func(t *testing.T) {
			r := testRepo(t)
			calls := 0
			tasks := []Task{{ID: 1, Name: "计算", Handler: func(string) error { calls++; return nil }}}
			m := testManager(t, r, 1, tasks, fixedClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)))
			checkError(t, m.AddTaskConfig(taskInput(1)), nil)
			checkError(t, m.Refresh(), nil)
			input := manualInput([]int{1}, "2026-01-01", 1)
			if phase != "create" {
				_, err := m.CreateBatch(input)
				checkError(t, err, nil)
			}
			effects := []commitEffect{rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply}
			if phase == "result" {
				effects = append([]commitEffect{normalCommit}, effects...)
			}
			commits := injectCommits(t, r.db, effects...)
			var err error
			if phase == "create" {
				var id string
				id, err = m.CreateBatch(input)
				if id != "" {
					t.Fatal(id)
				}
			} else {
				err = m.Run()
			}
			checkError(t, err, ErrDatabase)
			checkError(t, err, io.ErrUnexpectedEOF)
			checkError(t, err, errNotCommitted)
			if int(commits.Load()) != len(effects) {
				t.Fatal(commits.Load())
			}
			batches := readRows[batchRow](t, r.db, r.batches, "id")
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if phase == "create" {
				if len(batches) != 0 || len(rows) != 0 {
					t.Fatal(batches, rows)
				}
				return
			}
			if len(batches) != 1 || len(rows) != 1 || batches[0].SuccessCount != 0 || rows[0].FinishedAt != 0 {
				t.Fatal(batches, rows)
			}
			if phase == "claim" {
				if calls != 0 || batches[0].Status != BatchStatusWaiting || rows[0].Status != TaskStatusWaiting || rows[0].RunInstanceID != 0 {
					t.Fatal(calls, batches, rows)
				}
				return
			}
			checkError(t, m.Run(), ErrTaskStateConflict)
			if calls != 1 || batches[0].Status != BatchStatusRunning || rows[0].Status != TaskStatusRunning || rows[0].RunInstanceID != 1 {
				t.Fatal(calls, batches, rows)
			}
		})
	}
}

func TestMySQLExhaustedResultAndRestart(t *testing.T) {
	r := testRepo(t)
	capture := &testLog{}
	var calls []int64
	cause := errors.New("业务失败且未落库")
	tasks := taskDefinitions(1, 2, 3, 4)
	for i := range tasks {
		id := tasks[i].ID
		tasks[i].Handler = func(string) error {
			calls = append(calls, id)
			if id == 2 && len(calls) == 1 {
				return cause
			}
			return nil
		}
	}
	clock := fixedClock(time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC))
	m := testManager(t, r, 1, tasks, clock, WithLogger(capture))
	a := taskInput(2)
	b := taskInput(4)
	b.Config.InstanceIDs = []int{3}
	checkError(t, m.AddTaskConfig(taskInput(1), a, taskInput(3), b), nil)
	checkError(t, m.Refresh(), nil)
	peer := testManager(t, peerRepo(t, r), 2, tasks, clock)
	blocker := testManager(t, peerRepo(t, r), 3, tasks, clock)
	day := "2026-01-01"
	_, err := m.CreateBatch(manualInput([]int{1, 2}, day, 2, 3))
	checkError(t, err, nil)
	commits := injectCommits(t, r.db, normalCommit, rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply)
	err = m.Run()
	checkError(t, err, ErrDatabase)
	checkError(t, err, io.ErrUnexpectedEOF)
	if !strings.Contains(err.Error(), cause.Error()) || commits.Load() != 5 || !reflect.DeepEqual(calls, []int64{2}) ||
		strings.Count(strings.Join(capture.info, "\n"), "次重试") != 3 {
		t.Fatal(err, calls, commits.Load(), capture.info)
	}
	abandoned := readRows[taskRow](t, r.db, r.tasks, "id")
	if abandoned[0].Status != TaskStatusRunning || abandoned[0].RunInstanceID != 1 || abandoned[0].Detail != "" ||
		abandoned[1].Status != TaskStatusWaiting {
		t.Fatal(abandoned)
	}

	// 新增的 C 优先级更高，排序在遗留的 A 之前。连续调用均不得先执行 C。
	c := manualInput([]int{1}, day, 1)
	c.Priority = 1
	_, err = peer.CreateBatch(c)
	checkError(t, err, nil)
	before := readRows[taskRow](t, r.db, r.tasks, "id")
	log := traceManager(m)
	checkError(t, m.Run(), ErrTaskStateConflict)
	checkError(t, m.Run(), ErrTaskStateConflict)
	if len(log.sql) != 2 || len(calls) != 1 || !reflect.DeepEqual(before, readRows[taskRow](t, r.db, r.tasks, "id")) {
		t.Fatal(log.sql, calls)
	}
	checkError(t, peer.Run(), nil)
	if !reflect.DeepEqual(calls, []int64{2, 3}) {
		t.Fatal(calls)
	}
	a.Dependencies = []TaskDependency{{4, 0}}
	checkError(t, peer.SaveTaskConfig(a), nil)
	checkError(t, peer.Refresh(), nil)
	_, err = peer.CreateBatch(manualInput([]int{3}, day, 4))
	checkError(t, err, nil)
	seedBatch(t, r, batchRow{BatchID: "untouched", Status: BatchStatusRunning},
		taskRow{TaskID: 5, Status: TaskStatusRunning, RunInstanceID: 8, StartedAt: 4},
		taskRow{TaskID: 6, Status: TaskStatusFailed, RunInstanceID: 1, Detail: "old"},
		taskRow{TaskID: 7, Status: TaskStatusClosed})
	before = readRows[taskRow](t, r.db, r.tasks, "id")
	restarted := testManager(t, peerRepo(t, r), 1, tasks, clock)
	restored := readRows[taskRow](t, r.db, r.tasks, "id")
	if restored[0].Status != TaskStatusWaiting || restored[0].StartedAt != 0 || restored[0].RunInstanceID != 0 ||
		!reflect.DeepEqual(before[1:], restored[1:]) {
		t.Fatal(restored)
	}
	checkError(t, restarted.Run(), nil)
	checkError(t, peer.Run(), nil)
	if !reflect.DeepEqual(calls, []int64{2, 3, 1}) {
		t.Fatal(calls)
	}
	checkError(t, blocker.Run(), nil)
	checkError(t, peer.Run(), nil)
	got := readRows[taskRow](t, r.db, r.tasks, "id")
	if !reflect.DeepEqual(calls, []int64{2, 3, 1, 4, 2}) || got[0].ID != abandoned[0].ID || got[0].Status != TaskStatusSuccess ||
		got[0].RunInstanceID != 2 || !reflect.DeepEqual(before[4:], got[4:]) {
		t.Fatal(got, calls)
	}
	t.Logf("抢占提交 1 次，结算回滚 4 次，冲突 2 次，重启后原记录 %d 由实例 %d 接手，调用轨迹 %v", got[0].ID, got[0].RunInstanceID, calls)
}
