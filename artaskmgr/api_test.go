package artaskmgr_test

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	atm "github.com/alcoraven/ar-go-tool/artaskmgr"
	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 从包外使用签名和导出类型，业务对象均由调用项目提供。
type applicationLog struct{ messages []string }

func (l *applicationLog) Info(args ...any)  { l.messages = append(l.messages, fmt.Sprint(args...)) }
func (l *applicationLog) Error(args ...any) { l.messages = append(l.messages, fmt.Sprint(args...)) }

type retention struct{ dates []string }

func (r *retention) RunDaily(date string) error {
	r.dates = append(r.dates, date)
	return nil
}

func applicationDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("ATM_TEST_DSN")
	if dsn == "" {
		t.Skip("需要独立的 ATM_TEST_DSN")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || !strings.HasPrefix(cfg.DBName, "atm_test_") {
		t.Fatal("需要独立的 atm_test_ 测试库")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Discard, PrepareStmt: true})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func applicationPrefix(t *testing.T, scheduleDB *gorm.DB) string {
	t.Helper()
	prefix := fmt.Sprintf("example_%d_", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, suffix := range []string{"batch_task", "batch", "task_config"} {
			if err := scheduleDB.Exec("DROP TABLE IF EXISTS `" + prefix + suffix + "`").Error; err != nil {
				t.Error(err)
			}
		}
	})
	return prefix
}

func TestPublicAPI(t *testing.T) {
	scheduleDB, db1, db2 := applicationDB(t), applicationDB(t), applicationDB(t)
	prefix := applicationPrefix(t, scheduleDB)
	var active []string
	callback := func(date string) { active = append(active, date) }
	zoneID := 42
	calculateActive := func(date string, source, destination *gorm.DB, zone int, notify func(string)) error {
		var first, second int
		if err := source.Raw("SELECT ?", zone).Row().Scan(&first); err != nil {
			return err
		}
		if err := destination.Raw("SELECT ?", first).Row().Scan(&second); err != nil {
			return err
		}
		if source == destination || second != 42 {
			return errors.New("业务依赖绑定错误")
		}
		notify(date)
		return nil
	}
	retentionJob := &retention{}
	tasks := []atm.Task{
		{ID: 1001, Name: "每日活跃", Handler: func(date string) error { return calculateActive(date, db1, db2, zoneID, callback) }},
		{ID: 1002, Name: "次日留存", Handler: retentionJob.RunDaily},
	}
	log := &applicationLog{}
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, loc)
	options := []atm.Option{
		atm.WithNowFunc(func() time.Time { return now }), atm.WithLocation(time.UTC),
		atm.WithAutoMigrate(true), atm.WithTablePrefix(prefix), atm.WithLogger(log),
	}
	mgr, err := atm.New(scheduleDB, 2, tasks, options...)
	if err != nil {
		t.Fatal(err)
	}
	a := atm.TaskConfigInput{Config: atm.TaskConfig{TaskID: 1001, GroupID: 1, Enabled: true, AutoCreate: true, StartMinute: 75, InstanceIDs: []int{1, 2}}}
	b := atm.TaskConfigInput{Config: atm.TaskConfig{TaskID: 1002, GroupID: 1, Enabled: true, AutoCreate: true, StartMinute: 90, InstanceIDs: []int{1, 2}},
		Dependencies: []atm.TaskDependency{{TaskID: 1001, DiffDay: 0}, {TaskID: 1001, DiffDay: 1}}}
	if err := mgr.AddTaskConfig(a, b); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Refresh(); err != nil {
		t.Fatal(err)
	}
	prev, err := mgr.GetTaskDependencies(1002, false)
	if err != nil || !reflect.DeepEqual(prev, []int64{1001}) {
		t.Fatal(prev, err)
	}
	next, err := mgr.GetTaskDependents(1001, false)
	if err != nil || !reflect.DeepEqual(next, []int64{1002}) {
		t.Fatal(next, err)
	}

	manual, err := mgr.CreateBatch(atm.CreateBatchInput{CreatorID: 7, CreatorName: "运营", InstanceIDs: []int{2, 3},
		Tasks: []atm.CreateTaskInput{
			{TaskID: 1001, StartDate: "2026-12-01", EndDate: "2026-12-03"},
			{TaskID: 1002, StartDate: "2026-12-03", EndDate: "2026-12-03"},
		}})
	if err != nil {
		t.Fatal(err)
	}
	configs, total, err := mgr.GetTaskConfigList(atm.TaskConfigQuery{TaskIDs: []int64{1002}})
	if err != nil || len(configs) != 1 || total != 1 {
		t.Fatal(configs, total, err)
	}
	input := atm.TaskConfigInput{Config: configs[0].TaskConfig, Dependencies: configs[0].Dependencies}
	input.Config.StartMinute = 120
	if err := mgr.SaveTaskConfig(input); err != nil {
		t.Fatal(err)
	}
	daily, err := mgr.CreateDailyBatch("2026-12-24")
	if err != nil || len(daily) != 1 {
		t.Fatal(daily, err)
	}
	batches, total, err := mgr.GetBatchList(atm.BatchQuery{BatchIDs: []string{manual}})
	if err != nil || total != 1 || len(batches) != 1 || batches[0].TaskCount != 4 || batches[0].Priority != 3 ||
		batches[0].Mode != atm.BatchModeInterrupt || batches[0].Status != atm.BatchStatusWaiting {
		t.Fatal(batches, total, err)
	}
	rows, total, err := mgr.GetBatchTaskList(atm.BatchTaskQuery{BatchIDs: []string{manual}, Statuses: []atm.TaskStatus{atm.TaskStatusWaiting}})
	if err != nil || total != 4 || len(rows) != 4 || !reflect.DeepEqual(rows[0].InstanceIDs, []int{2, 3}) ||
		rows[0].ExecutableAt != time.Date(2026, 12, 3, 1, 30, 0, 0, loc).Unix() {
		t.Fatal(rows, total, err)
	}
	if err := mgr.Run(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(active, []string{"2026-12-24", "2026-12-01", "2026-12-02", "2026-12-03"}) ||
		!reflect.DeepEqual(retentionJob.dates, []string{"2026-12-24", "2026-12-03"}) {
		t.Fatal(active, retentionJob.dates)
	}
	rows, total, err = mgr.GetBatchTaskList(atm.BatchTaskQuery{Statuses: []atm.TaskStatus{atm.TaskStatusSuccess}, RunInstanceIDs: []int{2}})
	if err != nil || total != 6 || len(rows) != 6 || rows[0].ExecutableAt != time.Date(2026, 12, 24, 2, 0, 0, 0, loc).Unix() ||
		rows[0].TaskName != "次日留存" || len(log.messages) != 13 {
		t.Fatal(rows, total, log.messages, err)
	}
	if err := mgr.AddTaskConfig(a); !errors.Is(err, atm.ErrTaskConfigExists) {
		t.Fatal(err)
	}
	if _, err := mgr.CreateBatch(atm.CreateBatchInput{}); !errors.Is(err, atm.ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestPublicBatchStatuses(t *testing.T) {
	if !reflect.DeepEqual([]atm.BatchStatus{atm.BatchStatusWaiting, atm.BatchStatusRunning,
		atm.BatchStatusFinished, atm.BatchStatusFailed, atm.BatchStatusClosing, atm.BatchStatusClosed}, []atm.BatchStatus{0, 1, 2, 3, 4, 5}) ||
		!reflect.DeepEqual([]atm.TaskStatus{atm.TaskStatusWaiting, atm.TaskStatusRunning, atm.TaskStatusSuccess,
			atm.TaskStatusFailed, atm.TaskStatusClosed}, []atm.TaskStatus{0, 1, 2, 3, 4}) {
		t.Fatal("批次或任务状态值变更")
	}
}

func TestPublicBatchFilters(t *testing.T) {
	db := applicationDB(t)
	prefix := applicationPrefix(t, db)
	m, err := atm.New(db, 1, []atm.Task{{ID: 1, Name: "示例", Handler: func(string) error { return nil }}},
		atm.WithAutoMigrate(true), atm.WithTablePrefix(prefix))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if err := db.Exec("INSERT INTO "+prefix+"batch (batch_id,name,priority,mode,status,task_count,created_at) VALUES (?,?,3,1,?,1,100)", fmt.Sprint(i), "test", i).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 6; i++ {
		batches, total, err := m.GetBatchList(atm.BatchQuery{Statuses: []atm.BatchStatus{atm.BatchStatus(i)}})
		if err != nil || total != 1 || len(batches) != 1 || batches[0].BatchID != fmt.Sprint(i) || int(batches[0].Status) != i {
			t.Fatal(i, batches, total, err)
		}
	}
	batches, total, err := m.GetBatchList(atm.BatchQuery{Statuses: []atm.BatchStatus{atm.BatchStatusFinished, atm.BatchStatusFailed}})
	if err != nil || total != 2 || len(batches) != 2 || batches[0].Status != atm.BatchStatusFailed || batches[1].Status != atm.BatchStatusFinished {
		t.Fatal(batches, total, err)
	}
	if err := db.Exec("INSERT INTO " + prefix + "batch_task (batch_id,task_id,task_date,priority,executable_at,instance_ids,run_instance_id,started_at,finished_at,status,detail) VALUES ('5',1,'2026-12-24',3,100,'1',1,101,102,4,'失败详情')").Error; err != nil {
		t.Fatal(err)
	}
	rows, total, err := m.GetBatchTaskList(atm.BatchTaskQuery{BatchIDs: []string{"5"}, Statuses: []atm.TaskStatus{atm.TaskStatusClosed}})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].Detail != "失败详情" || rows[0].StartedAt != 101 || rows[0].FinishedAt != 102 || rows[0].RunInstanceID != 1 {
		t.Fatal(rows, total, err)
	}
}

func TestPublicManagement(t *testing.T) {
	db := applicationDB(t)
	failure := errors.New("计算失败")
	var calls int
	tasks := []atm.Task{{ID: 1, Name: "示例", Handler: func(string) error {
		calls++
		if calls <= 2 {
			return failure
		}
		return nil
	}}}
	m, err := atm.New(db, 1, tasks, atm.WithAutoMigrate(true), atm.WithTablePrefix(applicationPrefix(t, db)), atm.WithLogger(&applicationLog{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.AddTaskConfig(atm.TaskConfigInput{Config: atm.TaskConfig{TaskID: 1, Enabled: true, InstanceIDs: []int{1}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		old, err := m.CreateBatch(atm.CreateBatchInput{InstanceIDs: []int{1}, Tasks: []atm.CreateTaskInput{{TaskID: 1, StartDate: "2024-01-01", EndDate: "2024-01-01"}}})
		if err != nil {
			t.Fatal(err)
		}
		if err = m.Run(); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		if i == 0 {
			if err = m.CloseBatch(old); err != nil {
				t.Fatal(err)
			}
		} else {
			id, err := m.RebuildBatch(atm.RebuildBatchInput{BatchID: old, Name: "重算", CreatorID: 7, CreatorName: "运营"})
			if err != nil || id == "" || id == old {
				t.Fatal(id, err)
			}
			if err = m.Run(); err != nil {
				t.Fatal(err)
			}
			b, n, err := m.GetBatchList(atm.BatchQuery{BatchIDs: []string{id}})
			if err != nil || n != 1 || len(b) != 1 || b[0].Status != atm.BatchStatusFinished || b[0].SuccessCount != 1 || calls != 3 {
				t.Fatal(b, n, calls, err)
			}
		}
		if err = m.CloseBatch(old); !errors.Is(err, atm.ErrBatchClosed) {
			t.Fatal(err)
		}
		items, n, err := m.GetBatchTaskList(atm.BatchTaskQuery{BatchIDs: []string{old}})
		if err != nil || n != 1 || len(items) != 1 || items[0].Status != atm.TaskStatusClosed || !strings.Contains(items[0].Detail, failure.Error()) {
			t.Fatal(items, n, err)
		}
	}
}

func TestPublicErrors(t *testing.T) {
	categories := []error{atm.ErrInvalidArgument, atm.ErrInvalidTask, atm.ErrDuplicateTaskID, atm.ErrTaskNotRegistered,
		atm.ErrInvalidTaskConfig, atm.ErrCircularDependency, atm.ErrDatabase, atm.ErrTaskExecute, atm.ErrTaskPanic,
		atm.ErrTaskStateConflict, atm.ErrTaskConfigExists, atm.ErrTaskConfigNotFound, atm.ErrTableLockTimeout,
		atm.ErrDuplicateBatchTask, atm.ErrNoMatchingInstance, atm.ErrBatchNotFound, atm.ErrBatchNotStarted,
		atm.ErrBatchFinished, atm.ErrBatchClosing, atm.ErrBatchClosed, atm.ErrBatchHasRunningTasks}
	seen := make(map[error]bool)
	for _, category := range categories {
		if category == nil || seen[category] || !errors.Is(fmt.Errorf("context: %w", category), category) {
			t.Fatal(category)
		}
		seen[category] = true
	}
	if len(seen) != 21 || !errors.Is(atm.ErrTableLockTimeout, atm.ErrDatabase) {
		t.Fatal(seen)
	}
	if _, err := atm.New(nil, 1, nil); !errors.Is(err, atm.ErrInvalidArgument) {
		t.Fatal(err)
	}
}
