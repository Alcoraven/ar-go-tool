package artaskmgr

import (
	"fmt"
	"log"
	"math"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// Option 设置 Manager 的初始化选项。
type Option func(*options) error

type options struct {
	location    *time.Location
	now         func() time.Time
	autoMigrate bool
	prefix      string
	logger      Logger
}

type defaultLogger struct{}

func (defaultLogger) Info(args ...any)  { log.Print("[INFO] ", fmt.Sprint(args...)) }
func (defaultLogger) Error(args ...any) { log.Print("[ERROR] ", fmt.Sprint(args...)) }

// WithLocation 指定业务时区，默认使用初始化时的本地时区。
func WithLocation(loc *time.Location) Option {
	return func(o *options) error {
		if loc == nil {
			return fmt.Errorf("%w，时区为 nil", ErrInvalidArgument)
		}
		o.location = loc
		return nil
	}
}

// WithNowFunc 使用函数提供的时间和时区，优先于 WithLocation。
func WithNowFunc(now func() time.Time) Option {
	return func(o *options) error {
		if now == nil {
			return fmt.Errorf("%w，取时函数为 nil", ErrInvalidArgument)
		}
		o.now = now
		return nil
	}
}

// WithAutoMigrate 显式开启或关闭初始化时的自动迁移，默认关闭。
func WithAutoMigrate(enabled bool) Option {
	return func(o *options) error {
		o.autoMigrate = enabled
		return nil
	}
}

// 表名最长 64 个字符，最长的固定后缀为 task_config。
var prefixPattern = regexp.MustCompile(`^[a-zA-Z0-9_]{1,53}$`)

// WithTablePrefix 设置同一调度域的表前缀，默认 atm_。
func WithTablePrefix(prefix string) Option {
	return func(o *options) error {
		if !prefixPattern.MatchString(prefix) {
			return fmt.Errorf("%w，表前缀 %q 必须为 1～53 位字母、数字或下划线", ErrInvalidArgument, prefix)
		}
		o.prefix = prefix
		return nil
	}
}

// WithLogger 设置日志对象，默认用标准库 log。
func WithLogger(logger Logger) Option {
	return func(o *options) error {
		value := reflect.ValueOf(logger)
		switch value.Kind() {
		case reflect.Invalid:
			return fmt.Errorf("%w，日志对象为 nil", ErrInvalidArgument)
		case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
			if value.IsNil() {
				return fmt.Errorf("%w，日志对象为 nil", ErrInvalidArgument)
			}
		}
		o.logger = logger
		return nil
	}
}

func parseOptions(instanceID int, opts []Option) (options, error) {
	o := options{location: time.Local, prefix: "atm_", logger: defaultLogger{}}
	if instanceID <= 0 || instanceID > math.MaxInt32 {
		return o, fmt.Errorf("%w，实例 ID=%d 超出正整数 INT 范围", ErrInvalidArgument, instanceID)
	}
	for i, opt := range opts {
		if opt == nil {
			return o, fmt.Errorf("%w，第 %d 个选项为 nil", ErrInvalidArgument, i+1)
		}
		if err := opt(&o); err != nil {
			return o, err
		}
	}
	if o.now == nil {
		loc := o.location
		o.now = func() time.Time { return time.Now().In(loc) }
	}
	return o, nil
}

type registry map[int64]Task

func register(tasks []Task) (registry, error) {
	registered := make(registry, len(tasks))
	for i, task := range tasks {
		if task.ID <= 0 || strings.TrimSpace(task.Name) == "" || task.Handler == nil {
			return nil, fmt.Errorf("%w，第 %d 项，任务 ID=%d，名称=%q", ErrInvalidTask, i+1, task.ID, task.Name)
		}
		if _, exists := registered[task.ID]; exists {
			return nil, fmt.Errorf("%w，任务 ID=%d", ErrDuplicateTaskID, task.ID)
		}
		registered[task.ID] = task
	}
	return registered, nil
}
