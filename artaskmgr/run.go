package artaskmgr

import (
	"fmt"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"
)

// Run 在实例空闲时逐条执行可抢占记录。忙时或无候选时返回 nil。
// 首次发生业务错误或 panic，结束本条结算后即返回错误。
func (m *Manager) Run() error {
	if !m.mu.TryLock() {
		return nil
	}
	defer m.mu.Unlock()

	round := &scheduleRound{}
rounds:
	for {
		if err := m.readRound(round); err != nil {
			return err
		}
		now := m.now().Unix()
		for _, row := range round.rows {
			keys, ok, err := m.candidate(round, row, now)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			claimed, outcome, err := m.claim(row, keys)
			if err != nil {
				return err
			}
			switch outcome {
			case claimLost:
				continue
			case claimBlocked:
				continue rounds
			case claimAcquired:
				if err := m.execute(claimed); err != nil {
					return err
				}
				continue rounds
			}
		}
		return nil
	}
}

// 仅在调用项目代码的边界捕获 panic。Go 1.20 的 panic(nil) 也会跳过正常返回。
func callHandler(handler TaskHandler, date string) (err error, stack []byte) {
	returned := false
	defer func() {
		if returned {
			return
		}
		value := recover()
		stack = debug.Stack()
		if cause, ok := value.(error); ok {
			err = fmt.Errorf("%w: %w", ErrTaskPanic, cause)
		} else {
			err = fmt.Errorf("%w: %v", ErrTaskPanic, value)
		}
	}()
	err = handler(date)
	returned = true
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrTaskExecute, err)
	}
	return err, nil
}

// MySQL TEXT 按字节限制容量，完整异常保留在返回值和日志中。
func failureDetail(message string) string {
	text := strings.ToValidUTF8(message, "�")
	if len(text) <= maxTextBytes {
		return text
	}
	const suffix = "…"
	end := maxTextBytes - len(suffix)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + suffix
}

func (m *Manager) execute(row taskRow) error {
	context := m.taskContext(row)
	m.logger.Info("任务开始，" + context)
	start := time.Now()
	businessErr, stack := callHandler(m.registered[row.TaskID].Handler, row.TaskDate)
	elapsed := time.Since(start)
	result := taskResult{status: TaskStatusSuccess, finishedAt: m.now().Unix()}
	if businessErr != nil {
		result.status = TaskStatusFailed
		result.detail = failureDetail(businessErr.Error())
		message := fmt.Sprintf("任务失败，%s，耗时=%s，异常=%v", context, elapsed, businessErr)
		if len(stack) > 0 {
			message += "\n" + string(stack)
		}
		m.logger.Error(message)
	}
	if err := m.settle(row, result); err != nil {
		if businessErr != nil {
			return fmt.Errorf("%w，业务异常=%v", err, businessErr)
		}
		return err
	}
	if businessErr != nil {
		return fmt.Errorf("%s: %w", context, businessErr)
	}
	m.logger.Info(fmt.Sprintf("任务成功，%s，耗时=%s", context, elapsed))
	return nil
}
