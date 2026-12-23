package arbatchinsert

import (
	"container/list"
	"context"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Inserter 在所有批次间共享待写入容量、合并定时器和并发限制。
// 空闲时无需常驻工作协程。各批次 Finish 后可直接复用或释放实例。
type Inserter struct {
	db     *gorm.DB
	config Config

	// 同一把锁保护调度状态和批次统计。复制数据、执行 SQL 和回调均在锁外完成。
	mu      sync.Mutex
	used    int
	space   chan struct{}
	active  int
	partial list.List
	ready   list.List
	timer   *time.Timer
}

type insertJob struct {
	batch *Batch
	table *tableState
	rows  []map[string]interface{}
}

// 先预留容量再复制。大于总容量的提交也能分段推进。
func (w *Inserter) reserve(ctx context.Context, remaining int) (int, error) {
	for {
		w.mu.Lock()
		if err := ctx.Err(); err != nil {
			w.mu.Unlock()
			return 0, err
		}
		available := w.config.MaxPendingRows - w.used
		if available > 0 {
			n := remaining
			if n > w.config.BatchSize {
				n = w.config.BatchSize
			}
			if n > available {
				n = available
			}
			w.used += n
			w.mu.Unlock()
			return n, nil
		}
		if w.space == nil {
			w.space = make(chan struct{})
		}
		space := w.space
		w.mu.Unlock()
		select {
		case <-space:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *Batch) enqueue(name string, rows []map[string]interface{}) {
	w := b.writer
	w.mu.Lock()
	defer w.mu.Unlock()
	table := b.tables[name]
	if table == nil {
		table = &tableState{name: name}
		b.tables[name] = table
	}
	table.stats.Total += int64(len(rows))

	if table.partial != nil {
		job := table.partial.Value.(*insertJob)
		n := w.config.BatchSize - len(job.rows)
		if n > len(rows) {
			n = len(rows)
		}
		job.rows = append(job.rows, rows[:n]...)
		if len(job.rows) == w.config.BatchSize {
			w.makeReady(table)
		}
		// 剩余记录单独持有切片，避免长时间引用已写完的数据。
		rows = append([]map[string]interface{}(nil), rows[n:]...)
	}
	if len(rows) > 0 {
		job := &insertJob{batch: b, table: table, rows: rows}
		b.writes.Add(1)
		if len(rows) == w.config.BatchSize {
			w.ready.PushBack(job)
		} else {
			table.partial = w.partial.PushBack(job)
		}
	}
	w.dispatch()
}

// makeReady 和 dispatch 均由持锁方调用。每个批次的每张表最多有一个未满的任务。
func (w *Inserter) makeReady(table *tableState) {
	w.ready.PushBack(w.partial.Remove(table.partial))
	table.partial = nil
}

func (w *Inserter) dispatch() {
	for w.active < w.config.Workers {
		if w.ready.Len() == 0 {
			// 大量表各自只有少量记录时，容量耗尽就提前提交最早的一组。
			if w.used < w.config.MaxPendingRows || w.partial.Len() == 0 {
				break
			}
			w.makeReady(w.partial.Front().Value.(*insertJob).table)
		}
		job := w.ready.Remove(w.ready.Front()).(*insertJob)
		w.active++
		go w.run(job)
	}
	if w.partial.Len() > 0 && w.timer == nil {
		w.timer = time.AfterFunc(w.config.FlushInterval, w.flush)
	}
	if w.partial.Len() == 0 && w.timer != nil && w.timer.Stop() {
		w.timer = nil
	}
}

func (w *Inserter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer = nil
	for w.partial.Len() > 0 {
		w.makeReady(w.partial.Front().Value.(*insertJob).table)
	}
	w.dispatch()
}

func (w *Inserter) run(job *insertJob) {
	for len(job.rows) > 0 {
		count := len(job.rows)
		if w.db.Dialector.Name() == "mysql" {
			count = mysqlBatchSize(job.rows)
		}
		result := w.create(job.table.name, job.rows[:count])
		// 拆分宽表后，及时解除对已写入行的引用，再归还对应的容量。
		if count < len(job.rows) {
			for i := 0; i < count; i++ {
				job.rows[i] = nil
			}
		}
		job.rows = job.rows[count:]

		w.mu.Lock()
		job.table.stats.record(int64(count), result.RowsAffected, result.Error)
		if len(job.rows) == 0 {
			w.active--
		}
		w.used -= count
		if w.space != nil {
			close(w.space)
			w.space = nil
		}
		w.dispatch()
		w.mu.Unlock()
	}
	job.batch.writes.Done()
}

func (w *Inserter) create(table string, rows []map[string]interface{}) *gorm.DB {
	db := w.db
	if w.config.WriteTimeout > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), w.config.WriteTimeout)
		defer cancel()
		db = db.Session(&gorm.Session{NewDB: true, Context: ctx})
	}
	// 显式指定本次写入大小，保证一次执行对应一组统计，避免受外层 CreateBatchSize 影响。
	return db.Table(table).CreateInBatches(rows, len(rows))
}

// MySQL 预处理语句最多支持 65535 个参数。GORM 对同一组 map 使用所有列的并集。
func mysqlBatchSize(rows []map[string]interface{}) int {
	const maxParams = 65535
	// 小批次即使各行字段完全不同也不会超限，省去构建列集合的开销。
	maxColumns := maxParams / len(rows)
	fields := 0
	for _, row := range rows {
		fields += len(row)
		if fields > maxColumns {
			break
		}
	}
	if fields <= maxColumns {
		return len(rows)
	}

	columns := make(map[string]struct{}, len(rows[0]))
	for index, row := range rows {
		for name := range row {
			columns[name] = struct{}{}
		}
		if index > 0 && len(columns) > maxParams/(index+1) {
			return index
		}
	}
	return len(rows)
}
