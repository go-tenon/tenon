package filesystem_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
)

func TestUploadRejectActive(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()

	// 拦截 HTML/SVG/JS 与伪装成 png 扩展名但正文为 <svg> 的脚本载荷
	for _, tc := range []struct {
		name string
		mime string
		body string
	}{
		{"evil.html", "text/html", "<html><script>alert(1)</script></html>"},
		{"icon.svg", "image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg"></svg>`},
		{"sneaky.png", "image/png", `<svg onload="alert(1)">`},
		{"app.js", "application/octet-stream", "console.log(1)"},
	} {
		_, err := e.svc.Upload(ctx, alice, filesystem.FileInput{
			Filename:     tc.name,
			ContentType:  tc.mime,
			Size:         int64(len(tc.body)),
			RejectActive: true,
		}, strings.NewReader(tc.body))
		if !errors.Is(err, filesystem.ErrNotAccepted) {
			t.Fatalf("%s: err=%v, want ErrNotAccepted", tc.name, err)
		}
	}

	// 合法纯文本正常上传且完整写入内容
	payload := "hello world"
	f, err := e.svc.Upload(ctx, alice, filesystem.FileInput{
		Filename:     "note.txt",
		ContentType:  "text/plain",
		Size:         int64(len(payload)),
		RejectActive: true,
	}, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("safe upload err=%v", err)
	}
	rc, _, err := e.svc.Open(ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	got, _ := io.ReadAll(rc)
	if string(got) != payload {
		t.Fatalf("content=%q, want %q", got, payload)
	}
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestServiceReplaceAndURL(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	rule := filesystem.Accept{Types: []string{"image/png"}, MaxSize: filesystem.MiB}
	raw := tinyPNG(t)

	f1, err := e.svc.Upload(ctx, alice, filesystem.FileInput{
		Filename: "a.png", ContentType: "image/png", Size: int64(len(raw)),
	}, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	f2, err := e.svc.Upload(ctx, alice, filesystem.FileInput{
		Filename: "b.png", ContentType: "image/png", Size: int64(len(raw)),
	}, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}

	// 非法 UUID 绑定到字段 avatar_file_id
	if _, err := e.svc.Replace(ctx, alice, "avatar_file_id", rule, nil, "not-uuid"); !errors.Is(err, filesystem.ErrNotFound) || errorx.FieldOf(err) != "avatar_file_id" {
		t.Fatalf("invalid uuid err=%v field=%q", err, errorx.FieldOf(err))
	}

	// 首次设置
	id1, err := e.svc.Replace(ctx, alice, "avatar_file_id", rule, nil, f1.ID.String())
	if err != nil || id1 == nil || *id1 != f1.ID {
		t.Fatalf("set first: id=%v err=%v", id1, err)
	}
	u, err := e.svc.URL(ctx, id1)
	if err != nil || u == "" {
		t.Fatalf("url=%q err=%v", u, err)
	}
	if emptyU, err := e.svc.URL(ctx, nil); err != nil || emptyU != "" {
		t.Fatalf("nil url=%q err=%v", emptyU, err)
	}

	// 替换并删除旧文件
	id2, err := e.svc.Replace(ctx, alice, "avatar_file_id", rule, id1, f2.ID.String())
	if err != nil || id2 == nil || *id2 != f2.ID {
		t.Fatalf("replace: id=%v err=%v", id2, err)
	}
	if _, err := e.svc.Get(ctx, f1.ID); !errors.Is(err, filesystem.ErrNotFound) {
		t.Fatalf("old file should be deleted, got %v", err)
	}

	// 清空并删除当前文件
	idNil, err := e.svc.Replace(ctx, alice, "avatar_file_id", rule, id2, "")
	if err != nil || idNil != nil {
		t.Fatalf("clear: id=%v err=%v", idNil, err)
	}
	if _, err := e.svc.Get(ctx, uuid.UUID(f2.ID)); !errors.Is(err, filesystem.ErrNotFound) {
		t.Fatalf("cleared file should be deleted, got %v", err)
	}
}

func TestConfigMediaOrigins(t *testing.T) {
	t.Parallel()
	cfg := filesystem.Config{
		Disks: filesystem.DisksConfig{
			Local:     filesystem.LocalConfig{Root: "files", PublicURL: "https://files.example.com/storage"},
			S3:        filesystem.S3Config{Bucket: "pub", Region: "ap-southeast-1", PublicURL: "https://cdn.example.com/assets"},
			S3Private: filesystem.S3Config{Bucket: "priv", Region: "us-east-1", Endpoint: "https://minio.local:9000", Private: true},
		},
	}
	got := cfg.MediaOrigins()
	want := []string{"https://files.example.com", "https://cdn.example.com", "https://minio.local:9000"}
	if !slices.Equal(got, want) {
		t.Fatalf("MediaOrigins=%v, want %v", got, want)
	}
	awsS3 := filesystem.S3Config{Bucket: "my-bucket", Region: "eu-west-1"}
	if o := awsS3.MediaOrigin(); o != "https://my-bucket.s3.eu-west-1.amazonaws.com" {
		t.Fatalf("AWS MediaOrigin=%q", o)
	}
	if o := awsS3.UploadOrigin(); o != "https://my-bucket.s3.eu-west-1.amazonaws.com" {
		t.Fatalf("AWS UploadOrigin=%q", o)
	}
	awsPathStyle := filesystem.S3Config{Bucket: "my-bucket", Region: "ap-southeast-1", PathStyle: true}
	if o := awsPathStyle.UploadOrigin(); o != "https://s3.ap-southeast-1.amazonaws.com" {
		t.Fatalf("AWS PathStyle UploadOrigin=%q", o)
	}
	r2Virtual := filesystem.S3Config{Bucket: "media", Endpoint: "https://acct.r2.cloudflarestorage.com", PublicURL: "https://cdn.example.com"}
	if o := r2Virtual.UploadOrigin(); o != "https://media.acct.r2.cloudflarestorage.com" {
		t.Fatalf("R2 virtual UploadOrigin=%q", o)
	}
	minioPath := filesystem.S3Config{Bucket: "media", Endpoint: "https://minio.local:9000", PathStyle: true}
	if o := minioPath.UploadOrigin(); o != "https://minio.local:9000" {
		t.Fatalf("MinIO path-style UploadOrigin=%q", o)
	}
	gotUpload := cfg.UploadOrigins()
	wantUpload := []string{"https://pub.s3.ap-southeast-1.amazonaws.com", "https://priv.minio.local:9000"}
	if !slices.Equal(gotUpload, wantUpload) {
		t.Fatalf("UploadOrigins=%v, want %v", gotUpload, wantUpload)
	}
}
