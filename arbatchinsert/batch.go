package arbatchinsert

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
)

var (
	ErrBatchClosed   = errors.New("arbatchinsert: batch is closed")
	tableNamePattern = regexp.MustCompile(`^[\pL\pN_$-]+(\.[\pL\pN_$-]+)?$`)
)

// Batch 是一个输入批次。可以由多个 goroutine 同时向同一张表或不同表提交数据。
type Batch struct {
	writer *Inserter
	id     string
	tables map[string]*tableState
	closed bool
	done   bool

	producers sync.WaitGroup
	writes    sync.WaitGroup
	finish    sync.Once
	stop      chan struct{}
	reported  chan struct{}
}

type tableState struct {
	name    string
	stats   TableStats
	partial *list.Element
}

// NewBatch 创建独立的批次，id 仅用于标识进度。提交结束后调用 Finish。
func (w *Inserter) NewBatch(id string) *Batch {
	b := &Batch{writer: w, id: id, tables: make(map[string]*tableState)}
	if w.config.OnProgress != nil {
		b.stop = make(chan struct{})
		b.reported = make(chan struct{})
		go b.notify()
	}
	return b
}

// Insert 阻塞至全部记录被接收。实际写入结果通过 Snapshot、OnProgress 和 Finish 获取。
// 返回后可复用原切片、map 和 []byte 值，其他引用类型的值在写入完成前应视为只读。
func (b *Batch) Insert(tableName string, records []map[string]interface{}) error {
	_, err := b.InsertContext(context.Background(), tableName, records)
	return err
}

// InsertContext 允许取消等待，返回已接收的前缀长度。取消不影响已接收记录的写入。
func (b *Batch) InsertContext(ctx context.Context, tableName string, records []map[string]interface{}) (int, error) {
	if !tableNamePattern.MatchString(tableName) {
		return 0, fmt.Errorf("arbatchinsert: invalid table name %q", tableName)
	}
	w := b.writer
	w.mu.Lock()
	if b.closed {
		w.mu.Unlock()
		return 0, ErrBatchClosed
	}
	b.producers.Add(1)
	w.mu.Unlock()
	defer b.producers.Done()

	defaults := w.config.ZeroValues[tableName]
	if len(defaults) == 0 {
		for index, record := range records {
			if len(record) == 0 {
				return 0, fmt.Errorf("arbatchinsert: empty record at index %d", index)
			}
		}
	}

	accepted := 0
	for accepted < len(records) {
		n, err := w.reserve(ctx, len(records)-accepted)
		if err != nil {
			return accepted, err
		}
		rows := make([]map[string]interface{}, n)
		for index, record := range records[accepted : accepted+n] {
			rows[index] = copyRecord(record, defaults)
		}
		b.enqueue(tableName, rows)
		accepted += n
	}
	return accepted, nil
}

// Finish 停止接收新调用，等待已进入的提交、所有写入及最后一次通知结束。
// 支持并发和重复调用。返回的快照由调用方持有。
func (b *Batch) Finish() Report {
	b.finish.Do(func() {
		w := b.writer
		w.mu.Lock()
		b.closed = true
		w.mu.Unlock()
		b.producers.Wait()

		w.mu.Lock()
		for _, table := range b.tables {
			if table.partial != nil {
				w.makeReady(table)
			}
		}
		w.dispatch()
		w.mu.Unlock()
		b.writes.Wait()

		w.mu.Lock()
		b.done = true
		w.mu.Unlock()
		if b.stop != nil {
			close(b.stop)
			<-b.reported
		}
	})
	return b.Snapshot()
}
