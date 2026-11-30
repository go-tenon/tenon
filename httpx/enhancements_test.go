package httpx_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/identity"
)

func TestClientIPContextAndProxy(t *testing.T) {
	t.Parallel()

	// 默认配置信任同机回环反向代理（127.0.0.1 / ::1），但不信任公网直连伪造的 XFF。
	var gotDirect string
	var gotClient identity.Client
	hDirect := httpx.ClientIP(httpx.DefaultClientIPConfig())(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotDirect = httpx.ClientIPFromContext(r.Context())
		gotClient = identity.ClientFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.7:4321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("User-Agent", "TenonBrowser/1.0")
	hDirect.ServeHTTP(httptest.NewRecorder(), req)
	if gotDirect != "198.51.100.7" || gotClient != (identity.Client{IP: "198.51.100.7", UserAgent: "TenonBrowser/1.0"}) {
		t.Fatalf("gotDirect = %q, gotClient = %+v", gotDirect, gotClient)
	}
	reqLoopback := httptest.NewRequest(http.MethodGet, "/", nil)
	reqLoopback.RemoteAddr = "127.0.0.1:4321"
	reqLoopback.Header.Set("X-Forwarded-For", "203.0.113.42")
	hDirect.ServeHTTP(httptest.NewRecorder(), reqLoopback)
	if gotDirect != "203.0.113.42" {
		t.Fatalf("loopback proxy gotDirect = %q, want 203.0.113.42", gotDirect)
	}

	// 有可信代理时先解析 XFF 再写入 context
	var gotProxy, gotAddr string
	hProxy := httpx.ClientIP(httpx.ClientIPConfig{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			gotProxy = httpx.ClientIPFromContext(r.Context())
			gotAddr = r.RemoteAddr
		}),
	)
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "10.0.0.1:8080"
	req2.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.2")
	hProxy.ServeHTTP(httptest.NewRecorder(), req2)
	if gotProxy != "203.0.113.9" || gotAddr != "203.0.113.9" {
		t.Fatalf("gotProxy=%q gotAddr=%q", gotProxy, gotAddr)
	}
}

func TestTimeoutFor(t *testing.T) {
	t.Parallel()
	mw := httpx.TimeoutFor(httpx.TimeoutConfig{Duration: 20 * time.Millisecond}, func(r *http.Request) time.Duration {
		if strings.HasSuffix(r.URL.Path, "/slow") {
			return 200 * time.Millisecond
		}
		return 0
	})
	var fastErr, slowErr error
	h := mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(60 * time.Millisecond):
		case <-r.Context().Done():
		}
		if strings.HasSuffix(r.URL.Path, "/slow") {
			slowErr = r.Context().Err()
		} else {
			fastErr = r.Context().Err()
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/fast", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/slow", nil))
	if fastErr == nil {
		t.Fatal("expected fast route to time out")
	}
	if slowErr != nil {
		t.Fatalf("expected slow route to succeed, got %v", slowErr)
	}
}

func TestWriteError(t *testing.T) {
	t.Parallel()
	errLimit := errorx.Define(errorx.ResourceExhausted, "test.rate_limited")

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/items", nil)
	httpx.WriteError(rr, req, errLimit.New(
		errorx.Field("email"),
		errorx.RetryAfter(12*time.Second),
		errorx.Public("limit", 5),
	))
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", rr.Code)
	}
	if rr.Header().Get("Retry-After") != "12" {
		t.Fatalf("Retry-After = %q", rr.Header().Get("Retry-After"))
	}
	if !strings.Contains(rr.Header().Get("Content-Type"), "application/problem+json") {
		t.Fatalf("Content-Type = %q", rr.Header().Get("Content-Type"))
	}
	var payload struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
		Errors []struct {
			Code     string `json:"code"`
			Location string `json:"location"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Code != "test.rate_limited" || len(payload.Errors) != 1 || payload.Errors[0].Location != "body.email" {
		t.Fatalf("unexpected payload: %+v", payload)
	}

	// huma.StatusError 原样保留状态码
	rr2 := httptest.NewRecorder()
	httpx.WriteError(rr2, req, huma.Error403Forbidden("forbidden"))
	if rr2.Code != http.StatusForbidden {
		t.Fatalf("huma status = %d", rr2.Code)
	}
}
