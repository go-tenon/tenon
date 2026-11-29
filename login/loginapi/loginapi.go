// Package loginapi 为认证事件日志（login.Event）提供标准的展示 DTO 与分页查询服务：
// 查询 login.ListEvents、批量解析主体显示名称，并按当前请求语言翻译事件类型、认证方式与失败原因。
package loginapi

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/page"
)

// Item 是认证事件列表中的一条展示记录。
type Item struct {
	ID             string          `json:"id"`
	SubjectType    string          `json:"subject_type"`
	SubjectID      string          `json:"subject_id,omitempty"`
	SubjectName    string          `json:"subject_name,omitempty"`
	Event          login.EventKind `json:"event"`
	EventLabel     string          `json:"event_label"`
	Method         string          `json:"method,omitempty"`
	MethodLabel    string          `json:"method_label,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	ReasonLabel    string          `json:"reason_label,omitempty"`
	IdentifierKind string          `json:"identifier_kind,omitempty"`
	Identifier     string          `json:"identifier,omitempty"`
	IP             string          `json:"ip,omitempty"`
	UserAgent      string          `json:"user_agent,omitempty"`
	RequestID      string          `json:"request_id,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// Options 配置认证事件展示查询服务的批量名称解析器。
type Options struct {
	SubjectNames func(ctx context.Context, refs []identity.Ref) (map[identity.Ref]string, error) // 可选：批量查询主体显示名称
}

// Service 按 Options 分页读取认证事件并转换为界面展示结构。
type Service struct {
	db   bun.IDB
	opts Options
}

// New 创建认证事件展示查询服务。
func New(db bun.IDB, opts Options) *Service {
	return &Service{db: db, opts: opts}
}

// List 按条件 q 分页读取认证事件，批量解析主体显示名称并按当前请求语言翻译事件、方式与原因。
func (s *Service) List(ctx context.Context, q login.EventQuery) (page.Offset[Item], error) {
	res, err := login.ListEvents(ctx, s.db, q)
	if err != nil {
		return page.Offset[Item]{}, err
	}
	names, err := s.resolveSubjects(ctx, res.Items)
	if err != nil {
		return page.Offset[Item]{}, err
	}

	items := make([]Item, 0, len(res.Items))
	for _, e := range res.Items {
		items = append(items, Item{
			ID:             e.ID.String(),
			SubjectType:    string(e.SubjectType),
			SubjectID:      e.SubjectID,
			SubjectName:    names[e.Subject()],
			Event:          e.Event,
			EventLabel:     translateKey(ctx, "login.event."+string(e.Event), string(e.Event)),
			Method:         e.Method,
			MethodLabel:    translateMethods(ctx, e.Methods()),
			Reason:         e.Reason,
			ReasonLabel:    translateReason(ctx, e.Reason),
			IdentifierKind: e.IdentifierKind,
			Identifier:     e.Identifier,
			IP:             e.IP,
			UserAgent:      e.UserAgent,
			RequestID:      e.RequestID,
			CreatedAt:      e.CreatedAt,
		})
	}
	return page.NewOffset(items, page.OffsetParams{Page: res.Page, PerPage: res.PerPage}, res.Total), nil
}

// resolveSubjects 收集本页去重后的主体引用并批量查询其显示名称。
func (s *Service) resolveSubjects(ctx context.Context, rows []login.Event) (map[identity.Ref]string, error) {
	if s.opts.SubjectNames == nil {
		return map[identity.Ref]string{}, nil
	}
	var refs []identity.Ref
	for _, r := range rows {
		ref := r.Subject()
		if ref.ID != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return map[identity.Ref]string{}, nil
	}
	names, err := s.opts.SubjectNames(ctx, refs)
	if err != nil {
		return nil, err
	}
	if names == nil {
		return map[identity.Ref]string{}, nil
	}
	return names, nil
}

// translateKey 按 key 查译文，缺失时返回 fallback。
func translateKey(ctx context.Context, key, fallback string) string {
	msg := i18n.T(ctx, key, nil)
	if msg == key {
		return fallback
	}
	return msg
}

// translateMethods 将空格分隔的多个认证方式逐个翻译并用 " + " 拼接。
func translateMethods(ctx context.Context, methods []string) string {
	if len(methods) == 0 {
		return ""
	}
	parts := make([]string, len(methods))
	for i, m := range methods {
		parts[i] = translateKey(ctx, "login.method."+m, m)
	}
	return strings.Join(parts, " + ")
}

// translateReason 翻译失败原因码：先查内置 login.reason.<reason>，缺失时尝试直接按业务错误码 <reason> 翻译。
func translateReason(ctx context.Context, reason string) string {
	if reason == "" {
		return ""
	}
	key := "login.reason." + reason
	if msg := i18n.T(ctx, key, nil); msg != key {
		return msg
	}
	return translateKey(ctx, reason, reason)
}
