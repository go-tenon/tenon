package s3_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	"github.com/go-tenon/tenon/v2/filesystem"
	s3disk "github.com/go-tenon/tenon/v2/filesystem/s3"
)

// newFakeDisk 通过真实 SDK 连接内存 S3 服务。
func newFakeDisk(t *testing.T) *s3disk.Disk {
	t.Helper()
	server := httptest.NewServer(gofakes3.New(s3mem.New()).Server())
	t.Cleanup(server.Close)
	client := awss3.New(awss3.Options{
		BaseEndpoint: aws.String(server.URL), Region: "us-east-1", UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""), RetryMaxAttempts: 1,
	})
	if _, err := client.CreateBucket(context.Background(), &awss3.CreateBucketInput{Bucket: aws.String("test")}); err != nil {
		t.Fatal(err)
	}
	disk, err := s3disk.Open(context.Background(), filesystem.S3Config{
		Bucket: "test", Region: "us-east-1", Endpoint: server.URL, PathStyle: true,
		AccessKey: "k", SecretKey: "s", PublicURL: "https://cdn.example.com/",
	})
	if err != nil {
		t.Fatal(err)
	}
	return disk
}

func read(t *testing.T, disk *s3disk.Disk, key string) []byte {
	t.Helper()
	body, err := disk.Open(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPutSmallAndLarge(t *testing.T) {
	ctx := context.Background()
	disk := newFakeDisk(t)
	if err := disk.Put(ctx, "a/small.txt", "text/plain", strings.NewReader("hello"), 5); err != nil {
		t.Fatal(err)
	}
	if got := read(t, disk, "a/small.txt"); string(got) != "hello" {
		t.Fatalf("small = %q", got)
	}
	// OpenRange 按字节区间读取前缀，不拉取完整对象。
	rc, err := disk.OpenRange(ctx, "a/small.txt", 0, 3)
	if err != nil {
		t.Fatalf("open range: %v", err)
	}
	head, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(head) != "hel" {
		t.Fatalf("open range got=%q err=%v, want hel", head, err)
	}
	// 超过一片缓冲，走分片上传；用 HalfReader 模拟不可 seek 的慢速正文。
	large := bytes.Repeat([]byte("0123456789abcdef"), (40<<20)/16+3)
	if err := disk.Put(ctx, "a/large.bin", "", iotest.HalfReader(bytes.NewReader(large)), int64(len(large))); err != nil {
		t.Fatal(err)
	}
	if got := read(t, disk, "a/large.bin"); !bytes.Equal(got, large) {
		t.Fatalf("large mismatch: %d bytes", len(got))
	}
	if info, err := disk.Stat(ctx, "a/large.bin"); err != nil || info.Size != int64(len(large)) {
		t.Fatalf("stat = %+v %v", info, err)
	}
	if err := disk.Put(ctx, "a/broken.bin", "", io.MultiReader(bytes.NewReader(large[:20<<20]), iotest.ErrReader(errors.New("boom"))), 40<<20); err == nil {
		t.Fatal("broken body accepted")
	}
	if _, err := disk.Stat(ctx, "a/broken.bin"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("broken object published: %v", err)
	}
	// 未知长度流式上传：小文件走单次 PUT，超一片走分片上传。
	if err := disk.Put(ctx, "a/unknown-small.txt", "text/plain", strings.NewReader("stream"), filesystem.UnknownSize); err != nil {
		t.Fatal(err)
	}
	if got := read(t, disk, "a/unknown-small.txt"); string(got) != "stream" {
		t.Fatalf("unknown-small = %q", got)
	}
	if err := disk.Put(ctx, "a/unknown-large.bin", "application/octet-stream", iotest.HalfReader(bytes.NewReader(large)), filesystem.UnknownSize); err != nil {
		t.Fatal(err)
	}
	if got := read(t, disk, "a/unknown-large.bin"); !bytes.Equal(got, large) {
		t.Fatalf("unknown-large mismatch: %d bytes", len(got))
	}
}

func TestStatDeleteURL(t *testing.T) {
	ctx := context.Background()
	disk := newFakeDisk(t)
	if _, err := disk.Stat(ctx, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat missing = %v", err)
	}
	if err := disk.Delete(ctx, "missing"); err != nil {
		t.Fatal(err)
	}
	if got := disk.URL("2026/11/a b.png"); got != "https://cdn.example.com/2026/11/a%20b.png" {
		t.Fatalf("URL = %s", got)
	}
}

func TestDirectUpload(t *testing.T) {
	ctx := context.Background()
	disk := newFakeDisk(t)
	send := func(req filesystem.SignedRequest, body []byte) string {
		t.Helper()
		if req.Headers.Get("Host") != "" || req.Headers.Get("Content-Length") != "" {
			t.Fatalf("restricted headers returned: %v", req.Headers)
		}
		r, err := http.NewRequest(req.Method, req.URL, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range req.Headers {
			r.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload status %d: %s", resp.StatusCode, msg)
		}
		return resp.Header.Get("ETag")
	}

	req, err := disk.SignPut(ctx, "put.txt", "text/plain", 3, 60e9)
	if err != nil {
		t.Fatal(err)
	}
	send(req, []byte("abc"))
	if got := read(t, disk, "put.txt"); string(got) != "abc" {
		t.Fatalf("put = %q", got)
	}

	id, err := disk.CreateMultipart(ctx, "multi.bin", "")
	if err != nil {
		t.Fatal(err)
	}
	first, second := bytes.Repeat([]byte{'a'}, 5<<20), []byte("tail")
	var parts []filesystem.Part
	for i, body := range [][]byte{first, second} {
		req, err := disk.SignPart(ctx, "multi.bin", id, int32(i+1), int64(len(body)), 60e9)
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, filesystem.Part{Number: int32(i + 1), ETag: send(req, body)})
	}
	if err := disk.CompleteMultipart(ctx, "multi.bin", id, parts); err != nil {
		t.Fatal(err)
	}
	if got := read(t, disk, "multi.bin"); !bytes.Equal(got, append(first, second...)) {
		t.Fatal("multipart content mismatch")
	}

	stale, err := disk.CreateMultipart(ctx, "stale.bin", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := disk.AbortAllMultipart(ctx, "stale.bin"); err != nil {
		t.Fatal(err)
	}
	if err := disk.CompleteMultipart(ctx, "stale.bin", stale, parts); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("aborted session still usable: %v", err)
	}
	if err := disk.AbortMultipart(ctx, "stale.bin", stale); err != nil {
		t.Fatalf("abort is not idempotent: %v", err)
	}
}

func TestOpenRequiresConfig(t *testing.T) {
	if _, err := s3disk.Open(context.Background(), filesystem.S3Config{}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("zero config = %v", err)
	}
	if _, err := s3disk.New(nil, "b", "https://x"); err == nil {
		t.Fatal("nil client accepted")
	}
}

func TestPrivateDiskAndSignGetWith(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(gofakes3.New(s3mem.New()).Server())
	t.Cleanup(server.Close)
	client := awss3.New(awss3.Options{
		BaseEndpoint: aws.String(server.URL), Region: "us-east-1", UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""), RetryMaxAttempts: 1,
	})
	if _, err := client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("priv")}); err != nil {
		t.Fatal(err)
	}
	disk, err := s3disk.Open(ctx, filesystem.S3Config{
		Bucket: "priv", Region: "us-east-1", Endpoint: server.URL, PathStyle: true,
		AccessKey: "k", SecretKey: "s", Private: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := disk.URL("a/secret.txt"); got != "" {
		t.Fatalf("private disk returned non-empty URL: %q", got)
	}
	if err := disk.Put(ctx, "a/secret.txt", "text/plain", strings.NewReader("secret"), 6); err != nil {
		t.Fatal(err)
	}
	req, err := disk.SignGetWith(ctx, "a/secret.txt", 60e9, filesystem.SignedGetOptions{
		ContentType:        "text/plain",
		ContentDisposition: `attachment; filename="secret.txt"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "secret" {
		t.Fatalf("presigned get = %d %q", resp.StatusCode, body)
	}
}

func TestActiveExtensionForcesAttachmentDisposition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	disk := newFakeDisk(t)

	// 客户端将 .html/.js 声明为 application/octet-stream 时，SignPut 仍应强制签名 Content-Disposition: attachment。
	for _, key := range []string{"2026/a.html", "2026/b.js", "2026/c.svg"} {
		req, err := disk.SignPut(ctx, key, "application/octet-stream", 5, 60e9)
		if err != nil {
			t.Fatalf("%s SignPut: %v", key, err)
		}
		if got := req.Headers.Get("Content-Disposition"); got != "attachment" {
			t.Fatalf("%s SignPut Content-Disposition = %q, want attachment", key, got)
		}
	}
	normalReq, err := disk.SignPut(ctx, "2026/clip.mp4", "video/mp4", 5, 60e9)
	if err != nil {
		t.Fatal(err)
	}
	if got := normalReq.Headers.Get("Content-Disposition"); got != "" {
		t.Fatalf("mp4 SignPut Content-Disposition = %q, want empty", got)
	}
}

// failAfterReader 读取 limit 字节后返回指定错误，用于验证分片上传在中途读错时立即中止并清理会话。
type failAfterReader struct {
	left int
	err  error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, r.err
	}
	n := min(len(p), r.left)
	for i := range n {
		p[i] = byte(i % 251)
	}
	r.left -= n
	return n, nil
}

func TestPutMultipartPipelineAndMidReadError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	disk := newFakeDisk(t)

	// 34 MiB 跨越 3 个 16 MiB 分片，验证流水线并发上传后的分片排序与内容完整性。
	payload := make([]byte, 34<<20)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	if err := disk.Put(ctx, "2026/video.mp4", "video/mp4", bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("3-part multipart put: %v", err)
	}
	rc, err := disk.Open(ctx, "2026/video.mp4")
	if err != nil {
		t.Fatalf("open 3-part object: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("3-part content mismatch: got %d bytes, want %d", len(got), len(payload))
	}

	// 读取超过第一片（17 MiB）后上游出错：Put 必须返回上游错误并中止分片，不发布对象。
	boom := errors.New("upstream reset")
	err = disk.Put(ctx, "2026/broken.mp4", "video/mp4", &failAfterReader{left: 17 << 20, err: boom}, filesystem.UnknownSize)
	if !errors.Is(err, boom) {
		t.Fatalf("mid-read error = %v, want %v", err, boom)
	}
	if _, statErr := disk.Stat(ctx, "2026/broken.mp4"); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("broken multipart object should not exist, stat err=%v", statErr)
	}
}
