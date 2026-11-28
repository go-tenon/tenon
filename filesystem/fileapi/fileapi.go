// Package fileapi 提供基于 filesystem.Service 的标准文件上传 HTTP 接口（默认拦截脚本化活跃内容）
// 以及在业务事务中替换可选图片/文件引用的辅助函数。
package fileapi

import (
	"context"
	"net/http"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/errorx"
	"github.com/go-tenon/tenon/filesystem"
	"github.com/go-tenon/tenon/httpx/rest"
	"github.com/go-tenon/tenon/identity"
)

// UploadInput 是文件上传请求：multipart/form-data 中名为 file 的字段。
type UploadInput struct {
	RawBody huma.MultipartFormFiles[struct {
		File huma.FormFile `form:"file" required:"true"`
	}]
}

// Output 是文件上传响应，返回临时文件记录。
type Output struct {
	Body filesystem.File
}

// UploadOptions 配置单组上传入口的目标磁盘、校验规则、前置许可与路由元信息。
type UploadOptions struct {
	Disk        string                      // 可选：指定磁盘名；为空且 Private 为 true 时写入 files.PrivateDisk()
	Private     bool                        // 为 true 时写入 files.PrivateDisk()，不暴露匿名公开 URL
	Accept      *filesystem.Accept          // 非 nil 时在上传落盘前即时校验 MIME、尺寸与大小
	Allow       func(context.Context) error // 非 nil 时在读取表单前执行前置许可检查
	AllowActive bool                        // 默认 false（拒绝 HTML/SVG/XML/JS 等脚本化活跃内容）；设为 true 时允许
	OperationID string                      // 可选：OpenAPI operationId，默认 "file-upload"
	Path        string                      // 可选：路由路径，默认 "/files"
	Summary     string                      // 可选：OpenAPI 摘要，默认 "上传文件"
	Tags        []string                    // 可选：OpenAPI 标签，默认 ["file"]
}

// Upload 处理基于 multipart/form-data 的临时文件上传。
type Upload struct {
	files *filesystem.Service
	opts  UploadOptions
}

// NewUpload 创建文件上传处理器。
func NewUpload(files *filesystem.Service, opts ...UploadOptions) *Upload {
	var o UploadOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return &Upload{files: files, opts: o}
}

// Register 在 api 上注册文件上传路由，根据 maxSize 放宽 Huma 请求体上限。
func Register(api *rest.API, protect func(*huma.Operation), files *filesystem.Service, maxSize filesystem.ByteSize, opts ...UploadOptions) {
	if api == nil || protect == nil {
		panic("fileapi: nil API or protect")
	}
	h := NewUpload(files, opts...)
	opID := h.opts.OperationID
	if opID == "" {
		opID = "file-upload"
	}
	path := h.opts.Path
	if path == "" {
		path = "/files"
	}
	summary := h.opts.Summary
	if summary == "" {
		summary = "上传文件"
	}
	tags := h.opts.Tags
	if len(tags) == 0 {
		tags = []string{"file"}
	}
	op := huma.Operation{
		OperationID:   opID,
		Method:        http.MethodPost,
		Path:          path,
		Summary:       summary,
		Tags:          tags,
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  int64(maxSize) + 64<<10,
	}
	protect(&op)
	rest.Register(api, op, h.HTTP)
}

// HTTP 执行上传请求：调用前置检查、写入存储并返回临时文件记录。
func (u *Upload) HTTP(ctx context.Context, in *UploadInput) (*Output, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	owner, _ := identity.FromContext(ctx)
	f := in.RawBody.Data().File
	disk := u.opts.Disk
	if disk == "" && u.opts.Private {
		disk = u.files.PrivateDisk()
	}
	saved, err := u.files.Upload(ctx, owner, filesystem.FileInput{
		Disk:         disk,
		Filename:     f.Filename,
		ContentType:  f.ContentType,
		Size:         f.Size,
		Accept:       u.opts.Accept,
		RejectActive: !u.opts.AllowActive,
	}, f.File)
	if err != nil {
		return nil, err
	}
	return &Output{Body: saved}, nil
}

// ReplaceOptional 在事务 tx 中将可选文件引用从 current 替换为 next（UUID 字符串，为空表示清除）：
// 确认新上传文件（须属于 owner 且符合 accept）并删除旧文件，两者相同时跳过写入；
// 文件不存在、未完成或不符合 accept 时返回带 errorx.Field(field) 的业务错误。
func ReplaceOptional(ctx context.Context, tx bun.IDB, files *filesystem.Service, owner identity.Subject, field string, accept filesystem.Accept, current *uuid.UUID, next string) (*uuid.UUID, error) {
	var id *uuid.UUID
	if next != "" {
		parsed, err := uuid.Parse(next)
		if err != nil {
			return nil, filesystem.ErrNotFound.New(errorx.Field(field))
		}
		id = &parsed
	}
	if id == current || id != nil && current != nil && *id == *current {
		return current, nil
	}
	fs := files.WithDB(tx)
	if id != nil {
		if _, err := fs.Confirm(ctx, owner, *id, accept); err != nil {
			for _, known := range []*errorx.Template{filesystem.ErrNotFound, filesystem.ErrNotAccepted, filesystem.ErrNotUploaded} {
				if errors.Is(err, known) {
					return nil, known.New(errorx.Field(field))
				}
			}
			return nil, err
		}
	}
	if current != nil {
		if err := fs.Delete(ctx, *current); err != nil {
			return nil, err
		}
	}
	return id, nil
}

// URL 返回可选文件 id 的公开访问地址；id 为 nil 时返回空字符串。
func URL(ctx context.Context, files *filesystem.Service, id *uuid.UUID) (string, error) {
	if id == nil {
		return "", nil
	}
	f, err := files.Get(ctx, *id)
	if err != nil {
		return "", err
	}
	return f.URL, nil
}
