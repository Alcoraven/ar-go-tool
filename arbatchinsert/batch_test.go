package arbatchinsert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// 使用 GORM 的默认写入逻辑，模拟 MySQL 的标识符、占位符和参数上限。
type testDialector struct {
	gorm.Dialector
}

func (testDialector) Name() string { return "mysql" }

func (testDialector) Initialize(db *gorm.DB) error {
	callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{})
	return nil
}

func (testDialector) BindVarTo(w clause.Writer, _ *gorm.Statement, _ interface{}) {
	w.WriteByte('?')
}

func (testDialector) QuoteTo(w clause.Writer, name string) {
	w.WriteString("`" + strings.ReplaceAll(name, "`", "``") + "`")
}

func (testDialector) Explain(query string, _ ...interface{}) string {
	return query
}

type testPool struct {
	gorm.ConnPool
	exec func(context.Context, string, ...interface{}) (sql.Result, error)
}

func (p testPool) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	return p.exec(ctx, query, args...)
}

func newTestWriter(t *testing.T, config Config, exec func(context.Context, string, ...interface{}) (sql.Result, error)) *Inserter {
	t.Helper()
	db, err := gorm.Open(testDialector{}, &gorm.Config{
		ConnPool:               testPool{exec: exec},
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		CreateBatchSize:        1,
		Logger:                 logger.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := New(db, config)
	if err != nil {
		t.Fatal(err)
	}
	return writer
}

type insertedRows int64

func (r insertedRows) LastInsertId() (int64, error) { return 1, nil }
func (r insertedRows) RowsAffected() (int64, error) { return int64(r), nil }

func TestMergeAndFailures(t *testing.T) {
	defaults := map[string]interface{}{"count": 0, "flag": false}
	var calls atomic.Int32
	w := newTestWriter(t, Config{
		BatchSize: 2, FlushInterval: time.Hour,
		ZeroValues: map[string]map[string]interface{}{"logs": defaults},
	}, func(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
		calls.Add(1)
		if strings.Contains(query, "bad") {
			return nil, errors.New("duplicate key")
		}
		want := []interface{}{0, false, []byte("abc"), nil, true, nil}
		if query != "INSERT INTO `logs` (`count`,`flag`,`name`) VALUES (?,?,?),(?,?,?)" || !reflect.DeepEqual(args, want) {
			t.Errorf("unexpected insert %s %v", query, args)
		}
		return insertedRows(2), nil
	})
	defaults["count"] = 100
	b := w.NewBatch("files")
	data := []byte("abc")
	first := map[string]interface{}{"name": data}
	if err := b.Insert("logs", []map[string]interface{}{first}); err != nil {
		t.Fatal(err)
	}
	data[0] = 'd'
	first["flag"] = true
	second := map[string]interface{}{"count": nil, "flag": true}
	if err := b.Insert("logs", []map[string]interface{}{second}); err != nil {
		t.Fatal(err)
	}
	if err := b.Insert("bad", []map[string]interface{}{{"id": 1}, {"id": 1}, {"id": 2}}); err != nil {
		t.Fatal(err)
	}
	r := b.Finish()
	if !r.Done || r.BatchID != "files" || r.Counts != (Counts{Total: 5, Success: 2, Failed: 3}) || calls.Load() != 3 {
		t.Fatalf("report %+v, SQL calls %d", r, calls.Load())
	}
	if r.Tables["bad"].Failures["duplicate key"] != 3 || len(first) != 2 || len(second) != 2 {
		t.Fatalf("failed counts or caller-owned maps changed: %+v, %v, %v", r, first, second)
	}
	r.Tables["bad"].Failures["duplicate key"] = 99
	if b.Finish().Tables["bad"].Failures["duplicate key"] != 3 {
		t.Fatal("report aliases batch statistics")
	}
	if err := b.Insert("logs", nil); !errors.Is(err, ErrBatchClosed) {
		t.Fatalf("after Finish: %v", err)
	}
}

func TestSharedBackpressureAndCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	w := newTestWriter(t, Config{
		MaxPendingRows: 2, BatchSize: 10, FlushInterval: time.Hour,
	}, func(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
		started <- struct{}{}
		<-release
		return insertedRows(len(args)), nil
	})
	b := w.NewBatch("first")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan int, 1)
	go func() {
		n, err := b.InsertContext(ctx, "logs", []map[string]interface{}{{"id": 1}, {"id": 2}, {"id": 3}})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("insert returned %v", err)
		}
		result <- n
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("full buffer did not trigger early flush")
	}
	other := w.NewBatch("second")
	wait, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	n, err := other.InsertContext(wait, "events", []map[string]interface{}{{"id": 4}})
	if n != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("in-flight rows exceeded shared capacity: %d %v", n, err)
	}
	cancel()
	if n := <-result; n != 2 {
		t.Fatalf("accepted %d, want 2", n)
	}
	close(release)
	if r := b.Finish(); r.Success != 2 || r.Pending != 0 {
		t.Fatal(r)
	}
	if err := other.Insert("events", []map[string]interface{}{{"id": 4}}); err != nil {
		t.Fatal(err)
	}
	if r := other.Finish(); r.Total != 1 || r.Success != 1 {
		t.Fatal(r)
	}
}

func TestTimerAndReports(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	progress := make(chan Report, 1)
	var final atomic.Int32
	w := newTestWriter(t, Config{
		FlushInterval: 5 * time.Millisecond, ReportInterval: 5 * time.Millisecond,
		OnProgress: func(r Report) {
			if r.Done {
				final.Add(1)
				if r.Pending != 0 || r.Failed != 1 || r.Success != 1 {
					t.Errorf("invalid final report %+v", r)
				}
				return
			}
			if r.Total > 0 {
				select {
				case progress <- r:
				default:
				}
			}
		},
	}, func(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
		close(started)
		<-release
		return insertedRows(1), nil
	})
	b := w.NewBatch("timer")
	if err := b.Insert("events", []map[string]interface{}{{"id": 1}, {"id": 2}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("unfilled job never flushed")
	}
	select {
	case r := <-progress:
		if r.Pending != 2 || r.Tables["events"].Pending != 2 {
			t.Fatalf("unexpected progress %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing progress notification")
	}
	close(release)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.Finish()
		}()
	}
	wg.Wait()
	if final.Load() != 1 {
		t.Fatalf("received %d final notifications", final.Load())
	}
}

func TestConcurrentTables(t *testing.T) {
	const tables, producers, workers = 500, 12, 4
	var active atomic.Int32
	seen := make([]atomic.Int32, tables*producers)
	w := newTestWriter(t, Config{
		Workers: workers, BatchSize: 7, MaxPendingRows: 1000,
	}, func(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
		if active.Add(1) > workers || len(args) > 7 {
			t.Errorf("exceeded worker or batch limit")
		}
		defer active.Add(-1)
		for _, arg := range args {
			id := arg.(int)
			seen[id].Add(1)
			if !strings.Contains(query, fmt.Sprintf("`events_%d`", id%tables)) {
				t.Errorf("id %d sent to wrong table: %s", id, query)
			}
		}
		return insertedRows(len(args)), nil
	})
	b := w.NewBatch("concurrent")
	var wg sync.WaitGroup
	for producer := 0; producer < producers; producer++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			for i := 0; i < tables; i++ {
				err := b.Insert(fmt.Sprintf("events_%d", i), []map[string]interface{}{{"id": offset + i}})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}(producer * tables)
	}
	wg.Wait()
	r := b.Finish()
	if len(r.Tables) != tables || r.Success != tables*producers || r.Pending != 0 {
		t.Fatalf("totals %+v for %d tables", r.Counts, len(r.Tables))
	}
	for name, stats := range r.Tables {
		if stats.Total != producers || stats.Success != producers {
			t.Errorf("%s: %+v", name, stats)
		}
	}
	for i := range seen {
		if seen[i].Load() != 1 {
			t.Fatalf("id %d written %d times", i, seen[i].Load())
		}
	}
}

func TestWideTableSplit(t *testing.T) {
	var statements []int
	w := newTestWriter(t, Config{}, func(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
		statements = append(statements, len(args))
		if len(statements) == 1 {
			return nil, errors.New("bad row")
		}
		return insertedRows(1), nil
	})
	// 前 255 行字段相同。最后一行引入新列后，256 行的并集需要 65536 个参数。
	record := make(map[string]interface{}, 255)
	for i := 0; i < 255; i++ {
		record[fmt.Sprintf("field_%d", i)] = i
	}
	rows := make([]map[string]interface{}, 256)
	for i := 0; i < 255; i++ {
		rows[i] = record
	}
	rows[255] = map[string]interface{}{"extra": 1}
	b := w.NewBatch("wide")
	if err := b.Insert("wide", rows); err != nil {
		t.Fatal(err)
	}
	r := b.Finish()
	if !reflect.DeepEqual(statements, []int{255 * 255, 1}) || r.Success != 1 || r.Tables["wide"].Failures["bad row"] != 255 {
		t.Fatalf("statements %v, report %+v", statements, r)
	}
}

func TestFinishDrainsOversizedSubmission(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var first sync.Once
	w := newTestWriter(t, Config{
		Workers: 1, MaxPendingRows: 3, BatchSize: 2, FlushInterval: time.Hour,
	}, func(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
		first.Do(func() {
			close(started)
			<-release
		})
		return insertedRows(len(args)), nil
	})
	b := w.NewBatch("drain")
	rows := make([]map[string]interface{}, 17)
	for i := range rows {
		rows[i] = map[string]interface{}{"id": i}
	}
	inserted := make(chan error, 1)
	go func() { inserted <- b.Insert("events", rows) }()
	<-started
	finished := make(chan Report, 1)
	go func() { finished <- b.Finish() }()
	close(release)
	if err := <-inserted; err != nil {
		t.Fatal(err)
	}
	if r := <-finished; r.Success != 17 || r.Total != 17 || r.Pending != 0 {
		t.Fatal(r)
	}
}
