package reliability

import "time"

// Retry 仅处理已经确认写前失败的临时错误。used 不包含首次尝试。
func Retry(temporary, started bool, used, limit int) (time.Duration, bool) {
	if started || !temporary || used >= limit {
		return 0, false
	}
	if used >= 4 {
		return 5 * time.Second, true
	}
	return 500 * time.Millisecond << used, true
}
