package artaskmgr

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

type testLog struct {
	mu       sync.Mutex
	info     []string
	failures []string
}

func (l *testLog) Info(args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.info = append(l.info, fmt.Sprint(args...))
}

func (l *testLog) Error(args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failures = append(l.failures, fmt.Sprint(args...))
}

type dailyRecorder struct{ date string }

func (r *dailyRecorder) daily(date string) error {
	r.date = date
	return nil
}

func checkError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want errors.Is(_, %v)", err, want)
	}
}

func TestRegistration(t *testing.T) {
	var first, second dailyRecorder
	tasks := []Task{
		{1, "closure", func(date string) error { return first.daily(date) }},
		{2, "method", second.daily},
	}
	registered, err := register(tasks)
	checkError(t, err, nil)
	_, err = register(append(tasks, tasks[0]))
	checkError(t, err, ErrDuplicateTaskID)
	tasks[0] = Task{}
	for _, task := range registered {
		checkError(t, task.Handler("2024-02-29"), nil)
	}
	if first.date != "2024-02-29" || first.date != second.date {
		t.Fatal(first, second)
	}
	for _, invalid := range []Task{{0, "name", first.daily}, {1, "  ", first.daily}, {1, "name", nil}} {
		_, err := register([]Task{invalid})
		checkError(t, err, ErrInvalidTask)
	}
}

func TestOptions(t *testing.T) {
	options, err := parseOptions(300, nil)
	checkError(t, err, nil)
	if options.prefix != "atm_" || options.autoMigrate || options.now().Location() != time.Local {
		t.Fatal(options)
	}
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 12, 24, 1, 15, 0, 0, loc)
	clock := WithNowFunc(func() time.Time { return now })
	for _, opts := range [][]Option{{WithLocation(time.UTC), clock}, {clock, WithLocation(time.UTC)}} {
		o, err := parseOptions(1, opts)
		checkError(t, err, nil)
		if o.now() != now {
			t.Fatal(o.now())
		}
	}
	_, err = parseOptions(0, nil)
	checkError(t, err, ErrInvalidArgument)
	var logPtr *testLog
	for _, opt := range []Option{nil, WithNowFunc(nil), WithLocation(nil), WithLogger(nil), WithLogger(logPtr), WithTablePrefix(""), WithTablePrefix("db.a"), WithTablePrefix("x`"), WithTablePrefix(strings.Repeat("a", 54))} {
		_, err := parseOptions(1, []Option{opt})
		checkError(t, err, ErrInvalidArgument)
	}
	capture := &testLog{}
	o, err := parseOptions(1, []Option{WithLogger(capture), WithLocation(loc), WithTablePrefix("abc_"), WithAutoMigrate(true)})
	checkError(t, err, nil)
	o.logger.Info("name=", 42)
	o.logger.Error("err")
	if o.now().Location() != loc || o.prefix != "abc_" || !o.autoMigrate || capture.info[0] != "name=42" || capture.failures[0] != "err" {
		t.Fatal(o, capture)
	}
	var b bytes.Buffer
	original := log.Writer()
	log.SetOutput(&b)
	defer log.SetOutput(original)
	options.logger.Info("started")
	options.logger.Error("failed")
	if !strings.Contains(b.String(), "[INFO] started") || !strings.Contains(b.String(), "[ERROR] failed") {
		t.Fatal(b.String())
	}
}

func TestErrorChain(t *testing.T) {
	cause := errors.New("disconnected")
	err := databaseError("test", cause)
	checkError(t, err, ErrDatabase)
	checkError(t, err, cause)
	timeout := fmt.Errorf("lock: %w", ErrTableLockTimeout)
	checkError(t, timeout, ErrDatabase)
	checkError(t, timeout, ErrTableLockTimeout)
}
