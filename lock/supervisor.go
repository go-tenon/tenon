package lock

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/logging"
)

var (
	// ErrStop 由 Supervisor 的 Run 回调返回（或被包装）时表示遇到不可恢复错误（如认证失效），停止该项不再自动重试。
	ErrStop = errors.New("lock: supervisor stop")
	// ErrRestart 由 Supervisor 的 Run 回调返回（或被包装）时表示请求立即无退避重新建立连接。
	ErrRestart = errors.New("lock: supervisor restart")
)

const (
	defaultLeaseTTL       = 45 * time.Second
	defaultSyncInterval   = 15 * time.Second
	defaultAcquireWait    = 10 * time.Second
	defaultLostWait       = 2 * time.Second
	defaultInitialBackoff = 2 * time.Second
	defaultMaxBackoff     = time.Minute
)

// SupervisorOptions 配置多实例长连接租约协调器 Supervisor。
type SupervisorOptions[K comparable, V any] struct {
	Locker         *Locker                                                      // 可选：分布式锁，nil 时本机直接运行
	LockName       func(K) string                                               // 根据项键生成锁名；Locker 非 nil 时必填
	LeaseTTL       time.Duration                                                // 租约有效期，默认 45s
	SyncInterval   time.Duration                                                // 定时对齐周期，默认 15s
	AcquireWait    time.Duration                                                // 锁被其他实例占用时的重试间隔，默认 10s
	LostWait       time.Duration                                                // 租约过期丢失后的重试间隔，默认 2s
	InitialBackoff time.Duration                                                // 异常断开后的初始重连退避，默认 2s
	MaxBackoff     time.Duration                                                // 异常断开后的最大重连退避，默认 1m
	Equal          func(a, b V) bool                                            // 判断配置规格是否不变；未设且需热更新/重启时请提供
	OnUpdate       func(key K, spec V)                                          // 可选：Equal 为 false 时调用；为 nil 则重启该项
	Load           func(ctx context.Context) (map[K]V, error)                   // 加载期望运行集合（必填）
	Run            func(ctx context.Context, key K, spec V, ready func()) error // 持有租约运行单项长连接，就绪后调用 ready() 重置退避（必填）
	OnError        func(ctx context.Context, key K, spec V, err error)          // 可选：异常断开或 ErrStop 停止时回调（不会对 ErrNotAcquired/ErrNotHeld/ErrRestart 触发）
	Logger         *slog.Logger                                                 // 日志器，默认 slog.Default()
}

type supervisedEntry[V any] struct {
	spec      V
	cancel    context.CancelFunc
	stop      context.CancelFunc // 取消整个项（含重试循环）
	restarted atomic.Bool
	stopped   atomic.Bool
}

// Supervisor 协调一组长连接任务：定时或被 Wake 唤醒时对比期望集合做增删改，
// 每个键在独立协程中通过 Locker.Hold 竞争并续期分布式租约，保证集群内同一时刻至多一个实例持有连接。
type Supervisor[K comparable, V any] struct {
	opts   SupervisorOptions[K, V]
	logger *slog.Logger

	mu      sync.Mutex
	entries map[K]*supervisedEntry[V]
	wakeCh  chan struct{}
	wg      sync.WaitGroup
}

// NewSupervisor 创建分布式租约协调器；Load 或 Run 为 nil，或设置 Locker 但未设置 LockName 时 panic。
func NewSupervisor[K comparable, V any](opts SupervisorOptions[K, V]) *Supervisor[K, V] {
	if opts.Load == nil || opts.Run == nil {
		panic("lock: Supervisor requires Load and Run")
	}
	if opts.Locker != nil && opts.LockName == nil {
		panic("lock: Supervisor with Locker requires LockName")
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = defaultLeaseTTL
	}
	if opts.SyncInterval <= 0 {
		opts.SyncInterval = defaultSyncInterval
	}
	if opts.AcquireWait <= 0 {
		opts.AcquireWait = defaultAcquireWait
	}
	if opts.LostWait <= 0 {
		opts.LostWait = defaultLostWait
	}
	if opts.InitialBackoff <= 0 {
		opts.InitialBackoff = defaultInitialBackoff
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = defaultMaxBackoff
	}
	logger := logging.Or(opts.Logger).With(logging.AttrComponent, "lock")
	return &Supervisor[K, V]{
		opts:    opts,
		logger:  logger,
		entries: map[K]*supervisedEntry[V]{},
		wakeCh:  make(chan struct{}, 1),
	}
}

// Wake 非阻塞唤醒协调循环立即执行一次期望状态对齐。
func (s *Supervisor[K, V]) Wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Restart 主动中断 key 当前正在运行的长连接轮次，触发立即重新建连（仍受租约互斥保护）。
func (s *Supervisor[K, V]) Restart(key K) {
	s.mu.Lock()
	if ent := s.entries[key]; ent != nil && ent.cancel != nil {
		ent.restarted.Store(true)
		ent.cancel()
	}
	s.mu.Unlock()
	s.Wake()
}

// Run 阻塞运行协调循环，直到 ctx 取消并等待全部受管任务协程退出。
func (s *Supervisor[K, V]) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.opts.SyncInterval)
	defer ticker.Stop()
	defer func() {
		s.stopAll()
		s.wg.Wait()
	}()

	s.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.reconcile(ctx)
		case <-s.wakeCh:
			s.reconcile(ctx)
		}
	}
}

// stopAll 取消全部当前受管的条目。
func (s *Supervisor[K, V]) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, ent := range s.entries {
		ent.stop()
		delete(s.entries, k)
	}
}

// reconcile 加载期望集合并对齐增删改条目。
func (s *Supervisor[K, V]) reconcile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	desired, err := s.opts.Load(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "supervisor load desired entries failed", "error", err)
		return
	}
	type pendingUpdate struct {
		key  K
		spec V
	}
	var updates []pendingUpdate

	s.mu.Lock()
	for k, ent := range s.entries {
		if _, ok := desired[k]; !ok {
			ent.stop()
			delete(s.entries, k)
		}
	}
	for k, spec := range desired {
		if ent := s.entries[k]; ent != nil {
			if s.opts.Equal != nil && !s.opts.Equal(ent.spec, spec) {
				if ent.stopped.Load() || s.opts.OnUpdate == nil {
					ent.stop()
					delete(s.entries, k)
					s.startLocked(ctx, k, spec)
				} else {
					ent.spec = spec
					updates = append(updates, pendingUpdate{key: k, spec: spec})
				}
			}
			continue
		}
		s.startLocked(ctx, k, spec)
	}
	s.mu.Unlock()

	for _, u := range updates {
		s.opts.OnUpdate(u.key, u.spec)
	}
}

// startLocked 为键 k 启动独立受管协程。调用方须持有 s.mu。
func (s *Supervisor[K, V]) startLocked(ctx context.Context, key K, spec V) {
	itemCtx, stop := context.WithCancel(ctx)
	ent := &supervisedEntry[V]{spec: spec, stop: stop}
	s.entries[key] = ent
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.loop(itemCtx, key, ent)
	}()
}

// loop 在单条目的生命周期内循环竞争租约并维持连接，按错误类型执行退避、立即重连或永久停止。
func (s *Supervisor[K, V]) loop(ctx context.Context, key K, ent *supervisedEntry[V]) {
	backoff := s.opts.InitialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		roundCtx, cancelRound := context.WithCancel(ctx)
		s.mu.Lock()
		currentSpec := ent.spec
		if s.entries[key] == ent {
			ent.cancel = cancelRound
		}
		s.mu.Unlock()

		runOnce := func(runCtx context.Context) error {
			return s.opts.Run(runCtx, key, currentSpec, func() {
				backoff = s.opts.InitialBackoff
			})
		}
		var err error
		if s.opts.Locker != nil {
			err = s.opts.Locker.Hold(roundCtx, s.opts.LockName(key), s.opts.LeaseTTL, runOnce)
		} else {
			err = runOnce(roundCtx)
		}
		cancelRound()
		if ctx.Err() != nil {
			return
		}

		var wait time.Duration
		switch {
		case errors.Is(err, ErrNotAcquired):
			wait = s.opts.AcquireWait
		case errors.Is(err, ErrNotHeld):
			s.logger.WarnContext(ctx, "supervisor lease lost", "key", key, "error", err)
			wait = s.opts.LostWait
		case errors.Is(err, ErrStop):
			ent.stopped.Store(true)
			if s.opts.OnError != nil {
				s.opts.OnError(context.WithoutCancel(ctx), key, currentSpec, err)
			}
			s.logger.WarnContext(ctx, "supervisor stopped entry permanently", "key", key, "error", err)
			return
		case errors.Is(err, ErrRestart), ent.restarted.Swap(false):
			ent.restarted.Store(false)
			s.logger.InfoContext(ctx, "supervisor restarting entry", "key", key)
			continue
		default:
			if err != nil && s.opts.OnError != nil {
				s.opts.OnError(context.WithoutCancel(ctx), key, currentSpec, err)
			}
			s.logger.WarnContext(ctx, "supervisor entry disconnected, reconnecting", "key", key, "backoff", backoff, "error", err)
			wait = backoff
			if backoff < s.opts.MaxBackoff {
				backoff = min(backoff*2, s.opts.MaxBackoff)
			}
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
