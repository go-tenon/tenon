package lock_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/lock"
	"github.com/go-tenon/tenon/v2/lock/locktest"
)

func TestSupervisorReconcileLifecycleAndMutualExclusion(t *testing.T) {
	t.Parallel()
	store := locktest.NewStore()
	locker := lock.New(store)

	var (
		mu       sync.Mutex
		desired  = map[string]string{"bot-1": "v1"}
		updates  []string
		lastSpec string
	)
	var activeBot1 atomic.Int32
	var bot1Runs atomic.Int32
	bot1Ready := make(chan struct{}, 8)

	newSup := func() *lock.Supervisor[string, string] {
		return lock.NewSupervisor(lock.SupervisorOptions[string, string]{
			Locker:         locker,
			LockName:       func(k string) string { return "test:" + k },
			LeaseTTL:       150 * time.Millisecond,
			SyncInterval:   30 * time.Millisecond,
			AcquireWait:    20 * time.Millisecond,
			LostWait:       10 * time.Millisecond,
			InitialBackoff: 15 * time.Millisecond,
			MaxBackoff:     60 * time.Millisecond,
			Equal:          func(a, b string) bool { return a == b },
			OnUpdate: func(key, spec string) {
				mu.Lock()
				updates = append(updates, key+"="+spec)
				mu.Unlock()
			},
			Load: func(context.Context) (map[string]string, error) {
				mu.Lock()
				defer mu.Unlock()
				cp := make(map[string]string, len(desired))
				for k, v := range desired {
					cp[k] = v
				}
				return cp, nil
			},
			Run: func(ctx context.Context, _ string, spec string, ready func()) error {
				if activeBot1.Add(1) != 1 {
					t.Errorf("concurrent activeBot1 detected")
				}
				defer activeBot1.Add(-1)
				mu.Lock()
				lastSpec = spec
				mu.Unlock()
				bot1Runs.Add(1)
				ready()
				select {
				case bot1Ready <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil
			},
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	supA := newSup()
	supB := newSup()
	var wg sync.WaitGroup
	wg.Go(func() { _ = supA.Run(ctx) })
	wg.Go(func() { _ = supB.Run(ctx) })

	// 等待 bot-1 就绪且确认只启动一个实例
	<-bot1Ready
	time.Sleep(40 * time.Millisecond)

	// 热更新配置触发 OnUpdate 而不重启 bot-1
	mu.Lock()
	desired["bot-1"] = "v2"
	mu.Unlock()
	supA.Wake()
	supB.Wake()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	hasUpdate := len(updates) > 0
	mu.Unlock()
	if !hasUpdate {
		t.Fatal("expected OnUpdate to be called")
	}

	// 主动 Restart 触发重连并使用新配置 v2
	before := bot1Runs.Load()
	supA.Restart("bot-1")
	supB.Restart("bot-1")
	deadline := time.Now().Add(time.Second)
	for bot1Runs.Load() <= before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if bot1Runs.Load() <= before {
		t.Fatalf("expected restart to increment runs (before=%d after=%d)", before, bot1Runs.Load())
	}
	mu.Lock()
	gotSpec := lastSpec
	mu.Unlock()
	if gotSpec != "v2" {
		t.Fatalf("spec after restart = %q, want v2", gotSpec)
	}

	cancel()
	wg.Wait()
}

func TestSupervisorErrStopAndSpecRecovery(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		desired = map[string]string{"bot-stop": "bad-token"}
	)
	var stopRuns atomic.Int32
	var okRuns atomic.Int32
	stoppedCh := make(chan struct{})
	recoveredCh := make(chan struct{})

	sup := lock.NewSupervisor(lock.SupervisorOptions[string, string]{
		SyncInterval:   20 * time.Millisecond,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     30 * time.Millisecond,
		Equal:          func(a, b string) bool { return a == b },
		OnUpdate:       func(string, string) {},
		Load: func(context.Context) (map[string]string, error) {
			mu.Lock()
			defer mu.Unlock()
			return map[string]string{"bot-stop": desired["bot-stop"]}, nil
		},
		Run: func(ctx context.Context, _ string, spec string, ready func()) error {
			if spec == "bad-token" {
				stopRuns.Add(1)
				return errors.Join(lock.ErrStop, errors.New("auth failed"))
			}
			okRuns.Add(1)
			ready()
			select {
			case <-recoveredCh:
			default:
				close(recoveredCh)
			}
			<-ctx.Done()
			return nil
		},
		OnError: func(_ context.Context, _, _ string, err error) {
			if errors.Is(err, lock.ErrStop) {
				select {
				case <-stoppedCh:
				default:
					close(stoppedCh)
				}
			}
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()

	<-stoppedCh
	time.Sleep(50 * time.Millisecond)
	if got := stopRuns.Load(); got != 1 {
		t.Fatalf("stopRuns = %d, want 1", got)
	}

	// 修复凭证后应自动重新拉起已永久停止的条目
	mu.Lock()
	desired["bot-stop"] = "good-token"
	mu.Unlock()
	sup.Wake()
	<-recoveredCh
	if got := okRuns.Load(); got != 1 {
		t.Fatalf("okRuns = %d, want 1", got)
	}

	cancel()
	<-done
}
