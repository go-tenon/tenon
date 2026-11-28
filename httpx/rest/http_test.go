package rest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
)

type testPerm string

func TestRequirePermissionsAndHandleHTTP(t *testing.T) {
	t.Parallel()
	const permRead testPerm = "files:read"
	errDenied := errorx.Define(errorx.PermissionDenied, "file.denied")

	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Title:   "test",
		Version: "1.0.0",
		Validate: func(_ context.Context, token string) (identity.Subject, error) {
			switch token {
			case "reader":
				return identity.Subject{ID: "u1", Type: "user", Permissions: []string{"files:read"}}, nil
			case "ro":
				return identity.Subject{ID: "u2", Type: "user", ReadOnly: true, Permissions: []string{"files:read"}}, nil
			case "none":
				return identity.Subject{ID: "u3", Type: "user"}, nil
			default:
				return identity.Subject{}, nil
			}
		},
		Accounts:      identity.Accounts{"user": nil},
		SessionCookie: httpx.SessionCookie{Name: "__Host-test"},
	})

	op := huma.Operation{OperationID: "ping-perm", Method: http.MethodGet, Path: "/ping"}
	rest.RequirePermissions(api, permRead)(&op)
	rest.Register(api, op, func(_ context.Context, _ *pingIn) (*pingOut, error) {
		out := &pingOut{}
		out.Body.Message = "ok"
		return out, nil
	})

	api.HandleHTTP(http.MethodGet, "/download", func(w http.ResponseWriter, _ *http.Request, sub identity.Subject) error {
		if sub.ID == "u2" {
			return errDenied.New()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello:" + sub.ID))
		return nil
	}, string(permRead))

	api.HandleHTTP(http.MethodPost, "/upload-raw", func(w http.ResponseWriter, _ *http.Request, _ identity.Subject) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}, string(permRead))

	// 未认证返回 401 + WWW-Authenticate
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/download", nil))
	if rr.Code != http.StatusUnauthorized || rr.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauth code=%d auth=%q", rr.Code, rr.Header().Get("WWW-Authenticate"))
	}

	// 无权限返回 403
	reqNoPerm := httptest.NewRequest(http.MethodGet, "/download", nil)
	reqNoPerm.Header.Set("Authorization", "Bearer none")
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqNoPerm)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("no perm code=%d", rr.Code)
	}

	// 只读 Token 调用 POST HandleHTTP 拒绝并返回 auth.read_only
	reqROPost := httptest.NewRequest(http.MethodPost, "/upload-raw", nil)
	reqROPost.Header.Set("Authorization", "Bearer ro")
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqROPost)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("ro post code=%d", rr.Code)
	}
	var roErr struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &roErr); err != nil || roErr.Code != "auth.read_only" {
		t.Fatalf("ro post body=%s err=%v", rr.Body.String(), err)
	}

	// Handler 返回业务错误经 API.WriteError 序列化出 code
	reqROGet := httptest.NewRequest(http.MethodGet, "/download", nil)
	reqROGet.Header.Set("Authorization", "Bearer ro")
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqROGet)
	if rr.Code != http.StatusForbidden || !json.Valid(rr.Body.Bytes()) {
		t.Fatalf("handler err code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Cookie + 合法授权成功
	reqOK := httptest.NewRequest(http.MethodGet, "/download", nil)
	reqOK.AddCookie(&http.Cookie{Name: "__Host-test", Value: "reader"})
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqOK)
	if rr.Code != http.StatusOK || rr.Body.String() != "hello:u1" {
		t.Fatalf("ok code=%d body=%q", rr.Code, rr.Body.String())
	}

	// RequirePermissions 注册的 Huma 路由也正常
	reqHuma := httptest.NewRequest(http.MethodGet, "/ping", nil)
	reqHuma.Header.Set("Authorization", "Bearer reader")
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqHuma)
	if rr.Code != http.StatusOK {
		t.Fatalf("huma code=%d", rr.Code)
	}
}

func TestHandleHTTPTenantRouteDescriberAndBackendFailure(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	errAuthDown := errorx.Define(errorx.Unavailable, "test.auth_down")
	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		Tenant: func(ctx huma.Context) string { return ctx.Header("X-Tenant") },
		Validate: func(_ context.Context, token string) (identity.Subject, error) {
			if token == "down" {
				return identity.Subject{}, errAuthDown.New()
			}
			return identity.Subject{Type: "user", ID: "u1", BoundTenant: "acme", Permissions: []string{"files:read"}}, nil
		},
		Accounts: identity.Accounts{"user": nil},
	})
	api.HandleHTTP(http.MethodGet, "/tenant-download", func(w http.ResponseWriter, r *http.Request, _ identity.Subject) error {
		_, _ = w.Write([]byte("tenant:" + identity.TenantFromContext(r.Context())))
		return nil
	}, "files:read")

	// 路由表记录了 AccessToken 和权限
	var found *httpx.Route
	for _, rt := range httpx.Routes(r) {
		if rt.Path == "/tenant-download" {
			found = &rt
			break
		}
	}
	if found == nil || found.Access != rest.AccessToken || !slices.Equal(found.Permissions, []string{"files:read"}) {
		t.Fatalf("unexpected route description: %+v", found)
	}

	// 同租户请求自动写入 identity.TenantFromContext
	reqOK := httptest.NewRequest(http.MethodGet, "/tenant-download", nil)
	reqOK.Header.Set("Authorization", "Bearer ok")
	reqOK.Header.Set("X-Tenant", "acme")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, reqOK)
	if rr.Code != http.StatusOK || rr.Body.String() != "tenant:acme" {
		t.Fatalf("tenant download code=%d body=%q", rr.Code, rr.Body.String())
	}

	// 跨租户被拒绝
	reqCross := httptest.NewRequest(http.MethodGet, "/tenant-download", nil)
	reqCross.Header.Set("Authorization", "Bearer ok")
	reqCross.Header.Set("X-Tenant", "other")
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqCross)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross tenant code=%d", rr.Code)
	}

	// 认证后端故障只记录一次日志与 span error，且返回 503
	ctx, span := tp.Tracer("test").Start(context.Background(), "call")
	reqFail := httptest.NewRequest(http.MethodGet, "/tenant-download", nil).WithContext(ctx)
	reqFail.Header.Set("Authorization", "Bearer down")
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, reqFail)
	span.End()
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("backend fail code=%d body=%s", rr.Code, rr.Body.String())
	}
	if count := strings.Count(logs.String(), "level=ERROR"); count != 1 {
		t.Fatalf("expected 1 error log, got %d:\n%s", count, logs.String())
	}
	spans := recorder.Ended()
	if len(spans) != 1 || len(spans[0].Events()) != 1 {
		t.Fatalf("expected 1 span error event, got %+v", spans)
	}

	// RequireToken(nil, ...) 直接 panic
	defer func() {
		if recover() == nil {
			t.Fatal("RequireToken(nil) should panic")
		}
	}()
	rest.RequireToken(nil, nil)
}
