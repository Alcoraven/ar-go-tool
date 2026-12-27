package longconn

import (
	"errors"
	"time"
)

var errHeartbeatFailed = errors.New("longconn: heartbeat failed")

func (s *session) heartbeat() {
	defer s.workers.Done()
	ticker := time.NewTicker(s.cfg.heartbeatInterval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			result := s.send(s.ctx, request{cmd: cmdPing, id: newID(), ackTimeout: s.cfg.heartbeatACKTimeout})
			if result.err == nil {
				failures = 0
				continue
			}
			failures++
			if failures >= s.cfg.heartbeatFailureThreshold {
				s.stop(errors.Join(errHeartbeatFailed, result.err))
				return
			}
		}
	}
}
