package schedule

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/adhocore/gronx"
	"github.com/cockroachdb/errors"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-tenon/tenon/v2/logging"
)

const (
	// runningTTL 是“任务正在执行”的租约有效期，执行期间每 runningTTL/3 续期。
	runningTTL = time.Minute
	// maxLag 是调度循环落后时补算的最长时间，超过后跳过错过的触发。
	maxLag = time.Minute
)

// Scheduler 按表达式定时执行任务。用 Add 注册任务，再调用 Run。
type Scheduler struct {
	store           Store
	logger          *slog.Logger
	shutdownTimeout time.Duration
	observers       []Observer
	tracer          trace.Tracer // 为 nil 时不创建 span

	mu      sync.Mutex
	tasks   []*task
	started bool
}

// task 是登记的一个定时任务。
type task struct {
	name          string
	label         string
	description   string
	expr          string
	when          when
	run           func(ctx context.Context) error
	loc           *time.Location
	everyInstance bool
	allowOverlap  bool
	timeout       time.Duration

	mu      sync.Mutex
	running bool // 本进程中是否正在执行（用于 EveryInstance 任务）
}

// TaskOption 调整 Add 注册的任务。
type TaskOption func(*task)

// EveryInstance 让任务在每个实例上都执行。默认整个集群在同一次触发只执行一次。
func EveryInstance() TaskOption { return func(t *task) { t.everyInstance = true } }

// AllowOverlap 允许任务在上一次还没结束时再次执行。默认跳过本次。
func AllowOverlap() TaskOption { return func(t *task) { t.allowOverlap = true } }

// In 按 loc 计算 cron 表达式，默认使用 time.Local（可用 TZ 环境变量设置）。对 @every 没有影响。
func In(loc *time.Location) TaskOption { return func(t *task) { t.loc = loc } }

// ErrTimeout 是超过 Timeout 的执行的错误，也是任务 ctx 的取消原因。
var ErrTimeout = errors.New("schedule: task timed out")

// ErrLockLost 是任务执行期间运行租约丢失时的错误，也是任务 ctx 的取消原因。
var ErrLockLost = errors.New("schedule: task lock lost")

// ErrUnknownTask 是 RunNow 找不到任务时的错误。
var ErrUnknownTask = errors.New("schedule: unknown task")

// ErrRunning 是 RunNow 的任务正在执行（任何一个实例上）、又没有 AllowOverlap 时的错误：这次不执行。
var ErrRunning = errors.New("schedule: task is still running")

// Timeout 限制每次执行的时长：超过 d 时以 ErrTimeout 取消任务的 ctx，这次执行记为失败，错误满足 errors.Is(err, ErrTimeout)。
// 卡住的任务因此按时释放执行租约，之后的触发照常进行。任务需要遵守 ctx 才能及时结束。d 不大于 0 时 panic。
func Timeout(d time.Duration) TaskOption {
	if d <= 0 {
		panic(fmt.Sprintf("schedule: timeout must be positive, got %v", d))
	}
	return func(t *task) { t.timeout = d }
}

// SchedulerOption 调整 New 创建的调度器。
type SchedulerOption func(*Scheduler)

// WithLogger 指定记录任务调度与失败的日志器，默认使用 slog.Default()。
func WithLogger(logger *slog.Logger) SchedulerOption {
	return func(s *Scheduler) {
		if logger != nil {
			s.logger = logging.Or(logger).With(logging.AttrComponent, "schedule")
		}
	}
}

// New 创建调度器。store 保存各任务的触发水位和运行租约，所有实例共用同一个状态存储，例如 schedule/pgschedule；
// 测试中可以使用 scheduletest.NewStore。默认使用 slog.Default() 记录日志，可用 WithLogger 替换。
// store 为 nil 或 cfg 不合法时 panic。
func New(store Store, cfg Config, opts ...SchedulerOption) *Scheduler {
	if store == nil {
		panic("schedule: nil store")
	}
	if err := cfg.Validate(); err != nil {
		panic(errors.Wrap(err, "schedule"))
	}
	s := &Scheduler{
		store:           store,
		logger:          logging.Or(nil).With(logging.AttrComponent, "schedule"),
		shutdownTimeout: cfg.ShutdownTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Add 注册任务。name 在调度器中唯一，也用作状态表的主键；expr 支持
// 5 段 cron 表达式（分钟精度，在第 0 秒触发）、6 段（第一段是秒）、@hourly、@daily 这类预定义写法，
// 以及按 Unix 时间对齐的 "@every 15s"（至少 1 秒，必须是整秒）。
// 名称为空或重复，表达式非法，或者在 Run 之后调用时 panic。
func (s *Scheduler) Add(name, expr string, run func(ctx context.Context) error, opts ...TaskOption) {
	if name == "" || run == nil {
		panic("schedule: task name and function are required")
	}
	w, err := parse(expr)
	if err != nil {
		panic(err)
	}
	t := &task{name: name, expr: expr, when: w, run: run, loc: time.Local}
	for _, opt := range opts {
		opt(t)
	}
	if t.loc == nil {
		panic(errors.Newf("schedule: nil location for task %q", name))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		panic("schedule: Add after Run")
	}
	for _, existing := range s.tasks {
		if existing.name == name {
			panic(errors.Newf("schedule: duplicate task %q", name))
		}
	}
	s.tasks = append(s.tasks, t)
}

// Run 每秒检查一次到期的任务并执行，直到 ctx 被取消。
//
// 调度落后（例如进程被暂停）不到一分钟时补算错过的触发，同一个任务只补执行一次；
// 落后更久时跳过错过的触发。ctx 取消后停止触发新任务，等待执行中的任务结束，
// 最多等待 Config.ShutdownTimeout，超时后取消它们的 ctx。Run 只能调用一次；没有注册任务时返回错误。
func (s *Scheduler) Run(ctx context.Context) error {
	tasks, err := s.start()
	if err != nil {
		return err
	}
	taskCtx, cancelTasks := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelTasks()
	var wg sync.WaitGroup

	g := gronx.New()
	next := time.Now().Truncate(time.Second).Add(time.Second)
	for {
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			s.wait(&wg, cancelTasks)
			return nil
		case <-timer.C:
		}

		last := time.Now().Truncate(time.Second)
		if lag := last.Sub(next); lag >= maxLag {
			s.logger.Warn("scheduler fell behind, skipped ticks", "from", next, "to", last.Add(-time.Second))
			next = last
		}
		// 每个任务在 [next, last] 中最后一次到期的时刻。
		for _, t := range tasks {
			var tick time.Time
			for at := next; !at.After(last); at = at.Add(time.Second) {
				if t.when.due(g, at, t.loc) {
					tick = at
				}
			}
			if tick.IsZero() {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := taskContext(taskCtx, t)
				if err := s.execute(ctx, t, tick, false); err != nil {
					s.logger.ErrorContext(ctx, "scheduled task failed", "error", err)
				}
			}()
		}
		next = last.Add(time.Second)
	}
}

// start 标记调度器已经启动，返回登记的任务；重复启动或没有任务时返回错误。
func (s *Scheduler) start() ([]*task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil, errors.New("schedule: Run called twice")
	}
	s.started = true
	if len(s.tasks) == 0 {
		return nil, errors.New("schedule: no tasks")
	}
	return s.tasks, nil
}

// wait 等待执行中的任务结束，超过 ShutdownTimeout 时取消它们的 ctx 后继续等待。
func (s *Scheduler) wait(wg *sync.WaitGroup, cancel context.CancelFunc) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(s.shutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		cancel()
		<-done
	}
}

// RunDue 执行在 t 所在的这一秒到期的任务，等它们全部结束，返回合并后的错误。
// 去重、防止重叠和超时的规则与 Run 相同。用于在测试中确定性地验证调度配置。
func (s *Scheduler) RunDue(ctx context.Context, t time.Time) error {
	s.mu.Lock()
	tasks := s.tasks
	s.mu.Unlock()
	tick := t.Truncate(time.Second)
	g := gronx.New()
	errs := make([]error, len(tasks))
	var wg sync.WaitGroup
	for i, task := range tasks {
		if !task.when.due(g, tick, task.loc) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.execute(taskContext(ctx, task), task, tick, false); err != nil {
				errs[i] = errors.Wrapf(err, "schedule: task %q", task.name)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// RunNow 立即在本实例上执行一次任务，例如后台的“立即执行”（通常经由队列交给 worker，见 schedule/scheduleapi）。
// 它不按表达式，也不推进触发水位；没有 AllowOverlap 的任务照样防止重叠：正在任何一个实例上执行时
// 不执行，返回 ErrRunning。执行的事件照常交给 Observer，Event.Manual 为 true、Tick 为零值。
// 返回任务的错误；找不到任务时返回 ErrUnknownTask。
func (s *Scheduler) RunNow(ctx context.Context, name string) error {
	s.mu.Lock()
	var t *task
	for _, x := range s.tasks {
		if x.name == name {
			t = x
		}
	}
	s.mu.Unlock()
	if t == nil {
		return errors.Wrapf(ErrUnknownTask, "schedule: task %q", name)
	}
	return s.execute(taskContext(ctx, t), t, time.Time{}, true)
}

// execute 取得这一次触发和防止重叠所需的租约，然后执行任务。ctx 是 taskContext 返回的这一次执行的 context。
// 其他实例已经领取这一次触发、或者任务仍在执行时直接返回 nil。
func (s *Scheduler) execute(ctx context.Context, t *task, tick time.Time, manual bool) error {
	finished, err := s.runLocked(ctx, t, tick, manual)
	if finished != nil {
		// 结束事件在释放执行租约之后发出：Observer 收到它时，Running 已经返回 false。
		s.observe(finished.ctx, finished.Event)
	}
	return err
}

// finishedRun 是一次执行的结束事件，以及发出它时使用的 ctx（带有本次执行的 span）。
type finishedRun struct {
	Event
	ctx context.Context
}

// runLocked 按单调水位和防重叠的规则协调并执行任务，返回时租约已释放；没有执行时 finished 为 nil。
// manual 是 RunNow 的执行：不推进触发水位，防止重叠照旧；因为重叠没有执行时返回 ErrRunning。
func (s *Scheduler) runLocked(ctx context.Context, t *task, tick time.Time, manual bool) (finished *finishedRun, _ error) {
	skipped := func(reason SkipReason, err error) {
		s.observe(ctx, Event{Kind: TaskSkipped, Task: t.name, Tick: tick, SkipReason: reason, Err: err, Manual: manual})
	}
	overlap := func() error {
		if manual {
			return ErrRunning
		}
		return nil
	}

	var runCtx context.Context
	var cancelRun context.CancelCauseFunc
	if t.everyInstance {
		if !t.allowOverlap {
			if !t.begin() {
				s.logger.InfoContext(ctx, "scheduled task skipped, still running")
				skipped(SkipOverlap, nil)
				return nil, overlap()
			}
			defer t.end()
		}
		runCtx = ctx
	} else {
		owner := rand.Text()
		heldLease := false
		if !manual {
			res, err := s.store.Claim(ctx, t.name, tick, owner, runningTTL, t.allowOverlap)
			if err != nil {
				skipped(SkipStoreFailed, err)
				return nil, err
			}
			switch res {
			case AlreadyClaimed:
				return nil, nil
			case Overlap:
				s.logger.InfoContext(ctx, "scheduled task skipped, still running")
				skipped(SkipOverlap, nil)
				return nil, nil
			case Claimed:
				heldLease = !t.allowOverlap
			}
		} else if !t.allowOverlap {
			ok, err := s.store.AcquireRunning(ctx, t.name, owner, runningTTL)
			if err != nil {
				skipped(SkipStoreFailed, err)
				return nil, err
			}
			if !ok {
				s.logger.InfoContext(ctx, "scheduled task skipped, still running")
				skipped(SkipOverlap, nil)
				return nil, overlap()
			}
			heldLease = true
		}

		if heldLease {
			runCtx, cancelRun = context.WithCancelCause(ctx)
			defer cancelRun(nil)
			stop := s.keep(runCtx, cancelRun, t.name, owner)
			defer stop()
		} else {
			runCtx = ctx
		}
	}

	runCtx, end := s.startSpan(runCtx, t.name, tick)
	start := time.Now()
	s.observe(runCtx, Event{Kind: TaskStarted, Task: t.name, Tick: tick, Started: start, Manual: manual})
	err := t.call(runCtx)
	if errors.Is(context.Cause(runCtx), ErrLockLost) && !errors.Is(err, ErrLockLost) {
		if err == nil {
			err = ErrLockLost
		} else {
			err = errors.Mark(err, ErrLockLost)
		}
	}
	elapsed := time.Since(start)
	end(err)
	s.logger.DebugContext(runCtx, "scheduled task finished", "duration", elapsed, "error", err)
	e := Event{Kind: TaskSucceeded, Task: t.name, Tick: tick, Started: start, Duration: elapsed, Err: err, Manual: manual}
	if err != nil {
		e.Kind = TaskFailed
	}
	return &finishedRun{Event: e, ctx: runCtx}, err
}

// begin 标记任务开始执行；上一次还在执行时返回 false。
func (t *task) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		return false
	}
	t.running = true
	return true
}

// end 标记任务执行结束。
func (t *task) end() {
	t.mu.Lock()
	t.running = false
	t.mu.Unlock()
}

// keep 在任务执行期间续期运行租约，租约丢失或在到期前无法恢复续期时以 ErrLockLost 取消任务 ctx；返回的函数停止续期并释放租约。
func (s *Scheduler) keep(ctx context.Context, cancel context.CancelCauseFunc, name, owner string) func() {
	stopped := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		expiresAt := time.Now().Add(runningTTL)
		interval := runningTTL / 3
		retryInterval := runningTTL / 10
		wait := interval
		var lastErr error
		for {
			timer := time.NewTimer(wait)
			select {
			case <-stopped:
				timer.Stop()
				return
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			rem := time.Until(expiresAt)
			if rem <= 0 {
				s.logger.ErrorContext(ctx, "scheduled task lease expired after refresh failures, cancelling task", "task", name, "error", lastErr)
				cancel(errors.Join(ErrLockLost, lastErr))
				return
			}
			rctx, rcancel := context.WithTimeout(ctx, min(rem, runningTTL/2))
			ok, err := s.store.Refresh(rctx, name, owner, runningTTL)
			rcancel()
			if err == nil {
				if !ok {
					s.logger.ErrorContext(ctx, "scheduled task lease lost, cancelling task", "task", name)
					cancel(ErrLockLost)
					return
				}
				expiresAt = time.Now().Add(runningTTL)
				wait = interval
				lastErr = nil
				continue
			}
			if ctx.Err() != nil {
				return
			}
			s.logger.WarnContext(ctx, "refresh scheduled task lease failed", "task", name, "error", err)
			lastErr = err
			rem = time.Until(expiresAt)
			if rem <= 0 {
				s.logger.ErrorContext(ctx, "scheduled task lease expired after refresh failures, cancelling task", "task", name, "error", lastErr)
				cancel(errors.Join(ErrLockLost, lastErr))
				return
			}
			wait = min(retryInterval, rem)
		}
	}()
	return func() {
		close(stopped)
		<-done
		if err := s.store.Release(context.WithoutCancel(ctx), name, owner); err != nil {
			s.logger.WarnContext(ctx, "release scheduled task lease failed", "error", err)
		}
	}
}

// call 执行任务，设置了 Timeout 时超时取消它的 ctx，超时后返回的执行记为失败。
func (t *task) call(ctx context.Context) error {
	if t.timeout <= 0 {
		return call(ctx, t.run)
	}
	ctx, cancel := context.WithTimeoutCause(ctx, t.timeout, ErrTimeout)
	defer cancel()
	err := call(ctx, t.run)
	if !errors.Is(context.Cause(ctx), ErrTimeout) || errors.Is(err, ErrTimeout) {
		return err
	}
	if err == nil {
		return errors.Wrapf(ErrTimeout, "after %v", t.timeout)
	}
	return errors.Mark(errors.Wrapf(err, "after %v timeout", t.timeout), ErrTimeout)
}

// call 执行任务，把 panic 转为错误。
func call(ctx context.Context, run func(ctx context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("schedule: panic: %v\n%s", r, debug.Stack())
		}
	}()
	return run(ctx)
}

// taskContext 返回一次执行的 context：日志带上任务名；ctx 中没有请求 ID 时分配一个，
// 这次执行的日志、它发布的队列任务和写下的操作记录据此关联起来。
func taskContext(ctx context.Context, t *task) context.Context {
	ctx = logging.WithAttrs(ctx, slog.String("task", t.name))
	if logging.RequestID(ctx) == "" {
		ctx = logging.WithRequestID(ctx, rand.Text())
	}
	return ctx
}

// Cleanup 把 Cleanup(ctx, limit) 形式的清理函数包装成任务：反复调用，直到一次删除的数量少于 limit。
// 锁、API 令牌、文件存储的清理方法都是这个形式。
func Cleanup(fn func(ctx context.Context, limit int) (int, error), limit int) func(ctx context.Context) error {
	if limit <= 0 {
		panic(fmt.Sprintf("schedule: cleanup limit must be positive, got %d", limit))
	}
	return func(ctx context.Context) error {
		for {
			n, err := fn(ctx, limit)
			if err != nil || n < limit {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
}
