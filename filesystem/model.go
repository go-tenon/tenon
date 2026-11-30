package filesystem

import (
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"
)

// 文件记录的状态，即 files 表的 status 列。
const (
	StatusTemporary = "temporary" // 已登记，等待上传或业务确认；过期后由 Cleanup 回收
	StatusReady     = "ready"     // 业务已确认使用，长期保留
	StatusDeleted   = "deleted"   // 已删除，等待清理对象后删除记录
)

// Meta 是文件内容的固有元数据，在 Confirm 时按文件类型自动提取并保存到 files.meta。
type Meta struct {
	Width  int `json:"width,omitempty"`  // 图片宽度（像素）
	Height int `json:"height,omitempty"` // 图片高度（像素）
}

// File 是 files 表模型。应用可以加列，框架只读写这里声明的列。
// URL 不入库，服务返回记录时按磁盘公开基址填写。
type File struct {
	bun.BaseModel `bun:"table:files,alias:f"`
	ID            uuid.UUID `bun:"id,pk,type:uuid"      json:"id"`
	database.Timestamps
	Disk        string               `bun:"disk,notnull"         json:"disk"`
	Key         string               `bun:"key,notnull"          json:"key"`
	Filename    string               `bun:"filename,notnull"     json:"filename"`
	ContentType string               `bun:"content_type,notnull" json:"content_type"`
	Size        int64                `bun:"size,notnull"         json:"size"`
	Meta        Meta                 `bun:"meta,type:jsonb,notnull,default:'{}'" json:"meta"`
	OwnerType   identity.SubjectType `bun:"owner_type,notnull"   json:"-"`
	OwnerID     string               `bun:"owner_id,notnull"     json:"-"`
	Status      string               `bun:"status,notnull"       json:"status"`
	ExpiresAt   *time.Time           `bun:"expires_at"           json:"expires_at,omitempty"`
	URL         string               `bun:"-"                    json:"url"`
}

// UnknownSize 表示服务端流式上传时正文长度未知，由 Upload 在写入磁盘后记录真实字节数。
const UnknownSize int64 = -1

// FileInput 描述一个待上传文件。Disk 为空时使用默认磁盘；Size 为非负数时严格核对正文长度，
// Upload 与 Ingest 允许传 UnknownSize（或任意负数）以流式写入未知长度的正文并受 max_upload_size 限制。
type FileInput struct {
	Disk         string
	Filename     string
	ContentType  string
	Size         int64
	Accept       *Accept             // 非 nil 时在写入前先嗅探前 8KB 校验类型并限制体积，不合格时立刻中止而不写入存储
	RejectActive bool                // 为 true 时在写入磁盘前拦截可在浏览器直接执行脚本的 HTML、SVG、XML 与 JavaScript 内容
	OnProgress   func(written int64) // 可选：流式写入期间每读取一段正文回调累计已读取字节数
}

// Accept 描述一种用途接受的文件，由 Confirm 检查。零值只要求文件已完整上传。
type Accept struct {
	Types        []string // 允许的 MIME 类型，例如 "image/png"、"image/*" 匹配一类，或 "*/*" 放行任意类型并写入探测出的规范 MIME。非空时按文件内容识别真实类型，活跃脚本扩展名对应的类型也必须匹配 Types。
	MaxSize      ByteSize // 允许的最大字节数，0 表示只受 max_upload_size 限制。
	MaxDimension int      // 图片允许的最大单边像素数，0 表示不限；大于 0 时图片必须能解析出合法宽高且不超过此值。
}

// Multipart 是分片直传会话。除最后一片外，每片正好 PartSize 字节。
type Multipart struct {
	UploadID  string `json:"upload_id"`
	PartSize  int64  `json:"part_size"`
	PartCount int    `json:"part_count"`
}
