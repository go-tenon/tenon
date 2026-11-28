package rest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/errorx"
	"github.com/go-tenon/tenon/httpx"
	"github.com/go-tenon/tenon/httpx/rest"
	"github.com/go-tenon/tenon/identity"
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
