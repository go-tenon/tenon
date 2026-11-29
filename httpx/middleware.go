package httpx

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5/middleware"
	goi18n "github.com/nicksnyder/go-i18n/v2/i18n"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-tenon/tenon/v2/acquire"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/logging"
)

// Defaults 返回每个应用都应安装的基础中间件，按执行顺序排列：
// AssignRequestID、NoSniff、ClientIP、Locale、AccessLog、Recover、BodyLimit、AcquireTimeout。
// 参数取自 cfg 的对应子段，cfg 不合法时 panic。日志写到 slog.Default()，用 Logger 选项改变；
// 默认只启用框架内置的简体中文消息（zh-CN），用 Languages 选项切换默认语言或加入多语言目录：
//
//	router.Use(httpx.Defaults(cfg.HTTP, httpx.Languages(languages))...)
//
// Timeout 单独安装，按路由组安装；SSE 开始推送后脱离它的超时（见 SSE）。
// RateLimit 等可选中间件同样需要时在其后另行安装；需要不同组合时，直接挑选单个中间件自行组装。
func Defaults(cfg Config, opts ...DefaultsOption) []func(http.Handler) http.Handler {
	var o defaultsOptions
	for _, opt := range opts {
		opt.applyDefaults(&o)
	}
	mws := []func(http.Handler) http.Handler{
		AssignRequestID(cfg.RequestID),
		NoSniff(),
		ClientIP(cfg.ClientIP),
		Locale(o.languages),
	}
	mws = append(mws, o.beforeAccessLog...)
	mws = append(mws,
		AccessLog(cfg.AccessLog, o.logger),
		Recover(o.logger),
	)
	if o.compress {
		mws = append(mws, Compress())
	}
	mws = append(mws,
		bodyLimit(cfg.BodyLimit, o.bodyLimitFor),
		AcquireTimeout(cfg.AcquireTimeout),
	)
	for _, wrap := range o.ctxWraps {
		mws = append(mws, Context(wrap))
	}
	return mws
}

// Context 为每个请求用 fn 包装 r.Context()，例如 httpx.Context(database.TrackPrimary)。fn 为 nil 时直接放行。
func Context(fn func(context.Context) context.Context) func(http.Handler) http.Handler {
	if fn == nil {
		return passthrough
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(fn(r.Context())))
		})
	}
}

// AcquireTimeout 让请求等待共享资源最多 d（acquire.WithTimeout），例如数据库连接池中的空闲连接：
// 连接池用满时，请求在 d 之后以 database.ErrBusy 失败，响应 503 并带 Retry-After，排队时间因此有上限。
// d 为 0 时直接放行。
func AcquireTimeout(d time.Duration) func(http.Handler) http.Handler {
	if d < 0 {
		panic("httpx: AcquireTimeout: negative timeout")
	}
	return func(next http.Handler) http.Handler {
		if d == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(acquire.WithTimeout(r.Context(), d)))
		})
	}
}

// AssignRequestID 为每个请求确定请求标识，用 logging.WithRequestID 写入 context（日志的 request_id 字段，
// logging.RequestID 读取），并写入 X-Request-ID 响应头。
// 入站请求头 cfg.Header 的值合法（1–128 个可打印 ASCII 字符，不含空格）时沿用，否则生成新值。
// 标识同时写入 chi 的 middleware.RequestIDKey，middleware.GetReqID 读到的是同一个值。cfg 不合法时 panic。
func AssignRequestID(cfg RequestIDConfig) func(http.Handler) http.Handler {
	mustValid("AssignRequestID", cfg.Validate())
	header := cfg.Header
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(header)
			if !validRequestID(id) {
				id = rand.Text()
			}
			ctx := context.WithValue(r.Context(), middleware.RequestIDKey, id)
			ctx = logging.WithRequestID(ctx, id)
			w.Header().Set("X-Request-ID", id)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// validRequestID 报告客户端给出的请求 ID 是否可以沿用：1 到 128 个可打印的 ASCII 字符。
func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range []byte(id) {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

// NoSniff 设置 X-Content-Type-Options: nosniff。
func NoSniff() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			next.ServeHTTP(w, r)
		})
	}
}

// WithClientIP 返回携带客户端 IP 的 context，并保留已有的客户端 UserAgent。
func WithClientIP(ctx context.Context, ip string) context.Context {
	c := identity.ClientFromContext(ctx)
	c.IP = ip
	return identity.WithClient(ctx, c)
}

// ClientIPFromContext 从 context 读取由 ClientIP 中间件写入的客户端地址；未经过该中间件时返回空字符串。
func ClientIPFromContext(ctx context.Context) string {
	return identity.ClientFromContext(ctx).IP
}

// ClientIP 把 r.RemoteAddr 改写为客户端地址，并将清洗后的地址与 User-Agent 写入请求 context（供 identity.ClientFromContext 和 ClientIPFromContext 读取）。
// 只有直连地址属于可信代理时才读取 X-Forwarded-For，并从右向左跳过可信代理；
// 没有可信代理时始终使用直连地址。cfg 不合法时 panic。
func ClientIP(cfg ClientIPConfig) func(http.Handler) http.Handler {
	mustValid("ClientIP", cfg.Validate())
	proxies := append([]netip.Prefix(nil), cfg.TrustedProxies...)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if len(proxies) > 0 {
				if addr := clientAddress(r, proxies); addr != r.RemoteAddr {
					r = r.Clone(ctx)
					r.RemoteAddr = addr
				}
			}
			client := identity.Client{
				IP:        KeyByIP(r),
				UserAgent: r.UserAgent(),
			}
			if client.IP != "" || client.UserAgent != "" {
				r = r.WithContext(identity.WithClient(r.Context(), client))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Recover 恢复处理器 panic 并记录堆栈：尚未写出响应时返回通用 500，否则中止连接。
// logger 为 nil 时使用 slog.Default()。
func Recover(logger *slog.Logger) func(http.Handler) http.Handler {
	logger = componentLogger(logger)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rw := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			defer func() {
				recovered := recover()
				if recovered == nil {
					return
				}
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				logger.ErrorContext(r.Context(), "request panic", "stack", string(debug.Stack()))
				logging.RecordError(trace.SpanFromContext(r.Context()), errors.Newf("panic: %v", recovered))
				if rw.Status() != 0 {
					panic(http.ErrAbortHandler)
				}
				WriteProblem(rw, http.StatusInternalServerError, "unexpected error occurred")
			}()
			next.ServeHTTP(rw, r)
		})
	}
}

// BodyLimit 限制请求体最多 cfg.MaxBytes 字节，声明长度超限时直接返回 413。cfg 不合法时 panic。
func BodyLimit(cfg BodyLimitConfig) func(http.Handler) http.Handler {
	return bodyLimit(cfg, nil)
}

// bodyLimit 按 cfg.MaxBytes 限制请求体大小；forReq 非 nil 且返回正数时覆盖本次请求的上限。
func bodyLimit(cfg BodyLimitConfig, forReq func(*http.Request) int64) func(http.Handler) http.Handler {
	mustValid("BodyLimit", cfg.Validate())
	base := cfg.MaxBytes
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := base
			if forReq != nil {
				if custom := forReq(r); custom > 0 {
					n = custom
				}
			}
			if r.ContentLength > n {
				WriteProblem(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}

// Timeout 为请求 context 设置 cfg.Duration 的超时。它只取消 context，由处理器决定如何响应。
// SSE 开始推送后脱离它的限制，见 SSE。cfg 不合法时 panic。
func Timeout(cfg TimeoutConfig) func(http.Handler) http.Handler {
	return TimeoutFor(cfg, nil)
}

// TimeoutFor 为请求 context 设置超时；forReq 非 nil 且返回正数时使用其返回的超时覆盖 cfg.Duration。
// SSE 开始推送后脱离它的限制，见 SSE。cfg 不合法时 panic。
func TimeoutFor(cfg TimeoutConfig, forReq func(*http.Request) time.Duration) func(http.Handler) http.Handler {
	mustValid("Timeout", cfg.Validate())
	d := cfg.Duration
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dur := d
			if forReq != nil {
				if custom := forReq(r); custom > 0 {
					dur = custom
				}
			}
			ctx, cancel := context.WithTimeout(r.Context(), dur)
			defer cancel()
			ctx = context.WithValue(ctx, untimedKey{}, r.Context())
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// untimedKey 保存 Timeout 设置超时之前的 context，供 SSE 摆脱超时。
type untimedKey struct{}

// withoutTimeout 返回一个保留 ctx 中所有值、但脱离 Timeout 超时的 context：
// 它仍在客户端断开或服务器关闭时取消。stop 释放相关资源。
func withoutTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	untimed, ok := ctx.Value(untimedKey{}).(context.Context)
	if !ok {
		return context.WithCancel(ctx)
	}
	for {
		outer, ok := untimed.Value(untimedKey{}).(context.Context)
		if !ok {
			break
		}
		untimed = outer
	}
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(untimed, cancel)
	return out, func() {
		stop()
		cancel()
	}
}

// Locale 按 Accept-Language 在 languages 中协商语言，把语言与 Localizer 写入 context
// （见 i18n.T），并设置 Content-Language 响应头。languages 为 nil 时只使用框架内置消息，默认语言为 zh-CN。
func Locale(languages *goi18n.Bundle) func(http.Handler) http.Handler {
	if languages == nil {
		var err error
		if languages, err = i18n.New(i18n.LocaleZhCN); err != nil {
			panic(err) // 内置消息总能加载
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			locale := i18n.Match(languages, r.Header.Values("Accept-Language")...)
			w.Header().Set("Content-Language", locale)
			next.ServeHTTP(w, r.WithContext(i18n.WithLocale(r.Context(), languages, locale)))
		})
	}
}

// passthrough 原样返回 next，用于不需要的中间件。
func passthrough(next http.Handler) http.Handler { return next }

// WriteProblem 在 Huma 之外输出 Problem Details 错误，结构与 huma.NewError 一致。
func WriteProblem(w http.ResponseWriter, status int, detail string) {
	problem := huma.NewError(status, detail)
	ct := "application/json"
	if f, ok := problem.(huma.ContentTypeFilter); ok {
		ct = f.ContentType(ct)
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem)
}

// clientAddress 返回客户端的地址：请求来自 proxies 中的代理时，从 X-Forwarded-For 中由近及远取第一个不可信的地址。
func clientAddress(r *http.Request, proxies []netip.Prefix) string {
	trusted := func(a netip.Addr) bool {
		for _, p := range proxies {
			if p.Contains(a.Unmap()) {
				return true
			}
		}
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !trusted(peer) {
		return r.RemoteAddr
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for j := len(parts) - 1; j >= 0; j-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(parts[j]))
		if err != nil {
			return r.RemoteAddr
		}
		if !trusted(addr) || j == 0 {
			return addr.String()
		}
	}
	return r.RemoteAddr
}
