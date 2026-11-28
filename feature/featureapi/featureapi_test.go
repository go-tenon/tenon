package featureapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/feature"
	"github.com/go-tenon/tenon/v2/feature/featureapi"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
)

func TestFeatureAPICRUDAndModes(t *testing.T) {
	t.Parallel()
	db := dbtest.Open(t, feature.Migrations(), activity.Migrations())
	flagA := feature.Flag{
		Name:        "ai.chat",
		Description: "AI 对话",
		ByTenant:    true,
		Default:     func(context.Context, identity.Subject) bool { return false },
	}
	store := feature.NewStore(db, feature.Catalog{flagA})

	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Accounts: identity.Accounts{"admin": nil},
		Validate: func(context.Context, string) (identity.Subject, error) {
			return identity.Subject{ID: "a1", Type: "admin", Permissions: []string{"features:manage"}}, nil
		},
	})
	featureapi.Register(api, api.RequireToken("features:manage"), db, store, featureapi.Options{
		RecordActivity: true,
		LookupTenants: func(_ context.Context, ids []string) (map[string]featureapi.TenantInfo, error) {
			out := map[string]featureapi.TenantInfo{}
			for _, id := range ids {
				if id == "t1" {
					out[id] = featureapi.TenantInfo{Name: "Acme", Slug: "acme"}
				}
			}
			return out, nil
		},
	})

	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer tok")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 设置 force_off 与 tenant 覆盖
	if rec := do(http.MethodPut, "/features/ai.chat", map[string]any{"scope": "everyone", "mode": "force_off"}); rec.Code != http.StatusOK {
		t.Fatalf("put force_off status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/features/ai.chat", map[string]any{"scope": "tenant", "tenant_id": "t1", "mode": "on"}); rec.Code != http.StatusOK {
		t.Fatalf("put tenant override status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 列表包含全员规则与租户覆盖名称
	rec := do(http.MethodGet, "/features", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Items []featureapi.FlagDTO `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Items) != 1 || listed.Items[0].Everyone == nil || listed.Items[0].Everyone.Mode != featureapi.ModeForceOff {
		t.Fatalf("unexpected list response: %+v", listed.Items)
	}
	if len(listed.Items[0].Overrides) != 1 || listed.Items[0].Overrides[0].TenantSlug != "acme" {
		t.Fatalf("unexpected overrides: %+v", listed.Items[0].Overrides)
	}

	// 缺少 tenant_id 返回 422
	if rec := do(http.MethodPut, "/features/ai.chat", map[string]any{"scope": "tenant", "mode": "on"}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing tenant_id status=%d, want 422", rec.Code)
	}

	// 未知开关返回 404
	if rec := do(http.MethodPut, "/features/unknown.flag", map[string]any{"scope": "everyone", "mode": "on"}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown flag status=%d, want 404", rec.Code)
	}

	// 清除规则并验证操作日志已记录
	if rec := do(http.MethodDelete, "/features/ai.chat?scope=everyone", nil); rec.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	logs, err := activity.List(context.Background(), db, activity.Query{TargetType: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	if logs.Total != 3 {
		t.Fatalf("activity total = %d, want 3", logs.Total)
	}
}
