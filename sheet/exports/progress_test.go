package exports_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/sheet"
	"github.com/go-tenon/tenon/v2/sheet/exports"
)

func TestProgressSSEAndBroadcastSaved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })

	exp := e.start(t, sheet.CSV)
	if got, want := operation.Topic(exp.ID), "operation:"+exp.ID.String(); got != want {
		t.Fatalf("operation.Topic = %q, want %q", got, want)
	}
	if got := exports.BroadcastSaved(nil); got != nil {
		t.Fatal("BroadcastSaved(nil) should return nil")
	}

	if err := e.exports.Process(ctx, exp.ID, rows(1), exports.BroadcastSaved(hub)); err != nil {
		t.Fatal(err)
	}

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(identity.WithTenant(req.Context(), alice.Tenant)))
		})
	})
	api := rest.New(r, rest.Options{
		Accounts: identity.Accounts{"user": nil},
		Validate: func(_ context.Context, _ string) (identity.Subject, error) {
			return alice, nil
		},
	})
	type progressIn struct {
		ID uuid.UUID `path:"id"`
	}
	op := huma.Operation{
		OperationID: "export-progress",
		Method:      http.MethodGet,
		Path:        "/exports/{id}/progress",
	}
	api.RequireToken()(&op)
	rest.RegisterSSE(api, op, map[string]any{"progress": exports.Progress{}}, func(ctx context.Context, in *progressIn) (*huma.StreamResponse, error) {
		return e.exports.ProgressSSE(ctx, hub, alice, in.ID, exports.ProgressOptions{
			Format: func(ctx context.Context, exp *exports.Export) exports.Progress {
				p := exp.Progress(ctx)
				p.URL = "/custom/" + exp.ID.String()
				return p
			},
		})
	})

	srv := httptest.NewServer(api.Handler())
	defer srv.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/exports/"+exp.ID.String()+"/progress", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, string(rawBody))
	}
	body := string(rawBody)
	if !strings.Contains(body, "event: progress") || !strings.Contains(body, "/custom/"+exp.ID.String()) {
		t.Fatalf("unexpected SSE body: %s", body)
	}

	// 非发起人访问 ProgressSSE 立即返回错误。
	if _, err := e.exports.ProgressSSE(ctx, hub, bob, exp.ID); err == nil {
		t.Fatal("expected error when non-owner requests ProgressSSE")
	}

	// hub 为 nil 时完成后的导出也能单次输出并结束。
	if _, err := e.exports.ProgressSSE(ctx, nil, alice, exp.ID); err != nil {
		t.Fatalf("ProgressSSE with nil hub: %v", err)
	}
}
