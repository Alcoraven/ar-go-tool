package arbatchinsert

import (
	"fmt"
	"strings"
	"time"
)

// Counts 统计已接收的记录，总数始终等于成功、失败和待写入的行数之和。
type Counts struct {
	Total   int64
	Success int64
	Failed  int64
	Pending int64
}

// TableStats 按原因累计失败行数。为限制内存，每表保留前 32 种原因，
// 每种最多 512 字节，其余归为“其他错误”。
type TableStats struct {
	Counts
	Failures map[string]int64
}

// Report 是批次累计快照，Done 表示已完成收尾。
type Report struct {
	BatchID string
	Done    bool
	Counts
	Tables map[string]TableStats
}

func (s *TableStats) record(total, affected int64, err error) {
	if err == nil && affected == total {
		s.Success += total
		return
	}
	var reason string
	if err != nil {
		reason = err.Error()
		affected = 0
	} else {
		reason = fmt.Sprintf("expected %d rows, affected %d", total, affected)
		if affected < 0 || affected > total {
			affected = 0
		}
	}
	s.Success += affected
	s.Failed += total - affected
	if s.Failures == nil {
		s.Failures = make(map[string]int64)
	}
	if len(reason) > 512 {
		reason = strings.ToValidUTF8(reason[:509], "") + "..."
	}
	if _, exists := s.Failures[reason]; !exists && len(s.Failures) >= 32 {
		reason = "其他错误"
	}
	s.Failures[reason] += total - affected
}

// Snapshot 返回独立快照，调用方可安全保留或修改。
func (b *Batch) Snapshot() Report {
	b.writer.mu.Lock()
	defer b.writer.mu.Unlock()
	report := Report{BatchID: b.id, Done: b.done, Tables: make(map[string]TableStats, len(b.tables))}
	for name, table := range b.tables {
		stats := table.stats
		stats.Pending = stats.Total - stats.Success - stats.Failed
		if stats.Failures != nil {
			stats.Failures = make(map[string]int64, len(table.stats.Failures))
			for reason, count := range table.stats.Failures {
				stats.Failures[reason] = count
			}
		}
		report.Tables[name] = stats
		report.Total += stats.Total
		report.Success += stats.Success
		report.Failed += stats.Failed
		report.Pending += stats.Pending
	}
	return report
}

func (b *Batch) notify() {
	defer close(b.reported)
	ticker := time.NewTicker(b.writer.config.ReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-b.stop:
		}
		report := b.Snapshot()
		b.writer.config.OnProgress(report)
		if report.Done {
			return
		}
	}
}
