package artaskmgr

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type discardLog struct{}

func (discardLog) Info(...any)  {}
func (discardLog) Error(...any) {}

// 多个实例共享统计对象，单次 Trace 取自 GORM 的实际 SQL 执行回调。
type scaleMetrics struct {
	logger.Interface
	mu                             sync.Mutex
	statements, queries, rollbacks int64
	lockWait                       time.Duration
	heapSampleMax                  uint64
}

func (m *scaleMetrics) Trace(_ context.Context, start time.Time, details func() (string, int64), _ error) {
	elapsed := time.Since(start)
	stmt, _ := details()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statements++
	switch {
	case strings.HasPrefix(stmt, "SELECT "+scheduleColumns):
		m.queries++
		if m.queries%100 == 0 {
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			if mem.HeapAlloc > m.heapSampleMax {
				m.heapSampleMax = mem.HeapAlloc
			}
		}
	case strings.HasPrefix(stmt, "LOCK TABLES"):
		m.lockWait += elapsed
	case stmt == "ROLLBACK":
		m.rollbacks++
	}
}

func explainQueries(t *testing.T, r repository, queries ...string) {
	t.Helper()
	var plan []struct {
		Type  string `gorm:"column:type"`
		Key   string `gorm:"column:key"`
		Extra string `gorm:"column:Extra"`
	}
	for _, query := range queries {
		checkError(t, r.db.Raw("EXPLAIN "+query).Scan(&plan).Error, nil)
		t.Logf("EXPLAIN %s: %+v", query, plan)
	}
}

func explainSchedule(t *testing.T, r repository) {
	t.Helper()
	explainQueries(t, r,
		"SELECT "+scheduleColumns+" FROM `"+r.tasks+"` WHERE status IN (0,1,3) ORDER BY "+scheduleOrder,
		"SELECT 1 FROM `"+r.tasks+"` WHERE status IN (0,1,3) AND task_id=1 AND task_date='2026-12-24' LIMIT 1")
}

func TestMySQLRebuildScale(t *testing.T) {
	if os.Getenv("ATM_TEST_SCALE") != "1" {
		t.Skip("设置 ATM_TEST_SCALE=1 执行规模观测")
	}
	r := testRepo(t)
	const size = 9900
	const distinct = 550
	tasks := make([]Task, distinct)
	inputs := make([]TaskConfigInput, distinct)
	for i := range tasks {
		id := int64(i + 1)
		tasks[i] = Task{ID: id, Name: fmt.Sprint(id), Handler: func(string) error { return nil }}
		inputs[i] = taskInput(id)
	}
	m := testManager(t, r, 3, tasks)
	checkError(t, m.AddTaskConfig(inputs...), nil)
	input := CreateBatchInput{InstanceIDs: []int{1, 2}}
	for _, task := range tasks {
		input.Tasks = append(input.Tasks, CreateTaskInput{task.ID, "2026-12-01", "2026-12-18"})
	}
	id, err := m.CreateBatch(input)
	checkError(t, err, nil)
	checkError(t, r.db.Table(r.batches).Where("batch_id = ?", id).Updates(map[string]any{"status": BatchStatusRunning, "started_at": 1}).Error, nil)
	stats := &scaleMetrics{Interface: logger.Discard}
	m.repo.db = m.repo.db.Session(&gorm.Session{NewDB: true, Logger: stats})
	start := time.Now()
	next, err := m.RebuildBatch(RebuildBatchInput{BatchID: id})
	elapsed := time.Since(start)
	checkError(t, err, nil)
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(rows) != size*2 {
		t.Fatal(len(rows))
	}
	for i, row := range rows[:size] {
		if row.Status != TaskStatusClosed || row.BatchID != id {
			t.Fatal(row)
		}
		dst := rows[i+size]
		row.Status, row.BatchID, row.ID = TaskStatusWaiting, next, dst.ID
		if dst != row {
			t.Fatal(i, row, dst)
		}
	}
	t.Logf("重建 %d 条，任务 ID 数 %d，SQL=%d，锁等待=%s，耗时=%s", size, distinct, stats.statements, stats.lockWait, elapsed)
	table := "`" + r.tasks + "`"
	condition := " WHERE batch_id='" + next + "'"
	explainQueries(t, r,
		"SELECT 1 FROM "+table+condition+" AND status=1 LIMIT 1",
		"SELECT COUNT(*) FROM "+table+condition+" AND status IN (0,3,4)",
		"SELECT id,task_id,task_date,priority,sort,executable_at,instance_ids FROM "+table+condition+" AND status IN (0,3,4) AND id>0 ORDER BY id ASC LIMIT 500",
		"SELECT MAX(finished_at) FROM "+table+condition+" AND finished_at <> 0")
}

// 规模观测独立启用，不把机器相关耗时设为业务断言。
func TestMySQLRepresentativeScale(t *testing.T) {
	if os.Getenv("ATM_TEST_SCALE") != "1" {
		t.Skip("设置 ATM_TEST_SCALE=1 执行规模观测")
	}
	for _, size := range []int{1000, 3000, 9900} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			runScale(t, size)
		})
	}
}

func runScale(t *testing.T, size int) {
	r := testRepo(t)
	daily := size == 1000
	taskCount := 1
	if daily {
		taskCount = size
	}
	tasks := make([]Task, taskCount)
	inputs := make([]TaskConfigInput, taskCount)
	var mu sync.Mutex
	calls := make(map[taskKey]int, size)
	for i := range tasks {
		id := int64(i + 1)
		tasks[i] = Task{ID: id, Name: fmt.Sprintf("task-%d", id), Handler: func(day string) error {
			mu.Lock()
			calls[taskKey{id, day}]++
			mu.Unlock()
			return nil
		}}
		inputs[i] = taskInput(id)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	opts := []Option{fixedClock(now), WithLogger(discardLog{})}
	admin := testManager(t, r, 3, tasks, opts...)
	checkError(t, admin.AddTaskConfig(inputs...), nil)
	createStats := &scaleMetrics{Interface: logger.Discard}
	admin.repo.db = admin.repo.db.Session(&gorm.Session{NewDB: true, Logger: createStats})
	start := time.Now()
	if daily {
		_, err := admin.CreateDailyBatch(now.Format(time.DateOnly))
		checkError(t, err, nil)
	} else {
		_, err := admin.CreateBatch(CreateBatchInput{InstanceIDs: []int{1, 2}, Tasks: []CreateTaskInput{
			{1, now.AddDate(0, 0, 1-size).Format(time.DateOnly), now.Format(time.DateOnly)},
		}})
		checkError(t, err, nil)
	}
	t.Logf("创建 %d 行: 用时=%s SQL=%d 表锁申请=%s", size, time.Since(start), createStats.statements, createStats.lockWait)
	explainSchedule(t, r)
	one := testManager(t, peerRepo(t, r), 1, tasks, opts...)
	two := testManager(t, peerRepo(t, r), 2, tasks, opts...)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start = time.Now()
	round := &scheduleRound{}
	checkError(t, one.readRound(round), nil)
	first := time.Since(start)
	runtime.ReadMemStats(&after)
	if len(round.rows) != size || len(round.blocking) != size {
		t.Fatal(len(round.rows), len(round.blocking))
	}
	t.Logf("首轮查询与建集合: SQL=1 用时=%s 分配=%.2f MiB", first, float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))
	stats := &scaleMetrics{Interface: logger.Discard}
	one.repo.db = one.repo.db.Session(&gorm.Session{NewDB: true, Logger: stats})
	two.repo.db = two.repo.db.Session(&gorm.Session{NewDB: true, Logger: stats})
	// 确保两边均拿到相同的首条候选。
	firstGate, secondGate := newGate(t), newGate(t)
	beforeFirstClaim(t, one.repo, firstGate.pause)
	beforeFirstClaim(t, two.repo, secondGate.pause)
	runtime.GC()
	runtime.ReadMemStats(&before)
	start = time.Now()
	a, b := runAsync(one), runAsync(two)
	awaitTest(t, firstGate.reached)
	awaitTest(t, secondGate.reached)
	firstGate.open()
	secondGate.open()
	checkError(t, <-a, nil)
	checkError(t, <-b, nil)
	duration := time.Since(start)
	runtime.ReadMemStats(&after)
	t.Logf("全部完成: 用时=%s SQL=%d 候选查询=%d 竞争回滚=%d 累计分配=%.2f MiB 堆采样最大值=%.2f MiB GC=%d",
		duration, stats.statements, stats.queries, stats.rollbacks,
		float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(stats.heapSampleMax)/(1<<20), after.NumGC-before.NumGC)

	batches := readRows[batchRow](t, r.db, r.batches, "id")
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	if len(rows) != size || len(calls) != size || len(batches) != 1 || batches[0].Status != BatchStatusFinished ||
		batches[0].SuccessCount != size || stats.queries != int64(size+2) || stats.rollbacks == 0 {
		t.Fatal(len(rows), len(calls), batches, stats.queries, stats.rollbacks)
	}
	owners := map[int]int{}
	for _, row := range rows {
		if row.Status != TaskStatusSuccess || calls[taskKey{row.TaskID, row.TaskDate}] != 1 || row.RunInstanceID < 1 || row.RunInstanceID > 2 {
			t.Fatal(row)
		}
		owners[row.RunInstanceID]++
	}
	t.Logf("按记录核对: 实例1=%d 实例2=%d 每个任务键执行一次", owners[1], owners[2])
	for _, db := range []*gorm.DB{admin.repo.db, one.repo.db, two.repo.db} {
		pool, err := db.DB()
		checkError(t, err, nil)
		if pool.Stats().InUse != 0 {
			t.Fatal(pool.Stats())
		}
	}
}
