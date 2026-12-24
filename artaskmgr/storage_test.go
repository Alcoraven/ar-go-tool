package artaskmgr

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var testSequence atomic.Uint64

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("ATM_TEST_DSN")
	if dsn == "" {
		t.Skip("请用 ATM_TEST_DSN 指定隔离的 MySQL 测试库")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || !strings.HasPrefix(cfg.DBName, "atm_test_") {
		t.Fatal("ATM_TEST_DSN 必须指定独立的 atm_test_ 前缀测试库")
	}
	return dsn
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	return openTestDB(t, testDSN(t))
}

func openTestDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Discard})
	checkError(t, err, nil)
	pool, err := db.DB()
	checkError(t, err, nil)
	t.Cleanup(func() { checkError(t, pool.Close(), nil) })
	return db
}

func testPrefix() string {
	return fmt.Sprintf("p%d_%d_%d_", os.Getpid(), time.Now().UnixNano(), testSequence.Add(1))
}

func cleanTables(t *testing.T, r repository) {
	t.Helper()
	t.Cleanup(func() {
		for _, table := range []string{r.tasks, r.batches, r.configs} {
			if err := r.db.Exec("DROP TABLE IF EXISTS `" + table + "`").Error; err != nil {
				t.Error(err)
			}
		}
	})
}

func testRepo(t *testing.T) repository {
	t.Helper()
	r := newRepository(testDB(t), testPrefix())
	cleanTables(t, r)
	checkError(t, r.migrate(), nil)
	return r
}

func countRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	checkError(t, db.Table(table).Count(&n).Error, nil)
	return n
}

func readRows[T any](t *testing.T, db *gorm.DB, table, order string) []T {
	t.Helper()
	var rows []T
	checkError(t, db.Table(table).Order(order).Find(&rows).Error, nil)
	return rows
}

func schemaSignature(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var name, ddl string
	checkError(t, db.Raw("SHOW CREATE TABLE `"+table+"`").Row().Scan(&name, &ddl), nil)
	if name != table || !strings.Contains(ddl, "ENGINE=InnoDB") || !strings.Contains(ddl, "CHARSET=utf8mb4") {
		t.Fatal(ddl)
	}
	// MySQL 可按不同次序列出二级索引，按名称及索引内的实际顺序核对。
	var indexes []struct {
		KeyName   string `gorm:"column:Key_name"`
		NonUnique int    `gorm:"column:Non_unique"`
		Seq       int    `gorm:"column:Seq_in_index"`
		Column    string `gorm:"column:Column_name"`
	}
	checkError(t, db.Raw("SHOW INDEX FROM `"+table+"`").Scan(&indexes).Error, nil)
	if len(indexes) == 0 {
		t.Fatal("missing indexes", table)
	}
	signature := make([]string, 0, len(indexes))
	for _, idx := range indexes {
		if idx.KeyName == "" || idx.Column == "" {
			t.Fatal(idx)
		}
		signature = append(signature, fmt.Sprintf("%s:%d:%d:%s", idx.KeyName, idx.NonUnique, idx.Seq, idx.Column))
	}
	sort.Strings(signature)
	fields := strings.SplitN(ddl, "\n  PRIMARY KEY", 2)[0]
	return strings.Replace(fields, table, "TABLE", 1) + "\n" + strings.Join(signature, ",")
}

func TestMySQLSchema(t *testing.T) {
	db := testDB(t)
	defaults, err := parseOptions(1, nil)
	checkError(t, err, nil)
	manual := newRepository(db, defaults.prefix)
	automatic := newRepository(db, testPrefix())
	sql, err := os.ReadFile("schema.sql")
	checkError(t, err, nil)
	names := []string{manual.configs, manual.batches, manual.tasks}
	for _, table := range names {
		if db.Migrator().HasTable(table) {
			t.Fatalf("测试库已有 %s，请使用空测试库", table)
		}
	}
	for i, stmt := range strings.Split(strings.TrimSpace(string(sql)), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		checkError(t, db.Exec(stmt).Error, nil)
		name := names[i]
		t.Cleanup(func() { checkError(t, db.Exec("DROP TABLE `"+name+"`").Error, nil) })
	}
	cleanTables(t, automatic)
	for i := 0; i < 2; i++ {
		checkError(t, automatic.migrate(), nil)
		for idx, table := range []string{automatic.configs, automatic.batches, automatic.tasks} {
			want := schemaSignature(t, db, names[idx])
			got := schemaSignature(t, db, table)
			if got != want {
				t.Fatalf("第 %d 次迁移，%s\n%s\nwant\n%s", i+1, table, got, want)
			}
		}
	}
	for _, r := range []repository{manual, automatic} {
		cfg := configRow{TaskID: 1 << 40, Enabled: 1, AutoCreate: 0, InstanceIDs: "2,3", Dependencies: "12-1,12-0", Sort: 10}
		checkError(t, db.Table(r.configs).Create(&cfg).Error, nil)
		rows := readRows[configRow](t, db, r.configs, "task_id")
		if len(rows) != 1 || rows[0] != cfg || rows[0].TaskID != 1<<40 {
			t.Fatal(rows)
		}
		for _, id := range []string{"A", "B"} {
			batch := batchRow{BatchID: id, Name: "回算", Mode: BatchModeContinue, Priority: 1, TaskCount: 1}
			checkError(t, db.Table(r.batches).Create(&batch).Error, nil)
			row := taskRow{BatchID: id, TaskID: cfg.TaskID, TaskDate: "2024-02-29", Priority: 1, Sort: 10, ExecutableAt: 1 << 34, InstanceIDs: cfg.InstanceIDs}
			checkError(t, db.Table(r.tasks).Create(&row).Error, nil)
		}
		batches := readRows[batchRow](t, db, r.batches, "id")
		tasks := readRows[taskRow](t, db, r.tasks, "id")
		if len(batches) != 2 || batches[0].CreatedAt != 0 || len(tasks) != 2 || tasks[0].ID == tasks[1].ID {
			t.Fatal(batches, tasks)
		}
		task, err := tasks[0].task()
		checkError(t, err, nil)
		if task.Detail != "" || task.StartedAt != 0 || task.ExecutableAt != 1<<34 || task.TaskDate != "2024-02-29" || !reflect.DeepEqual(task.InstanceIDs, []int{2, 3}) {
			t.Fatal(task)
		}
	}
}

func TestCodec(t *testing.T) {
	for _, ids := range [][]int{nil, {0}, {-1}, {1, -4}} {
		if _, err := encodeInstanceIDs(ids); err == nil {
			t.Fatal(ids)
		}
	}
	for _, encoded := range []string{"", "0", "1,,2", "1,", "3.4", " a", "2147483648", "-2", "+2"} {
		if _, err := parseInstanceIDs(encoded); err == nil {
			t.Fatal(encoded)
		}
	}
	ids := []int{123, 1, math.MaxInt32}
	encoded, err := encodeInstanceIDs(ids)
	checkError(t, err, nil)
	got, err := parseInstanceIDs(encoded)
	checkError(t, err, nil)
	if !reflect.DeepEqual(ids, got) {
		t.Fatal(got)
	}
	deps := []TaskDependency{{math.MaxInt64, 0}, {1, 30}}
	s, err := encodeDependencies(deps)
	checkError(t, err, nil)
	parsed, err := parseDependencies(s)
	checkError(t, err, nil)
	if !reflect.DeepEqual(deps, parsed) {
		t.Fatal(parsed)
	}
	day, err := parseDate("2024-02-29")
	checkError(t, err, nil)
	if executableAt(day, 75, time.FixedZone("UTC+8", 8*3600)) != time.Date(2024, 2, 28, 17, 15, 0, 0, time.UTC).Unix() {
		t.Fatal(day)
	}
	for _, invalid := range []string{"2026-02-29", "2026-2-01", "2026-02-1", "", " 2026-01-01"} {
		_, err := parseDate(invalid)
		checkError(t, err, ErrInvalidArgument)
	}
}
