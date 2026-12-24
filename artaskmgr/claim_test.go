package artaskmgr

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func peerRepo(t *testing.T, r repository) repository {
	t.Helper()
	return newRepository(testDB(t), strings.TrimSuffix(r.tasks, "batch_task"))
}

func firstCandidate(t *testing.T, m *Manager) (taskRow, []taskKey) {
	t.Helper()
	round := &scheduleRound{}
	checkError(t, m.readRound(round), nil)
	for _, row := range round.rows {
		keys, ok, err := m.candidate(round, row, m.now().Unix())
		checkError(t, err, nil)
		if ok {
			return row, keys
		}
	}
	t.Fatal("missing candidate")
	return taskRow{}, nil
}

func mustClaim(t *testing.T, m *Manager) taskRow {
	t.Helper()
	row, keys := firstCandidate(t, m)
	claimed, result, err := m.claim(row, keys)
	checkError(t, err, nil)
	if result != claimAcquired || claimed.ID != row.ID || claimed.RunInstanceID != m.instanceID || claimed.Status != TaskStatusRunning {
		t.Fatal(claimed, result)
	}
	return claimed
}

func TestMySQLClaimDependencyRace(t *testing.T) {
	r := testRepo(t)
	tasks := taskDefinitions(1, 2, 3)
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	m := testManager(t, r, 1, tasks, fixedClock(now))
	checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0}, TaskDependency{3, 1}), taskInput(2), taskInput(3)), nil)
	checkError(t, m.Refresh(), nil)
	peer := testManager(t, peerRepo(t, r), 2, tasks, fixedClock(now))
	day := "2026-01-02"
	_, err := m.CreateBatch(manualInput([]int{1}, day, 1))
	checkError(t, err, nil)
	target, keys := firstCandidate(t, m)
	if !reflect.DeepEqual(keys, []taskKey{{2, "2026-01-02"}, {3, "2026-01-01"}}) {
		t.Fatal(keys)
	}
	_, err = peer.CreateBatch(manualInput([]int{2}, day, 2))
	checkError(t, err, nil)
	log := traceManager(m)
	_, result, err := m.claim(target, keys)
	checkError(t, err, nil)
	if result != claimBlocked {
		t.Fatal(result)
	}
	if len(log.sql) != 5 || !strings.Contains(log.sql[1], r.batches) || !strings.HasSuffix(log.sql[1], "FOR UPDATE") ||
		!strings.Contains(log.sql[2], r.tasks) || !strings.HasSuffix(log.sql[2], "FOR UPDATE") ||
		!strings.HasPrefix(log.sql[3], "SELECT 1 ") || !strings.Contains(log.sql[3], " OR ") || log.sql[4] != "ROLLBACK" {
		t.Fatal(log.sql)
	}
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if rows[0].Status != TaskStatusWaiting || rows[0].RunInstanceID != 0 {
		t.Fatal(rows)
	}
	checkError(t, r.db.Table(r.tasks).Where("id = ?", rows[1].ID).Update("status", TaskStatusSuccess).Error, nil)
	target, keys = firstCandidate(t, m)
	// 插入 (2,前一天) 和 (3,当天)，分别出现了相同 ID 和日期，但都不匹配精确键。
	_, err = peer.CreateBatch(CreateBatchInput{InstanceIDs: []int{2}, Tasks: []CreateTaskInput{{2, "2026-01-01", "2026-01-01"}, {3, day, day}}})
	checkError(t, err, nil)
	claimed, result, err := m.claim(target, keys)
	checkError(t, err, nil)
	if result != claimAcquired || claimed.StartedAt != now.Unix() || claimed.RunInstanceID != 1 {
		t.Fatal(result, claimed)
	}
	_, err = peer.CreateBatch(manualInput([]int{2}, day, 2))
	checkError(t, err, nil)
	if got := readRows[taskRow](t, r.db, r.tasks, "id"); got[0] != claimed {
		t.Fatal(got[0], claimed)
	}
	err = m.readRound(&scheduleRound{})
	checkError(t, err, ErrTaskStateConflict)
}

func TestMySQLClaimCompetition(t *testing.T) {
	r := testRepo(t)
	tasks := taskDefinitions(1, 2, 3, 4)
	m := testManager(t, r, 1, tasks, fixedClock(time.Unix(100, 0)))
	checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2), taskInput(3), taskInput(4)), nil)
	checkError(t, m.Refresh(), nil)
	peer := testManager(t, peerRepo(t, r), 2, tasks, fixedClock(time.Unix(200, 0)))
	rows := seedBatch(t, r, batchRow{BatchID: "batch"},
		taskRow{TaskID: 1}, taskRow{TaskID: 2}, taskRow{TaskID: 3, Status: TaskStatusClosed}, taskRow{TaskID: 4, Status: TaskStatusSuccess})
	log := traceManager(m)
	first := mustClaim(t, m)
	for _, stmt := range log.sql {
		if strings.HasPrefix(stmt, "SELECT 1 ") {
			t.Fatal("unexpected dependency read", stmt)
		}
	}
	for _, idx := range []int{0, 2, 3} {
		_, result, err := peer.claim(rows[idx], nil)
		checkError(t, err, nil)
		if result != claimLost {
			t.Fatal(result)
		}
	}
	second := mustClaim(t, peer)
	batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if first.ID == second.ID || second.StartedAt != 200 || batch.Status != BatchStatusRunning || batch.StartedAt != 100 {
		t.Fatal(batch, first, second)
	}
}

// 实例 1 已取时但尚未开始事务，实例 2 先启动同一批次并完成自己的任务。
func TestMySQLClaimStartOrder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		effect commitEffect
	}{
		{"normal", normalCommit},
		{"confirmed", loseCommitReply},
		{"rolled-back", rollbackAndLoseReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRepo(t)
			base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
			now := base
			clock := WithNowFunc(func() time.Time { return now })
			tasks := taskDefinitions(1, 2)
			var calls [2]int
			tasks[0].Handler = func(string) error { calls[0]++; return nil }
			tasks[1].Handler = func(string) error { calls[1]++; return nil }
			one := testManager(t, r, 1, tasks, clock)
			a, b := taskInput(1), taskInput(2)
			a.Config.InstanceIDs, b.Config.InstanceIDs = []int{1}, []int{2}
			checkError(t, one.AddTaskConfig(a, b), nil)
			checkError(t, one.Refresh(), nil)
			two := testManager(t, peerRepo(t, r), 2, tasks, clock)
			_, err := one.CreateBatch(manualInput([]int{1, 2}, base.Format(time.DateOnly), 1, 2))
			checkError(t, err, nil)

			gate := newGate(t)
			defer gate.open()
			beforeFirstClaim(t, r, gate.pause)
			commits := injectCommits(t, r.db, tc.effect)
			done := runAsync(one)
			awaitTest(t, gate.reached)
			now = base.Add(time.Minute)
			checkError(t, two.Run(), nil)
			start := now.Unix()
			now = base.Add(2 * time.Minute)
			gate.open()
			checkError(t, awaitTest(t, done), nil)

			// 提交确认沿用首次写入值，真实回滚后重新抢占才使用新的采样。
			wantStart, wantCommits := start, int32(2)
			if tc.effect == rollbackAndLoseReply {
				wantStart, wantCommits = now.Unix(), 3
			}
			batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
			rows := readRows[taskRow](t, r.db, r.tasks, "id")
			if batch.StartedAt != start || batch.FinishedAt != now.Unix() || batch.Status != BatchStatusFinished ||
				batch.SuccessCount != 2 || calls != [2]int{1, 1} || commits.Load() != wantCommits {
				t.Fatal(batch, calls, commits.Load())
			}
			if len(rows) != 2 || rows[0].StartedAt != wantStart || rows[0].FinishedAt != now.Unix() ||
				rows[1].StartedAt != start || rows[1].FinishedAt != start ||
				rows[0].RunInstanceID != 1 || rows[1].RunInstanceID != 2 {
				t.Fatal(rows)
			}
		})
	}
}

func TestMySQLClaimRollback(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	rows := seedBatch(t, r, batchRow{BatchID: "batch"}, taskRow{TaskID: 1})
	cause := errors.New("batch update failure")
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:batch", func(tx *gorm.DB) {
		if tx.Statement.Table == r.batches {
			tx.AddError(cause)
		}
	}), nil)
	_, _, err := m.claim(rows[0], nil)
	checkError(t, err, ErrDatabase)
	checkError(t, err, cause)
	if !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) {
		t.Fatal("partial claim")
	}
	rows[0].BatchID = "missing"
	_, _, err = m.claim(rows[0], nil)
	checkError(t, err, ErrDatabase)
	checkError(t, err, gorm.ErrRecordNotFound)
}

// 外部时钟通过同一个单连接池读取数据库，覆盖正常执行、重试与提交确认。
func TestMySQLClaimClock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		effects      []commitEffect
		start, calls int
	}{
		{"first", nil, 1, 1},
		{"rolled-back", []commitEffect{rollbackAndLoseReply}, 2, 2},
		{"committed", []commitEffect{loseCommitReply}, 1, 2},
		{"last-confirmation", []commitEffect{rollbackAndLoseReply, rollbackAndLoseReply, rollbackAndLoseReply, loseCommitReply}, 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRepo(t)
			pool, err := r.db.DB()
			checkError(t, err, nil)
			pool.SetMaxOpenConns(1)
			base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
			calls := 0
			clock := WithNowFunc(func() time.Time {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				var n int
				checkError(t, pool.QueryRowContext(ctx, "SELECT 1").Scan(&n), nil)
				calls++
				return base.Add(time.Duration(calls) * time.Second)
			})
			m := testManager(t, r, 1, taskDefinitions(1), clock)
			row := seedBatch(t, r, batchRow{BatchID: "test"}, taskRow{TaskID: 1})[0]
			injectCommits(t, r.db, tc.effects...)
			got, outcome, err := m.claim(row, nil)
			checkError(t, err, nil)
			batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
			if outcome != claimAcquired || calls != tc.calls || got.StartedAt != base.Unix()+int64(tc.start) ||
				batch.StartedAt != got.StartedAt || pool.Stats().InUse != 0 {
				t.Fatal(calls, got, batch, pool.Stats())
			}
		})
	}
}
