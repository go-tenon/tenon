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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-chi/chi/v5"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/fileapi"
	"github.com/go-tenon/tenon/v2/filesystem/local"
	s3disk "github.com/go-tenon/tenon/v2/filesystem/s3"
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

	// 本地磁盘调用 POST /files/prepare 直接返回 422 filesystem.direct_upload_unsupported 且不写入数据库记录
	prepReq := httptest.NewRequest(http.MethodPost, "/files/prepare", bytes.NewBufferString(`{"filename":"a.png","content_type":"image/png","size":10}`))
	prepReq.Header.Set("Authorization", "Bearer tok")
	prepReq.Header.Set("Content-Type", "application/json")
	prepRec := httptest.NewRecorder()
	r.ServeHTTP(prepRec, prepReq)
	if prepRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("local prepare status=%d body=%s, want 422", prepRec.Code, prepRec.Body.String())
	}
	if !bytes.Contains(prepRec.Body.Bytes(), []byte("filesystem.direct_upload_unsupported")) {
		t.Fatalf("local prepare body=%s, want direct_upload_unsupported", prepRec.Body.String())
	}
	count, err := db.NewSelect().Table("files").Count(ctx)
	if err != nil || count != 1 {
		t.Fatalf("local prepare should not insert row: count=%d err=%v", count, err)
	}
}

func TestFileAPIDirectUploadSingleAndMultipart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := dbtest.Open(t, filesystem.Migrations())

	server := httptest.NewServer(gofakes3.New(s3mem.New()).Server())
	t.Cleanup(server.Close)
	s3c := awss3.New(awss3.Options{
		BaseEndpoint: aws.String(server.URL), Region: "us-east-1", UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""), RetryMaxAttempts: 1,
	})
	if _, err := s3c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("uploads")}); err != nil {
		t.Fatal(err)
	}
	disk, err := s3disk.Open(ctx, filesystem.S3Config{
		Bucket: "uploads", Region: "us-east-1", Endpoint: server.URL, PathStyle: true,
		AccessKey: "k", SecretKey: "s", PublicURL: "https://cdn.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	var cfg filesystem.Config
	cfg.SetDefaults()
	cfg.DefaultDisk = "s3"
	files, err := filesystem.New(db, cfg, map[string]filesystem.Disk{"s3": disk})
	if err != nil {
		t.Fatal(err)
	}

	alice := identity.Subject{ID: "u1", Type: "user"}
	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Accounts: identity.Accounts{"user": nil},
		Validate: func(context.Context, string) (identity.Subject, error) { return alice, nil },
	})
	fileapi.Register(api, api.RequireToken(), files, 64*filesystem.MiB, fileapi.UploadOptions{
		Validate: func(_ context.Context, _ string, ct string, size int64) error {
			if ct == "image/png" && size > 1024 {
				return filesystem.ErrNotAccepted
			}
			return nil
		},
	})

	callJSON := func(method, path string, payload any) *httptest.ResponseRecorder {
		var body bytes.Buffer
		if payload != nil {
			if err := json.NewEncoder(&body).Encode(payload); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &body)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 活跃脚本和自定义 Validate 规则在 Prepare 阶段即拦截
	if rec := callJSON(http.MethodPost, "/files/prepare", map[string]any{"filename": "xss.svg", "content_type": "image/svg+xml", "size": 12}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("svg prepare status=%d body=%s, want 422", rec.Code, rec.Body.String())
	}
	if rec := callJSON(http.MethodPost, "/files/prepare", map[string]any{"filename": "big.png", "content_type": "image/png", "size": 2048}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("oversized png prepare status=%d body=%s, want 422", rec.Code, rec.Body.String())
	}

	// 1. 单次预签名 PUT 直传 + Confirm
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x0cIDATx\x9cc`\x00\x00\x00\x02\x00\x01H\xaf\xa4q\x00\x00\x00\x00IEND\xaeB`\x82")
	prepRec := callJSON(http.MethodPost, "/files/prepare", map[string]any{"filename": "avatar.png", "content_type": "image/png", "size": len(png)})
	if prepRec.Code != http.StatusCreated {
		t.Fatalf("prepare status=%d body=%s", prepRec.Code, prepRec.Body.String())
	}
	var prepared filesystem.File
	if err := json.Unmarshal(prepRec.Body.Bytes(), &prepared); err != nil {
		t.Fatal(err)
	}
	signRec := callJSON(http.MethodPost, "/files/"+prepared.ID.String()+"/sign", nil)
	if signRec.Code != http.StatusOK {
		t.Fatalf("sign status=%d body=%s", signRec.Code, signRec.Body.String())
	}
	var signed filesystem.SignedRequest
	if err := json.Unmarshal(signRec.Body.Bytes(), &signed); err != nil {
		t.Fatal(err)
	}
	putReq, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, bytes.NewReader(png))
	if err != nil {
		t.Fatal(err)
	}
	putReq.Header = signed.Headers.Clone()
	putReq.ContentLength = int64(len(png))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("direct put err=%v resp=%v", err, putResp)
	}
	_ = putResp.Body.Close()

	confirmed, err := files.Confirm(ctx, alice, prepared.ID, filesystem.Accept{Types: []string{"image/png"}, MaxSize: filesystem.MiB})
	if err != nil || confirmed.URL == "" || confirmed.Meta.Width != 1 || confirmed.Meta.Height != 1 {
		t.Fatalf("confirm = %+v err=%v", confirmed, err)
	}

	// 2. 分片上传会话创建、签名、合并与中止链路
	data := bytes.Repeat([]byte("a"), 17<<20)
	mpPrep := callJSON(http.MethodPost, "/files/prepare", map[string]any{"filename": "clip.txt", "content_type": "text/plain", "size": len(data)})
	if mpPrep.Code != http.StatusCreated {
		t.Fatalf("mp prepare status=%d body=%s", mpPrep.Code, mpPrep.Body.String())
	}
	var mpFile filesystem.File
	if err := json.Unmarshal(mpPrep.Body.Bytes(), &mpFile); err != nil {
		t.Fatal(err)
	}
	createRec := callJSON(http.MethodPost, "/files/"+mpFile.ID.String()+"/multipart", nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create multipart status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var session filesystem.Multipart
	if err := json.Unmarshal(createRec.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if session.PartCount != 2 {
		t.Fatalf("part_count=%d, want 2", session.PartCount)
	}
	var parts []filesystem.Part
	for n := int32(1); int(n) <= session.PartCount; n++ {
		spRec := callJSON(http.MethodPost, "/files/"+mpFile.ID.String()+"/multipart/"+session.UploadID+"/parts/"+string(rune('0'+n))+"/sign", nil)
		if spRec.Code != http.StatusOK {
			t.Fatalf("sign part %d status=%d body=%s", n, spRec.Code, spRec.Body.String())
		}
		var partSigned filesystem.SignedRequest
		if err := json.Unmarshal(spRec.Body.Bytes(), &partSigned); err != nil {
			t.Fatal(err)
		}
		start := int64(n-1) * session.PartSize
		end := min(start+session.PartSize, int64(len(data)))
		chunk := data[start:end]
		req, err := http.NewRequestWithContext(ctx, partSigned.Method, partSigned.URL, bytes.NewReader(chunk))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = partSigned.Headers.Clone()
		req.ContentLength = int64(len(chunk))
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("put part %d err=%v resp=%v", n, err, resp)
		}
		_ = resp.Body.Close()
		parts = append(parts, filesystem.Part{Number: n, ETag: resp.Header.Get("ETag")})
	}
	compRec := callJSON(http.MethodPost, "/files/"+mpFile.ID.String()+"/multipart/"+session.UploadID+"/complete", map[string]any{"parts": parts})
	if compRec.Code != http.StatusOK {
		t.Fatalf("complete multipart status=%d body=%s", compRec.Code, compRec.Body.String())
	}
	if _, err := files.Confirm(ctx, alice, mpFile.ID, filesystem.Accept{Types: []string{"text/plain"}}); err != nil {
		t.Fatalf("confirm multipart: %v", err)
	}

	// 3. 中止分片上传返回 204
	abortPrep := callJSON(http.MethodPost, "/files/prepare", map[string]any{"filename": "drop.txt", "content_type": "text/plain", "size": 100})
	var abortFile filesystem.File
	_ = json.Unmarshal(abortPrep.Body.Bytes(), &abortFile)
	abortCreate := callJSON(http.MethodPost, "/files/"+abortFile.ID.String()+"/multipart", nil)
	var abortSession filesystem.Multipart
	_ = json.Unmarshal(abortCreate.Body.Bytes(), &abortSession)
	abortRec := callJSON(http.MethodDelete, "/files/"+abortFile.ID.String()+"/multipart/"+abortSession.UploadID, nil)
	if abortRec.Code != http.StatusNoContent {
		t.Fatalf("abort status=%d body=%s, want 204", abortRec.Code, abortRec.Body.String())
	}
}
