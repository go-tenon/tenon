// Package s3 把文件保存在 S3 兼容存储中，通过公开基址访问，并支持客户端直传。
package s3

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/cockroachdb/errors"
	"golang.org/x/sync/errgroup"

	"github.com/go-tenon/tenon/v2/filesystem"
)

const (
	// uploadPartSize 是服务端 Put 的分片缓冲大小，大于它的正文按分片上传。
	uploadPartSize = 16 << 20
	// multipartUploadConcurrency 是服务端分片上传的流水线并发度，让上游读取与 S3 上传重叠并把缓冲内存上限控制在 32 MiB。
	multipartUploadConcurrency = 2
)

// Disk 是 S3 磁盘，实现 filesystem.Disk 和 filesystem.DirectUploader。
type Disk struct {
	client    *awss3.Client
	presigner *awss3.PresignClient
	bucket    string
	baseURL   string
}

var (
	_ filesystem.Disk               = (*Disk)(nil)
	_ filesystem.RangeOpener        = (*Disk)(nil)
	_ filesystem.DirectUploader     = (*Disk)(nil)
	_ filesystem.SignGetter         = (*Disk)(nil)
	_ filesystem.ResponseSignGetter = (*Disk)(nil)
)

// Open 按 filesystem.disks.s3 配置创建客户端并检查桶可访问。桶和公开访问策略由运维预先配置。
func Open(ctx context.Context, cfg filesystem.S3Config) (*Disk, error) {
	if cfg.IsZero() {
		return nil, errors.New("s3: disk is not configured")
	}
	if err := cfg.Validate(); err != nil {
		return nil, errors.Wrap(err, "s3")
	}
	var opts []func(*awsconfig.LoadOptions) error
	if cfg.Region != "" {
		opts = append(opts, awsconfig.WithRegion(cfg.Region))
	}
	if cfg.AccessKey != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, errors.Wrap(err, "s3: load config")
	}
	if awsCfg.Region == "" {
		return nil, errors.New("s3: region is required")
	}
	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.PathStyle
		// 只在必需时计算校验和，预签名请求只需原样上传。
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
	if _, err := client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		return nil, errors.Wrap(err, "s3: head bucket")
	}
	if cfg.Private {
		return NewPrivate(client, cfg.Bucket)
	}
	return New(client, cfg.Bucket, cfg.PublicURL)
}

// New 使用应用自己创建的客户端创建公开访问的 S3 磁盘，不访问网络。
func New(client *awss3.Client, bucket, publicURL string) (*Disk, error) {
	if client == nil {
		return nil, errors.New("s3: client is required")
	}
	if err := (filesystem.S3Config{Bucket: bucket, PublicURL: publicURL}).Validate(); err != nil {
		return nil, errors.Wrap(err, "s3")
	}
	return &Disk{client: client, presigner: awss3.NewPresignClient(client), bucket: bucket, baseURL: strings.TrimRight(publicURL, "/")}, nil
}

// NewPrivate 使用应用自己创建的客户端创建私有 S3 磁盘（URL 返回空字符串，通过预签名或服务端转发访问），不访问网络。
func NewPrivate(client *awss3.Client, bucket string) (*Disk, error) {
	if client == nil {
		return nil, errors.New("s3: client is required")
	}
	if err := (filesystem.S3Config{Bucket: bucket, Private: true}).Validate(); err != nil {
		return nil, errors.Wrap(err, "s3")
	}
	return &Disk{client: client, presigner: awss3.NewPresignClient(client), bucket: bucket}, nil
}

// Client 返回原生客户端，供应用使用未封装的 S3 能力。
func (d *Disk) Client() *awss3.Client { return d.client }

// URL 返回对象的公开地址；私有磁盘始终返回空字符串。
func (d *Disk) URL(key string) string {
	if d.baseURL == "" {
		return ""
	}
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return d.baseURL + "/" + strings.Join(parts, "/")
}

// Put 流式上传：不超过一片时单次 PUT，否则逐片缓冲上传，内存占用不超过一片；size 小于 0 表示未知长度。
// 读取正文失败时中止分片会话，不发布部分对象。
func (d *Disk) Put(ctx context.Context, key, contentType string, body io.Reader, size int64) error {
	bufSize := int64(uploadPartSize)
	if size >= 0 && size < bufSize {
		bufSize = size
	}
	buf := make([]byte, bufSize+1)
	n, err := io.ReadFull(body, buf)
	if !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return d.putMultipart(ctx, key, contentType, buf[:n], body)
	}
	_, err = d.client.PutObject(ctx, &awss3.PutObjectInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), Body: bytes.NewReader(buf[:n]),
		ContentLength: aws.Int64(int64(n)), ContentType: optional(contentType),
		ContentDisposition: activeDisposition(key, contentType),
	})
	return wrap("put object", err)
}

// putMultipart 用有界流水线并发分片上传写入对象：first 是已经读出的第一片，其余从 rest 读取；
// 固定复用 multipartUploadConcurrency 块 16 MiB 缓冲让上游读流与 S3 上传并行重叠，失败时取消分片会话。
func (d *Disk) putMultipart(ctx context.Context, key, contentType string, first []byte, rest io.Reader) (err error) {
	uploadID, err := d.CreateMultipart(ctx, key, contentType)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, d.AbortMultipart(context.WithoutCancel(ctx), key, uploadID))
		}
	}()

	// first 比一片多读了一个字节，先拷贝尾字节接回剩余正文，再把 first[:uploadPartSize] 复用为首块缓冲。
	extra := append([]byte(nil), first[uploadPartSize:]...)
	body := io.MultiReader(bytes.NewReader(extra), rest)

	bufPool := make(chan []byte, multipartUploadConcurrency)
	for i := 1; i < multipartUploadConcurrency; i++ {
		bufPool <- make([]byte, uploadPartSize)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, gctx := errgroup.WithContext(runCtx)
	var mu sync.Mutex
	var parts []filesystem.Part

	submit := func(partNum int32, buf []byte, n int) {
		g.Go(func() error {
			defer func() { bufPool <- buf }()
			out, upErr := d.client.UploadPart(gctx, &awss3.UploadPartInput{
				Bucket: aws.String(d.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
				PartNumber: aws.Int32(partNum), Body: bytes.NewReader(buf[:n]), ContentLength: aws.Int64(int64(n)),
			})
			if upErr != nil {
				return wrap("upload part", upErr)
			}
			mu.Lock()
			parts = append(parts, filesystem.Part{Number: partNum, ETag: aws.ToString(out.ETag)})
			mu.Unlock()
			return nil
		})
	}

	// 立即投递第一片，同时并发读取后续分片。
	submit(1, first[:uploadPartSize], uploadPartSize)

	var readErr error
	for number := int32(2); ; number++ {
		var buf []byte
		select {
		case buf = <-bufPool:
		case <-gctx.Done():
			readErr = gctx.Err()
		}
		if readErr != nil {
			break
		}
		n, rerr := io.ReadFull(body, buf)
		if n == 0 && errors.Is(rerr, io.EOF) {
			bufPool <- buf
			break
		}
		if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			bufPool <- buf
			readErr = rerr
			cancel()
			break
		}
		submit(number, buf, n)
		if errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
	}

	waitErr := g.Wait()
	if waitErr != nil {
		if readErr != nil && !errors.Is(readErr, context.Canceled) {
			return readErr
		}
		return waitErr
	}
	if readErr != nil {
		return readErr
	}
	slices.SortFunc(parts, func(a, b filesystem.Part) int { return cmp.Compare(a.Number, b.Number) })
	return d.CompleteMultipart(ctx, key, uploadID, parts)
}

// Open 返回对象正文，调用方负责关闭。
func (d *Disk) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := d.client.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String(d.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, wrap("get object", err)
	}
	return out.Body, nil
}

// OpenRange 按字节区间 [offset, offset+length-1] 读取对象内容，调用方负责关闭。
func (d *Disk) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return d.Open(ctx, key)
	}
	rangeHeader := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	out, err := d.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), Range: aws.String(rangeHeader),
	})
	if err != nil {
		return nil, wrap("get object range", err)
	}
	return out.Body, nil
}

// Stat 返回对象大小。
func (d *Disk) Stat(ctx context.Context, key string) (filesystem.Object, error) {
	out, err := d.client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(d.bucket), Key: aws.String(key)})
	if err != nil {
		return filesystem.Object{}, wrap("head object", err)
	}
	return filesystem.Object{Size: aws.ToInt64(out.ContentLength)}, nil
}

// Delete 删除对象，不存在视为成功。
func (d *Disk) Delete(ctx context.Context, key string) error {
	_, err := d.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(d.bucket), Key: aws.String(key)})
	if errors.Is(wrap("", err), fs.ErrNotExist) {
		return nil
	}
	return wrap("delete object", err)
}

// SignGet 签发限时读取地址，供私有对象按需授权下载。
func (d *Disk) SignGet(ctx context.Context, key string, ttl time.Duration) (filesystem.SignedRequest, error) {
	return d.SignGetWith(ctx, key, ttl, filesystem.SignedGetOptions{})
}

// SignGetWith 签发限时读取地址并可覆写响应头 Content-Type 与 Content-Disposition。
func (d *Disk) SignGetWith(ctx context.Context, key string, ttl time.Duration, opts filesystem.SignedGetOptions) (filesystem.SignedRequest, error) {
	out, err := d.presigner.PresignGetObject(ctx, &awss3.GetObjectInput{
		Bucket:                     aws.String(d.bucket),
		Key:                        aws.String(key),
		ResponseContentType:        optional(opts.ContentType),
		ResponseContentDisposition: optional(opts.ContentDisposition),
	}, awss3.WithPresignExpires(ttl))
	if err != nil {
		return filesystem.SignedRequest{}, wrap("presign get", err)
	}
	return signed(out.URL, out.Method, out.SignedHeader), nil
}

// SignPut 签发单次上传地址，绑定长度和类型。地址只能创建对象，不能覆盖（If-None-Match: *）：
// 文件确认之后，还在有效期内的地址不能再替换已经校验过的内容。
func (d *Disk) SignPut(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (filesystem.SignedRequest, error) {
	out, err := d.presigner.PresignPutObject(ctx, &awss3.PutObjectInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), ContentType: optional(contentType), ContentLength: aws.Int64(size),
		ContentDisposition: activeDisposition(key, contentType),
		IfNoneMatch:        aws.String("*"),
	}, awss3.WithPresignExpires(ttl))
	if err != nil {
		return filesystem.SignedRequest{}, wrap("presign put", err)
	}
	return signed(out.URL, out.Method, out.SignedHeader), nil
}

// CreateMultipart 创建分片会话。
func (d *Disk) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	out, err := d.client.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), ContentType: optional(contentType),
		ContentDisposition: activeDisposition(key, contentType),
	})
	if err != nil {
		return "", wrap("create multipart", err)
	}
	if aws.ToString(out.UploadId) == "" {
		return "", errors.New("s3: create multipart returned no upload ID")
	}
	return *out.UploadId, nil
}

// SignPart 签发单片上传地址，绑定会话、编号和长度。
func (d *Disk) SignPart(ctx context.Context, key, uploadID string, number int32, size int64, ttl time.Duration) (filesystem.SignedRequest, error) {
	out, err := d.presigner.PresignUploadPart(ctx, &awss3.UploadPartInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
		PartNumber: aws.Int32(number), ContentLength: aws.Int64(size),
	}, awss3.WithPresignExpires(ttl))
	if err != nil {
		return filesystem.SignedRequest{}, wrap("presign part", err)
	}
	return signed(out.URL, out.Method, out.SignedHeader), nil
}

// CompleteMultipart 合并分片；ETag 和分片大小由 S3 校验。与 SignPut 一样只能创建对象，对象已存在时失败。
func (d *Disk) CompleteMultipart(ctx context.Context, key, uploadID string, parts []filesystem.Part) error {
	completed := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		completed[i] = types.CompletedPart{PartNumber: aws.Int32(p.Number), ETag: aws.String(p.ETag)}
	}
	_, err := d.client.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed}, IfNoneMatch: aws.String("*"),
	})
	return wrap("complete multipart", err)
}

// AbortMultipart 中止分片会话，会话不存在视为成功。
func (d *Disk) AbortMultipart(ctx context.Context, key, uploadID string) error {
	_, err := d.client.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{
		Bucket: aws.String(d.bucket), Key: aws.String(key), UploadId: aws.String(uploadID),
	})
	if errors.Is(wrap("", err), fs.ErrNotExist) {
		return nil
	}
	return wrap("abort multipart", err)
}

// AbortAllMultipart 中止 key 上所有未完成的分片会话。
func (d *Disk) AbortAllMultipart(ctx context.Context, key string) error {
	in := &awss3.ListMultipartUploadsInput{Bucket: aws.String(d.bucket), Prefix: aws.String(key)}
	for {
		out, err := d.client.ListMultipartUploads(ctx, in)
		if err != nil {
			if errors.Is(wrap("", err), fs.ErrNotExist) {
				return nil
			}
			return wrap("list multipart uploads", err)
		}
		for _, u := range out.Uploads {
			if aws.ToString(u.Key) != key {
				continue
			}
			if err := d.AbortMultipart(ctx, key, aws.ToString(u.UploadId)); err != nil {
				return err
			}
		}
		if !aws.ToBool(out.IsTruncated) {
			return nil
		}
		in.KeyMarker, in.UploadIdMarker = out.NextKeyMarker, out.NextUploadIdMarker
	}
}

// signed 返回预签名的请求，去掉客户端自动设置的请求头。
func signed(rawURL, method string, headers http.Header) filesystem.SignedRequest {
	h := headers.Clone()
	// Host 和 Content-Length 由 HTTP 客户端自动设置，浏览器也不允许手工设置。
	h.Del("Host")
	h.Del("Content-Length")
	return filesystem.SignedRequest{URL: rawURL, Method: method, Headers: h}
}

// wrap 加上操作名，并让对象或会话不存在的错误匹配 fs.ErrNotExist。
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchKey", "NoSuchUpload", "404":
			err = errors.Join(fs.ErrNotExist, err)
		}
	}
	if op == "" {
		return err
	}
	return errors.Wrapf(err, "s3: %s", op)
}

// optional 返回 s 的指针，s 为空时返回 nil。
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// activeDisposition 对可能执行脚本的 MIME 类型或扩展名强制写入附件下载头。
func activeDisposition(key, contentType string) *string {
	if filesystem.IsActiveType(contentType) || filesystem.IsActiveExt(path.Ext(key)) {
		return aws.String("attachment")
	}
	return nil
}
