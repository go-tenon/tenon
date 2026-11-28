package fileapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/fileapi"
	"github.com/go-tenon/tenon/v2/filesystem/local"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
)

func TestFileAPIUploadRejectsActiveAndReplaceOptional(t *testing.T) {
	t.Parallel()
	db := dbtest.Open(t, filesystem.Migrations())
	pubDisk, err := local.Open(filesystem.LocalConfig{Root: filepath.Join(t.TempDir(), "pub"), PublicURL: "/storage"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pubDisk.Close() })
	var cfg filesystem.Config
	cfg.SetDefaults()
	files, err := filesystem.New(db, cfg, map[string]filesystem.Disk{"local": pubDisk})
	if err != nil {
		t.Fatal(err)
	}

	alice := identity.Subject{ID: "u1", Type: "user"}
	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Accounts: identity.Accounts{"user": nil},
		Validate: func(context.Context, string) (identity.Subject, error) { return alice, nil },
	})
	fileapi.Register(api, api.RequireToken(), files, 2*filesystem.MiB)

	uploadReq := func(name, content string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		fw, err := w.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(content))
		_ = w.Close()
		req := httptest.NewRequest(http.MethodPost, "/files", &body)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", w.FormDataContentType())
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 活跃脚本 SVG 默认拦截
	if rec := uploadReq("xss.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("svg upload status=%d body=%s, want 422", rec.Code, rec.Body.String())
	}

	// 上传合法 PNG 并通过 ReplaceOptional 确认与替换
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x0cIDATx\x9cc`\x00\x00\x00\x02\x00\x01H\xaf\xa4q\x00\x00\x00\x00IEND\xaeB`\x82"
	rec := uploadReq("logo.png", png)
	if rec.Code != http.StatusCreated {
		t.Fatalf("png upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	var saved filesystem.File
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	accept := filesystem.Accept{Types: []string{"image/png"}, MaxSize: filesystem.MiB}
	id, err := fileapi.ReplaceOptional(ctx, db, files, alice, "logo_id", accept, nil, saved.ID.String())
	if err != nil || id == nil || *id != saved.ID {
		t.Fatalf("ReplaceOptional = %v err=%v", id, err)
	}
	u, err := fileapi.URL(ctx, files, id)
	if err != nil || u == "" {
		t.Fatalf("URL = %q err=%v", u, err)
	}

	// 非法 UUID 返回带字段的 ErrNotFound
	if _, err := fileapi.ReplaceOptional(ctx, db, files, alice, "logo_id", accept, id, "bad-uuid"); !errors.Is(err, filesystem.ErrNotFound) || errorx.FieldOf(err) != "logo_id" {
		t.Fatalf("bad uuid err=%v field=%s", err, errorx.FieldOf(err))
	}
}
