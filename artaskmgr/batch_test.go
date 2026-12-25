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

func fixedClock(now time.Time) Option {
	return WithNowFunc(func() time.Time { return now })
}

func manualInput(ids []int, date string, tasks ...int64) CreateBatchInput {
	input := CreateBatchInput{InstanceIDs: ids}
	for _, id := range tasks {
		input.Tasks = append(input.Tasks, CreateTaskInput{TaskID: id, StartDate: date, EndDate: date})
	}
	return input
}

func TestMySQLBatchCreate(t *testing.T) {
	r := testRepo(t)
	now := time.Date(2026, 10, 1, 2, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	m := testManager(t, r, 88, taskDefinitions(1, 2, 3, 4), fixedClock(now))
	date := "2026-09-30"
	none, err := m.CreateDailyBatch(date)
	checkError(t, err, nil)
	if none == nil || len(none) != 0 {
		t.Fatal(none)
	}
	a, b, c, d := taskInput(1), taskInput(2), taskInput(3), taskInput(4)
	a.Config.GroupID = 1
	a.Config.Sort = 4
	a.Config.StartMinute = 75
	b.Config.InstanceIDs = []int{9}
	c.Config.AutoCreate = false
	d.Config.Enabled = false
	checkError(t, m.AddTaskConfig(a, b, c, d), nil)
	ids, err := m.CreateDailyBatch(date)
	checkError(t, err, nil)
	if len(ids) != 2 || ids[0] == ids[1] || len(m.snapshot.configs) != 0 {
		t.Fatal(ids, m.snapshot)
	}
	input := manualInput([]int{2, 3}, date, 1, 3)
	input.Tasks[1].EndDate = "2026-10-02"
	input.CreatorID = 8
	input.CreatorName = "手动"
	id, err := m.CreateBatch(input)
	checkError(t, err, nil)
	if id == "" {
		t.Fatal("empty batch ID")
	}
	batches := readRows[batchRow](t, r.db, r.batches, "id")
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(batches) != 3 || len(rows) != 6 {
		t.Fatal(batches, rows)
	}
	for i, batch := range batches[:2] {
		if batch.BatchID != ids[i] || batch.TaskCount != 1 || batch.Priority != 1 || batch.Mode != 2 || batch.CreatedAt != now.Unix() || rows[i].BatchID != ids[i] {
			t.Fatal(batch, rows[i])
		}
	}
	if rows[0].InstanceIDs != "9" || rows[1].InstanceIDs != "1,2" || rows[1].Sort != 4 || rows[1].ExecutableAt != now.AddDate(0, 0, -1).Add(-45*time.Minute).Unix() {
		t.Fatal(rows)
	}
	if batches[2].BatchID != id || batches[2].CreatorID != 8 || batches[2].TaskCount != 4 || batches[2].Priority != 3 || batches[2].Mode != 1 {
		t.Fatal(batches[2])
	}
	for _, row := range rows[2:] {
		if row.BatchID != id || row.InstanceIDs != "2,3" || row.Priority != 3 || row.RunInstanceID != 0 || row.Status != TaskStatusWaiting {
			t.Fatal(row)
		}
	}
	bad := append(input.Tasks, CreateTaskInput{2, date, date})
	_, err = m.CreateBatch(CreateBatchInput{InstanceIDs: []int{2, 3}, Tasks: bad})
	checkError(t, err, ErrNoMatchingInstance)
	_, err = m.CreateBatch(manualInput([]int{2}, date, 1, 1))
	checkError(t, err, ErrDuplicateBatchTask)
	if !reflect.DeepEqual(rows, readRows[taskRow](t, r.db, r.tasks, "id")) || countRows(t, r.db, r.batches) != 3 {
		t.Fatal("invalid request wrote data")
	}
	a.Config.Sort = 6
	a.Config.StartMinute = 0
	a.Config.InstanceIDs = []int{3}
	checkError(t, m.SaveTaskConfig(a), nil)
	again, err := m.CreateDailyBatch(date)
	checkError(t, err, nil)
	if len(again) != 2 || again[1] == ids[1] {
		t.Fatal(again)
	}
	all := readRows[taskRow](t, r.db, r.tasks, "id")
	if !reflect.DeepEqual(rows, all[:6]) || all[7].InstanceIDs != "3" || all[7].Sort != 6 || all[7].ExecutableAt == rows[1].ExecutableAt {
		t.Fatal(all)
	}
}

func TestMySQLBatchAtomicity(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		t.Run(fmt.Sprintf("daily=%t", automatic), func(t *testing.T) {
			r := testRepo(t)
			m := testManager(t, r, 1, taskDefinitions(1, 2))
			b := taskInput(2)
			b.Config.GroupID = 42
			checkError(t, m.AddTaskConfig(taskInput(1), b), nil)
			calls := 0
			cause := errors.New("task insert rejected")
			checkError(t, r.db.Callback().Create().Before("gorm:create").Register("test:insert", func(tx *gorm.DB) {
				if tx.Statement.Table == r.tasks {
					calls++
					if calls == 2 {
						tx.AddError(cause)
					}
				}
			}), nil)
			var err error
			if automatic {
				_, err = m.CreateDailyBatch("2026-01-01")
			} else {
				input := manualInput([]int{1}, "2026-01-01", 1)
				input.Tasks[0].EndDate = "2026-12-31"
				_, err = m.CreateBatch(input)
			}
			checkError(t, err, ErrDatabase)
			checkError(t, err, cause)
			if calls != 2 || countRows(t, r.db, r.tasks) != 0 || countRows(t, r.db, r.batches) != 0 {
				t.Fatal("partial batch", calls)
			}
		})
	}
}

func TestMySQLCreateLockDeadline(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2))
	b := taskInput(2)
	b.Config.GroupID = 2
	checkError(t, m.AddTaskConfig(taskInput(1), b), nil)
	batchLock := testDB(t).Begin()
	defer batchLock.Rollback()
	taskLock := testDB(t).Begin()
	defer taskLock.Rollback()
	checkError(t, batchLock.Exec("SELECT id FROM `"+r.batches+"` WHERE id=1 FOR UPDATE").Error, nil)
	checkError(t, taskLock.Exec("SELECT id FROM `"+r.tasks+"` WHERE id=1 FOR UPDATE").Error, nil)
	lockAttempts := make(chan struct{}, 4)
	checkError(t, r.db.Callback().Raw().Before("gorm:raw").Register("test:lock_attempt", func(db *gorm.DB) {
		if strings.HasPrefix(db.Statement.SQL.String(), "LOCK TABLES") {
			lockAttempts <- struct{}{}
		}
	}), nil)
	done := make(chan error, 1)
	go func() {
		_, err := m.CreateDailyBatch("2024-01-01")
		done <- err
	}()
	awaitTest(t, lockAttempts)
	start := time.Now()
	time.Sleep(2 * time.Second)
	checkError(t, batchLock.Rollback().Error, nil)
	err := awaitTest(t, done)
	elapsed := time.Since(start)
	checkError(t, err, ErrTableLockTimeout)
	checkError(t, err, ErrDatabase)
	checkError(t, taskLock.Rollback().Error, nil)
	t.Logf("分阶段等待两个表锁，总耗时 %s", elapsed)
	if len(lockAttempts) != 0 || elapsed < 9*time.Second || elapsed > 11500*time.Millisecond ||
		countRows(t, r.db, r.batches) != 0 || countRows(t, r.db, r.tasks) != 0 {
		t.Fatal("超时重试或部分写入", elapsed)
	}
	ids, err := m.CreateDailyBatch("2024-01-01")
	checkError(t, err, nil)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
}

func TestMySQLConfirmPlans(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, nil)
	n := 0
	plans, err := dailyPlans(planningSnapshot(t), "2026-01-01", time.Now(), func() string { n++; return fmt.Sprint(n) })
	checkError(t, err, nil)
	ids := []string{"1", "2"}
	verify := func(want bool, wantErr error) {
		t.Helper()
		err := r.write(r.batchLock(), func(tx *gorm.DB) error {
			got, err := r.confirmPlans(tx, plans, ids)
			if got != want {
				return fmt.Errorf("confirmed=%v want %v, err=%v", got, want, err)
			}
			return err
		})
		checkError(t, err, wantErr)
	}
	verify(false, nil)
	_, err = m.createPlans(plans[:1])
	checkError(t, err, nil)
	verify(false, ErrDatabase)
	_, err = m.createPlans(plans[1:])
	checkError(t, err, nil)
	verify(true, nil)
	checkError(t, r.db.Table(r.batches).Where("batch_id = ?", "1").Updates(map[string]any{"success_count": 1, "status": 1, "started_at": 500}).Error, nil)
	checkError(t, r.db.Table(r.tasks).Where("batch_id = ?", "1").Updates(map[string]any{"status": 2, "run_instance_id": 1, "finished_at": 600}).Error, nil)
	verify(true, nil)
	plans[0].batch.Name += "changed"
	verify(false, ErrDatabase)
	plans[0].batch.Name = "自动批次_1"
	checkError(t, r.db.Table(r.tasks).Where("batch_id = ?", "2").Update("sort", 65).Error, nil)
	verify(false, ErrDatabase)
	checkError(t, r.db.Exec("DELETE FROM `"+r.tasks+"` WHERE batch_id = ?", "2").Error, nil)
	verify(false, ErrDatabase)
	// 只有孤立任务时也不能认定整个创建都没提交。
	checkError(t, r.db.Exec("DELETE FROM `"+r.batches+"`").Error, nil)
	verify(false, ErrDatabase)
}

// 自动建批的两个组共用同一提交。故障只落在确认阶段，包含末页和复查重入。
func TestMySQLConfirmPlanPages(t *testing.T) {
	for _, phase := range []string{"progress", "last-mismatch", "duplicate", "second-page-retry", "count-failure"} {
		phase := phase
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			r := testRepo(t)
			const size = 1001
			defs := make([]int64, size)
			inputs := make([]TaskConfigInput, size)
			for i := range defs {
				defs[i] = int64(i + 1)
				inputs[i] = taskInput(defs[i])
				inputs[i].Config.GroupID = int64(i / 503)
			}
			log := &retryLog{}
			m := testManager(t, r, 1, taskDefinitions(defs...), WithLogger(log))
			checkError(t, m.AddTaskConfig(inputs...), nil)
			peer := peerRepo(t, r)
			retries := 0
			var expected []string
			log.retry = func() {
				retries++
				if retries > 1 {
					return
				}
				for _, b := range readRows[batchRow](t, peer.db, r.batches, "id") {
					expected = append(expected, b.BatchID)
				}
				last := peer.db.Table(r.tasks).Where("task_id = ?", size)
				switch phase {
				case "progress":
					checkError(t, last.Updates(map[string]any{"status": TaskStatusRunning, "started_at": 100, "run_instance_id": 2}).Error, nil)
				case "last-mismatch":
					checkError(t, last.Update("sort", 200).Error, nil)
				case "duplicate":
					// 总数不变，末页重复上一页已有键，同时缺少原末条。
					checkError(t, last.Update("task_id", size-1).Error, nil)
				}
			}
			commits := injectCommits(t, r.db, loseCommitReply)
			var pages []int64
			counts := 0
			stop := errors.New("统计中断")
			checkError(t, r.db.Callback().Query().After("gorm:query").Register("test:confirmation_pages", func(q *gorm.DB) {
				if q.Statement.Table != r.tasks || commits.Load() == 0 || q.Error != nil {
					return
				}
				sql := strings.ToUpper(q.Statement.SQL.String())
				if strings.Contains(sql, "COUNT(") {
					counts++
					if phase == "count-failure" {
						q.AddError(stop)
					}
					return
				}
				if counts != retries || !strings.Contains(sql, "ORDER BY") || !strings.Contains(sql, "LIMIT") {
					t.Error("确认任务未先统计并有序分页", sql)
				}
				pages = append(pages, q.RowsAffected)
				if phase == "second-page-retry" && len(pages) == 2 {
					q.AddError(io.ErrUnexpectedEOF)
				}
			}), nil)
			ids, err := m.CreateDailyBatch("2026-01-01")
			want := []int64{500, 500, 1}
			switch phase {
			case "count-failure":
				checkError(t, err, stop)
				want = nil
			case "second-page-retry":
				want = []int64{500, 500, 500, 500, 1}
			}
			if phase == "last-mismatch" || phase == "duplicate" || phase == "count-failure" {
				checkError(t, err, ErrDatabase)
				if len(ids) != 0 {
					t.Fatal(ids)
				}
			} else {
				checkError(t, err, nil)
				if !reflect.DeepEqual(ids, expected) {
					t.Fatal(ids, expected)
				}
			}
			if len(expected) != 2 || !reflect.DeepEqual(pages, want) || counts != retries || commits.Load() != 1 ||
				countRows(t, peer.db, r.batches) != 2 || countRows(t, peer.db, r.tasks) != size {
				t.Fatal(expected, pages, counts, retries, commits.Load())
			}
		})
	}
}
