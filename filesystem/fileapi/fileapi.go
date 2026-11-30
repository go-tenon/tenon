// Package fileapi 提供基于 filesystem.Service 的标准文件上传 HTTP 接口（含客户端 S3 直传与分片上传、
// 本地磁盘回退上传及活跃脚本拦截），以及在业务事务中替换可选图片/文件引用的辅助函数。
package fileapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
)

// UploadInput 是服务端文件上传请求：multipart/form-data 中名为 file 的字段。
type UploadInput struct {
	RawBody huma.MultipartFormFiles[struct {
		File huma.FormFile `form:"file" required:"true"`
	}]
}

// Output 是文件上传与直传登记响应，返回临时文件记录。
type Output struct {
	Body filesystem.File
}

// PrepareBody 是客户端直传登记请求的 JSON 正文。
type PrepareBody struct {
	Filename    string `json:"filename" minLength:"1" doc:"原始文件名"`          // 原始文件名
	ContentType string `json:"content_type,omitempty" doc:"客户端声明的 MIME 类型"` // 客户端声明的 MIME 类型
	Size        int64  `json:"size" minimum:"0" doc:"文件字节大小"`               // 文件字节大小
}

// PrepareInput 是客户端直传登记请求。
type PrepareInput struct {
	Body PrepareBody
}

// FileIDInput 是带文件 ID 路径参数的请求（用于单次上传签名和创建分片会话）。
type FileIDInput struct {
	ID uuid.UUID `path:"id" doc:"文件 ID"` // 文件 ID
}

// UploadIDInput 是带文件 ID 与分片会话 ID 路径参数的请求（用于中止分片上传）。
type UploadIDInput struct {
	ID       uuid.UUID `path:"id" doc:"文件 ID"`                         // 文件 ID
	UploadID string    `path:"uploadID" minLength:"1" doc:"分片上传会话 ID"` // 分片上传会话 ID
}

// SignPartInput 是为单个分片签名的请求。
type SignPartInput struct {
	ID       uuid.UUID `path:"id" doc:"文件 ID"`                                        // 文件 ID
	UploadID string    `path:"uploadID" minLength:"1" doc:"分片上传会话 ID"`                // 分片上传会话 ID
	Number   int32     `path:"number" minimum:"1" maximum:"10000" doc:"分片编号（从 1 开始）"` // 分片编号（从 1 开始）
}

// MultipartPart 是分片合并请求中的单片编号与 ETag。
type MultipartPart struct {
	Number int32  `json:"number" minimum:"1" maximum:"10000" doc:"分片编号（从 1 开始）"` // 分片编号（从 1 开始）
	ETag   string `json:"etag" minLength:"1" doc:"对象存储返回的 ETag 响应头"`             // 对象存储返回的 ETag 响应头
}

// CompleteMultipartBody 是合并分片请求的 JSON 正文。
type CompleteMultipartBody struct {
	Parts []MultipartPart `json:"parts" minItems:"1" doc:"已上传各片的编号与 ETag"` // 已上传各片的编号与 ETag
}

// CompleteMultipartInput 是合并分片的请求。
type CompleteMultipartInput struct {
	ID       uuid.UUID             `path:"id" doc:"文件 ID"`         // 文件 ID
	UploadID string                `path:"uploadID" minLength:"1"` // 分片上传会话 ID
	Body     CompleteMultipartBody // 分片列表
}

// SignedOutput 是预签名直传请求响应。
type SignedOutput struct {
	Body filesystem.SignedRequest
}

// MultipartOutput 是创建分片上传会话响应。
type MultipartOutput struct {
	Body filesystem.Multipart
}

// NoContentOutput 表示无响应体的 204 返回。
type NoContentOutput struct{}

// UploadOptions 配置单组上传入口的目标磁盘、校验规则、前置许可与路由元信息。
type UploadOptions struct {
	Disk          string                                                                    // 可选：指定磁盘名；为空且 Private 为 true 时写入 files.PrivateDisk()
	Private       bool                                                                      // 为 true 时写入 files.PrivateDisk()，不暴露匿名公开 URL
	Accept        *filesystem.Accept                                                        // 非 nil 时在上传落盘前即时校验 MIME、尺寸与大小
	ResolveAccept func(context.Context) (*filesystem.Accept, error)                         // 可选：按请求动态解析 Accept，优先于 Accept 字段
	Validate      func(ctx context.Context, filename, contentType string, size int64) error // 可选：在直传登记和服务端上传前后执行自定义规则校验（如按媒体分类限制体积）
	Allow         func(context.Context) error                                               // 非 nil 时在执行上传或直传控制操作前检查前置许可
	AllowActive   bool                                                                      // 默认 false（拒绝 HTML/SVG/XML/JS 等脚本化活跃内容）；设为 true 时允许
	OperationID   string                                                                    // 可选：上传接口 OpenAPI operationId，默认 "file-upload"
	Path          string                                                                    // 可选：路由基路径，默认 "/files"
	Summary       string                                                                    // 可选：上传接口 OpenAPI 摘要，默认 "上传文件"
	Tags          []string                                                                  // 可选：OpenAPI 标签，默认 ["file"]
}

// Upload 处理服务端文件上传以及客户端 S3 直传与分片上传的全部控制接口。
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

// Register 在 api 上注册完整的文件上传路由组：服务端上传（供本地磁盘使用）以及 S3 客户端直传与分片上传的 6 个端点。
func Register(api *rest.API, protect func(*huma.Operation), files *filesystem.Service, maxSize filesystem.ByteSize, opts ...UploadOptions) {
	if api == nil || protect == nil {
		panic("fileapi: nil API or protect")
	}
	h := NewUpload(files, opts...)
	opID := h.opts.OperationID
	if opID == "" {
		opID = "file-upload"
	}
	prefix := strings.TrimSuffix(opID, "-upload")
	if prefix == "" {
		prefix = "file"
	}
	basePath := strings.TrimRight(h.opts.Path, "/")
	if basePath == "" {
		basePath = "/files"
	}
	summary := h.opts.Summary
	if summary == "" {
		summary = "上传文件"
	}
	tags := h.opts.Tags
	if len(tags) == 0 {
		tags = []string{"file"}
	}

	uploadOp := huma.Operation{
		OperationID:   opID,
		Method:        http.MethodPost,
		Path:          basePath,
		Summary:       summary,
		Tags:          tags,
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  int64(maxSize) + 64<<10,
	}
	protect(&uploadOp)
	rest.Register(api, uploadOp, h.HTTP)

	prepareOp := huma.Operation{
		OperationID:   prefix + "-prepare",
		Method:        http.MethodPost,
		Path:          basePath + "/prepare",
		Summary:       "登记直传文件",
		Tags:          tags,
		DefaultStatus: http.StatusCreated,
	}
	protect(&prepareOp)
	rest.Register(api, prepareOp, h.Prepare)

	signPutOp := huma.Operation{
		OperationID: prefix + "-sign-put",
		Method:      http.MethodPost,
		Path:        basePath + "/{id}/sign",
		Summary:     "签发单次直传地址",
		Tags:        tags,
	}
	protect(&signPutOp)
	rest.Register(api, signPutOp, h.SignPut)

	createMultipartOp := huma.Operation{
		OperationID:   prefix + "-multipart-create",
		Method:        http.MethodPost,
		Path:          basePath + "/{id}/multipart",
		Summary:       "创建分片上传会话",
		Tags:          tags,
		DefaultStatus: http.StatusCreated,
	}
	protect(&createMultipartOp)
	rest.Register(api, createMultipartOp, h.CreateMultipart)

	signPartOp := huma.Operation{
		OperationID: prefix + "-multipart-sign-part",
		Method:      http.MethodPost,
		Path:        basePath + "/{id}/multipart/{uploadID}/parts/{number}/sign",
		Summary:     "签发分片上传地址",
		Tags:        tags,
	}
	protect(&signPartOp)
	rest.Register(api, signPartOp, h.SignPart)

	completeOp := huma.Operation{
		OperationID: prefix + "-multipart-complete",
		Method:      http.MethodPost,
		Path:        basePath + "/{id}/multipart/{uploadID}/complete",
		Summary:     "合并分片上传",
		Tags:        tags,
	}
	protect(&completeOp)
	rest.Register(api, completeOp, h.CompleteMultipart)

	abortOp := huma.Operation{
		OperationID:   prefix + "-multipart-abort",
		Method:        http.MethodDelete,
		Path:          basePath + "/{id}/multipart/{uploadID}",
		Summary:       "中止分片上传",
		Tags:          tags,
		DefaultStatus: http.StatusNoContent,
	}
	protect(&abortOp)
	rest.Register(api, abortOp, h.AbortMultipart)
}

// targetDisk 解析当前上传入口使用的磁盘名。
func (u *Upload) targetDisk() string {
	if u.opts.Disk != "" {
		return u.opts.Disk
	}
	if u.opts.Private {
		return u.files.PrivateDisk()
	}
	return u.files.DefaultDisk()
}

// resolveAccept 返回本次请求生效的 Accept 规则。
func (u *Upload) resolveAccept(ctx context.Context) (*filesystem.Accept, error) {
	if u.opts.ResolveAccept != nil {
		return u.opts.ResolveAccept(ctx)
	}
	return u.opts.Accept, nil
}

// HTTP 执行服务端 multipart/form-data 上传请求：调用前置检查、写入存储并复核动态规则，返回临时文件记录。
func (u *Upload) HTTP(ctx context.Context, in *UploadInput) (*Output, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	accept, err := u.resolveAccept(ctx)
	if err != nil {
		return nil, err
	}
	owner, _ := identity.FromContext(ctx)
	f := in.RawBody.Data().File
	if u.opts.Validate != nil {
		if err := u.opts.Validate(ctx, f.Filename, f.ContentType, f.Size); err != nil {
			slog.WarnContext(ctx, "reject file upload before write", "owner_type", owner.Type, "filename", f.Filename, "size", f.Size, "error", err)
			return nil, err
		}
	}
	saved, err := u.files.Upload(ctx, owner, filesystem.FileInput{
		Disk:         u.targetDisk(),
		Filename:     f.Filename,
		ContentType:  f.ContentType,
		Size:         f.Size,
		Accept:       accept,
		RejectActive: !u.opts.AllowActive,
	}, f.File)
	if err != nil {
		return nil, err
	}
	if u.opts.Validate != nil {
		if err := u.opts.Validate(ctx, saved.Filename, saved.ContentType, saved.Size); err != nil {
			slog.WarnContext(ctx, "delete uploaded file failing post-write validation", "file_id", saved.ID, "owner_type", owner.Type, "content_type", saved.ContentType, "size", saved.Size, "error", err)
			_ = u.files.Delete(context.WithoutCancel(ctx), saved.ID)
			return nil, err
		}
	}
	return &Output{Body: saved}, nil
}

// Prepare 登记客户端直传临时文件；目标磁盘不支持直传时直接返回 filesystem.ErrUnsupported，不写入数据库。
func (u *Upload) Prepare(ctx context.Context, in *PrepareInput) (*Output, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	disk := u.targetDisk()
	if !u.files.SupportsDirect(disk) {
		return nil, filesystem.ErrUnsupported
	}
	accept, err := u.resolveAccept(ctx)
	if err != nil {
		return nil, err
	}
	owner, _ := identity.FromContext(ctx)
	if u.opts.Validate != nil {
		if err := u.opts.Validate(ctx, in.Body.Filename, in.Body.ContentType, in.Body.Size); err != nil {
			slog.WarnContext(ctx, "reject direct upload prepare", "owner_type", owner.Type, "filename", in.Body.Filename, "size", in.Body.Size, "error", err)
			return nil, err
		}
	}
	saved, err := u.files.Prepare(ctx, owner, filesystem.FileInput{
		Disk:         disk,
		Filename:     in.Body.Filename,
		ContentType:  in.Body.ContentType,
		Size:         in.Body.Size,
		Accept:       accept,
		RejectActive: !u.opts.AllowActive,
	})
	if err != nil {
		return nil, err
	}
	return &Output{Body: saved}, nil
}

// SignPut 为单次直传签发限时预签名 PUT 请求。
func (u *Upload) SignPut(ctx context.Context, in *FileIDInput) (*SignedOutput, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	owner, _ := identity.FromContext(ctx)
	signed, err := u.files.SignPut(ctx, owner, in.ID)
	if err != nil {
		return nil, err
	}
	return &SignedOutput{Body: signed}, nil
}

// CreateMultipart 为大文件创建分片上传会话。
func (u *Upload) CreateMultipart(ctx context.Context, in *FileIDInput) (*MultipartOutput, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	owner, _ := identity.FromContext(ctx)
	mp, err := u.files.CreateMultipart(ctx, owner, in.ID)
	if err != nil {
		return nil, err
	}
	return &MultipartOutput{Body: mp}, nil
}

// SignPart 为指定分片签发预签名上传地址。
func (u *Upload) SignPart(ctx context.Context, in *SignPartInput) (*SignedOutput, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	owner, _ := identity.FromContext(ctx)
	signed, err := u.files.SignPart(ctx, owner, in.ID, in.UploadID, in.Number)
	if err != nil {
		return nil, err
	}
	return &SignedOutput{Body: signed}, nil
}

// CompleteMultipart 按分片编号与 ETag 合并分片上传。
func (u *Upload) CompleteMultipart(ctx context.Context, in *CompleteMultipartInput) (*Output, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	owner, _ := identity.FromContext(ctx)
	parts := make([]filesystem.Part, len(in.Body.Parts))
	for i, p := range in.Body.Parts {
		parts[i] = filesystem.Part{Number: p.Number, ETag: p.ETag}
	}
	saved, err := u.files.CompleteMultipart(ctx, owner, in.ID, in.UploadID, parts)
	if err != nil {
		return nil, err
	}
	return &Output{Body: saved}, nil
}

// AbortMultipart 中止指定的分片上传会话。
func (u *Upload) AbortMultipart(ctx context.Context, in *UploadIDInput) (*NoContentOutput, error) {
	if u.opts.Allow != nil {
		if err := u.opts.Allow(ctx); err != nil {
			return nil, err
		}
	}
	owner, _ := identity.FromContext(ctx)
	if err := u.files.AbortMultipart(ctx, owner, in.ID, in.UploadID); err != nil {
		return nil, err
	}
	return &NoContentOutput{}, nil
}

// ReplaceOptional 在事务 tx 中将可选文件引用从 current 替换为 next（UUID 字符串，为空表示清除）：
// 确认新上传文件（须属于 owner 且符合 accept）并删除旧文件，两者相同时跳过写入；
// 文件不存在、未完成或不符合 accept 时返回带 errorx.Field(field) 的业务错误。
func ReplaceOptional(ctx context.Context, tx bun.IDB, files *filesystem.Service, owner identity.Subject, field string, accept filesystem.Accept, current *uuid.UUID, next string) (*uuid.UUID, error) {
	if tx != nil {
		files = files.WithDB(tx)
	}
	return files.Replace(ctx, owner, field, accept, current, next)
}

// URL 返回可选文件 id 的公开访问地址；id 为 nil 时返回空字符串。
func URL(ctx context.Context, files *filesystem.Service, id *uuid.UUID) (string, error) {
	return files.URL(ctx, id)
}
