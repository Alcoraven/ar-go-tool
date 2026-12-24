package artaskmgr

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"
)

func taskInput(id int64, dependencies ...TaskDependency) TaskConfigInput {
	return TaskConfigInput{
		Config:       TaskConfig{TaskID: id, Enabled: true, AutoCreate: true, InstanceIDs: []int{1, 2}},
		Dependencies: dependencies,
	}
}

func TestMySQLConfigChanges(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2, 3, 4))
	checkError(t, m.AddTaskConfig(), ErrInvalidArgument)
	checkError(t, m.SaveTaskConfig(), ErrInvalidArgument)
	a := taskInput(1, TaskDependency{2, 0}, TaskDependency{3, 0}, TaskDependency{90, 1})
	a.Config.GroupID = 5
	a.Config.Sort = 8
	a.Config.StartMinute = 70
	b := taskInput(2)
	c := taskInput(3, TaskDependency{1, 0})
	c.Config.Enabled = false
	checkError(t, m.AddTaskConfig(a, b, c), nil)
	if len(m.snapshot.configs) != 0 {
		t.Fatal("unexpected implicit refresh")
	}
	checkError(t, m.Refresh(), nil)
	if len(m.snapshot.dependencies[1]) != 1 || len(m.snapshot.configs[1].Dependencies) != 3 {
		t.Fatal(m.snapshot)
	}
	old := m.snapshot
	initial := readRows[configRow](t, r.db, r.configs, "task_id")
	if initial[0].Dependencies != "2-0,3-0,90-1" || initial[1].Sort != 10 {
		t.Fatal(initial)
	}
	d := taskInput(4)
	checkError(t, m.AddTaskConfig(d, c), ErrTaskConfigExists)
	checkError(t, m.AddTaskConfig(d, d), ErrDuplicateTaskID)
	checkError(t, m.AddTaskConfig(taskInput(9)), ErrTaskNotRegistered)
	checkError(t, m.SaveTaskConfig(b, b), ErrDuplicateTaskID)
	checkError(t, m.SaveTaskConfig(taskInput(1), d), ErrTaskConfigNotFound)
	c.Config.Enabled = true
	checkError(t, m.SaveTaskConfig(c), ErrCircularDependency)
	checkError(t, m.SaveTaskConfig(taskInput(1, TaskDependency{2, 0}), taskInput(2, TaskDependency{1, 0})), ErrCircularDependency)
	if !reflect.DeepEqual(readRows[configRow](t, r.db, r.configs, "task_id"), initial) {
		t.Fatal("failed validation wrote configs")
	}
	// 先前 1 依赖 2，同一批中反向改为 2 依赖 1，校验只能使用合并后的关系。
	checkError(t, m.SaveTaskConfig(taskInput(2, TaskDependency{1, 0}), taskInput(1)), nil)
	clear := taskInput(2)
	clear.Config.Enabled = false
	clear.Config.AutoCreate = false
	clear.Config.InstanceIDs = []int{3}
	checkError(t, m.SaveTaskConfig(clear), nil)
	checkError(t, m.SaveTaskConfig(clear), nil)
	got := readRows[configRow](t, r.db, r.configs, "task_id")
	if got[0] != configRowWithoutDeps(1) || got[1] != (configRow{TaskID: 2, Sort: 10, InstanceIDs: "3"}) || got[2] != initial[2] {
		t.Fatal(got)
	}
	if m.snapshot != old || m.snapshot.configs[1].Config.StartMinute != 70 {
		t.Fatal(m.snapshot)
	}
}

func configRowWithoutDeps(id int64) configRow {
	row := configFixture(id, "")
	row.AutoCreate = 1
	return row
}

func TestMySQLConfigAtomicity(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2))
	checkError(t, m.AddTaskConfig(taskInput(1, TaskDependency{2, 0}), taskInput(2, TaskDependency{1, 0})), ErrCircularDependency)
	if countRows(t, r.db, r.configs) != 0 {
		t.Fatal("cycle inserted")
	}
	checkError(t, m.AddTaskConfig(taskInput(1), taskInput(2)), nil)
	before := readRows[configRow](t, r.db, r.configs, "task_id")
	updates := 0
	cause := errors.New("second update rejected")
	checkError(t, r.db.Callback().Update().Before("gorm:update").Register("test:second", func(tx *gorm.DB) {
		updates++
		if updates == 2 {
			tx.AddError(cause)
		}
	}), nil)
	a, b := taskInput(1), taskInput(2)
	a.Config.Sort = 100
	b.Config.Sort = 200
	err := m.SaveTaskConfig(a, b)
	checkError(t, err, cause)
	checkError(t, err, ErrDatabase)
	if updates != 2 || !reflect.DeepEqual(before, readRows[configRow](t, r.db, r.configs, "task_id")) {
		t.Fatal("partial update")
	}
}

func TestMySQLConfigConcurrentAdd(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1))
	start := make(chan struct{})
	result := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { <-start; result <- m.AddTaskConfig(taskInput(1)) }()
	}
	close(start)
	first, second := <-result, <-result
	if first != nil {
		first, second = second, first
	}
	checkError(t, first, nil)
	checkError(t, second, ErrTaskConfigExists)
	if countRows(t, r.db, r.configs) != 1 {
		t.Fatal("expected one row")
	}
}

func TestMySQLConfigLockTimeout(t *testing.T) {
	r := testRepo(t)
	m := testManager(t, r, 1, taskDefinitions(1, 2))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	tx := testDB(t).Begin()
	defer tx.Rollback()
	var id int64
	checkError(t, tx.Raw("SELECT task_id FROM `"+r.configs+"` WHERE task_id=1 FOR UPDATE").Row().Scan(&id), nil)
	first := taskInput(1)
	first.Config.Sort = 35
	start := time.Now()
	err := m.SaveTaskConfig(first)
	t.Logf("配置表等待 %v", time.Since(start))
	checkError(t, err, ErrTableLockTimeout)
	checkError(t, err, ErrDatabase)
	checkError(t, tx.Rollback().Error, nil)
	got := readRows[configRow](t, r.db, r.configs, "task_id")
	if len(got) != 1 || got[0].Sort != 10 {
		t.Fatal(got)
	}
	checkError(t, m.AddTaskConfig(taskInput(2)), nil)
}
