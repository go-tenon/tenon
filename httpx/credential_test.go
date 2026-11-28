package httpx_test

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/identity"
)

var (
	errRevoked     = errorx.Define(errorx.Unauthenticated, "auth.unauthenticated")
	errUnavailable = errorx.Define(errorx.Unavailable, "users.unavailable")
)

func TestSSEEndsWhenCredentialRevoked(t *testing.T) {
	defer httpx.SetCredentialInterval(50 * time.Millisecond)()
	var revoked, unavailable atomic.Bool
	ended := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := identity.WithCredentialCheck(r.Context(), func(context.Context) error {
			switch {
			case unavailable.Load():
				return errUnavailable.New()
			case revoked.Load():
				return errRevoked.New()
			}
			return nil
		})
		_ = httpx.SSE(w, r.WithContext(ctx), func(s *httpx.Stream) error {
			<-s.Done()
			close(ended)
			return nil
		})
	})
	url, _ := startServer(t, httpx.DefaultConfig(), handler)
	lines, _ := readLines(t, url, nil)
	_ = lines

	unavailable.Store(true) // 校验暂时失败时连接保持
	select {
	case <-ended:
		t.Fatal("stream ended while the credential check was unavailable")
	case <-time.After(300 * time.Millisecond):
	}
	unavailable.Store(false)
	revoked.Store(true)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("stream not ended after the credential was revoked")
	}
}

// fakeWatcher 记录 Watch 收到的主体，signal 触发复查回调。
type fakeWatcher struct {
	mu       sync.Mutex
	onChange func()
	watched  chan identity.Subject
}

func (w *fakeWatcher) Watch(_ context.Context, sub identity.Subject, onChange func()) {
	w.mu.Lock()
	w.onChange = onChange
	w.mu.Unlock()
	w.watched <- sub
}

func (w *fakeWatcher) signal() {
	w.mu.Lock()
	fn := w.onChange
	w.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// 安装了 identity.CredentialWatcher 时，收到信号立即复查，不等定期校验。
func TestSSERechecksOnSignal(t *testing.T) {
	t.Parallel()
	var revoked atomic.Bool
	var checks atomic.Int32
	w := &fakeWatcher{watched: make(chan identity.Subject, 1)}
	ended := make(chan struct{})
	handler := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ctx := identity.WithSubject(r.Context(), identity.Subject{ID: "alice", Credential: "t1"})
		ctx = identity.WithCredentialCheck(ctx, func(context.Context) error {
			checks.Add(1)
			if revoked.Load() {
				return errRevoked.New()
			}
			return nil
		})
		ctx = identity.WithCredentialWatcher(ctx, w)
		_ = httpx.SSE(rw, r.WithContext(ctx), func(s *httpx.Stream) error {
			<-s.Done()
			close(ended)
			return nil
		})
	})
	url, _ := startServer(t, httpx.DefaultConfig(), handler)
	readLines(t, url, nil)
	if sub := <-w.watched; sub.ID != "alice" || sub.Credential != "t1" {
		t.Fatalf("watched %+v", sub)
	}

	// 凭据仍然有效：复查通过，连接保持。
	w.signal()
	deadline := time.Now().Add(2 * time.Second)
	for checks.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if checks.Load() == 0 {
		t.Fatal("signal did not trigger a recheck")
	}
	select {
	case <-ended:
		t.Fatal("stream ended although the credential is valid")
	case <-time.After(200 * time.Millisecond):
	}

	// 撤销后发出信号，连接随即结束；定期校验间隔仍是 30 秒。
	revoked.Store(true)
	w.signal()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("stream not ended after the recheck signal")
	}
}
