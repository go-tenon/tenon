// Package notificationapi 提供站内通知收件箱的标准 HTTP 与 SSE 接口（列表、批量已读、全部已读与实时未读角标流），
// 以及配合 broadcast.Hub 在事务提交后通知在线连接的发送辅助函数。
package notificationapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/notification"
)

// Topic 返回收件人 r 的未读角标广播主题（仅含字母、数字、冒号、连字符与下划线），
// 平台作用域与名为 platform 的租户使用不同的前缀以防主题冲突。
func Topic(r notification.Recipient) string {
	scope := "platform"
	if r.Tenant != "" {
		scope = "t:" + r.Tenant
	}
	return "inbox:" + scope + ":" + r.Ref.String()
}

// Send 在业务事务 tx 中写入站内通知，并在提交后通过 hub 广播提醒收件人的 SSE 连接刷新未读数。
func Send(ctx context.Context, tx database.Tx, hub *broadcast.Hub, n notification.Notification, recipients ...notification.Recipient) ([]notification.Notification, error) {
	sent, err := notification.Send(ctx, tx, n, recipients...)
	if err != nil {
		return nil, err
	}
	if hub != nil {
		for _, item := range sent {
			topic := Topic(item.Recipient())
			id := item.ID
			tx.AfterCommit(func(ctx context.Context) error {
				return errors.Wrap(hub.PublishJSON(ctx, topic, id), "broadcast notification")
			})
		}
	}
	return sent, nil
}

// Item 是返回给前端 NotificationsMenu 的通知条目。
type Item struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Body      string    `json:"body,omitempty"`
	Read      bool      `json:"read"`
	CreatedAt time.Time `json:"created_at"`
	Href      string    `json:"href,omitempty"`
}

// ListInput 是通知列表查询参数。
type ListInput struct {
	Before string `query:"before" doc:"上一页最后一条通知的 ID，用于加载更早的通知"`
	Limit  int    `query:"limit" minimum:"1" maximum:"100" doc:"返回条数，默认 50"`
}

// ListOutput 是通知列表响应。
type ListOutput struct {
	Body struct {
		Items []Item `json:"items" nullable:"false"`
	}
}

// ReadInput 是批量标记已读的请求体。
type ReadInput struct {
	Body struct {
		IDs []uuid.UUID `json:"ids" minItems:"1" maxItems:"100"`
	}
}

// Badge 是 SSE 未读角标事件的数据载荷。
type Badge struct {
	Unread int `json:"unread"`
}

// Options 配置 notificationapi 的路由与条目格式化行为，零值可用。
type Options struct {
	PathPrefix string                                                                          // 可选：路由前缀，默认 "/notifications"
	Tags       []string                                                                        // 可选：OpenAPI 标签，默认 ["notification"]
	Format     func(ctx context.Context, n notification.Notification) (string, string, string) // 可选：自定义翻译通知标题、正文与站内跳转路径
}

// Handlers 提供站内通知的 HTTP 与 SSE 处理器。
type Handlers struct {
	db   *bun.DB
	hub  *broadcast.Hub
	opts Options
}

// NewHandlers 创建站内通知处理器。离线构造路由时 db 与 hub 可为 nil。
func NewHandlers(db *bun.DB, hub *broadcast.Hub, opts ...Options) *Handlers {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	return &Handlers{db: db, hub: hub, opts: o}
}

// Register 在 api 上注册站内通知接口，protect 保护全部接口。
//
//	GET  /notifications           通知列表（notification-list）
//	POST /notifications/read      标记通知已读（notification-read）
//	POST /notifications/read-all  全部标记已读（notification-read-all）
//	GET  /notifications/inbox     实时未读角标 SSE（notification-inbox）
func Register(api *rest.API, protect func(*huma.Operation), db *bun.DB, hub *broadcast.Hub, opts ...Options) {
	if api == nil || protect == nil {
		panic("notificationapi: nil API or protect")
	}
	h := NewHandlers(db, hub, opts...)
	prefix := h.opts.PathPrefix
	if prefix == "" {
		prefix = "/notifications"
	}
	tags := h.opts.Tags
	if len(tags) == 0 {
		tags = []string{"notification"}
	}
	route := func(id, method, path, summary string) huma.Operation {
		op := huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Tags: tags}
		protect(&op)
		return op
	}
	readOp := route("notification-read", http.MethodPost, prefix+"/read", "标记通知已读")
	readOp.DefaultStatus = http.StatusNoContent
	readAllOp := route("notification-read-all", http.MethodPost, prefix+"/read-all", "全部标记已读")
	readAllOp.DefaultStatus = http.StatusNoContent

	rest.Register(api, route("notification-list", http.MethodGet, prefix, "通知列表"), h.List)
	rest.Register(api, readOp, h.Read)
	rest.Register(api, readAllOp, h.ReadAll)
	rest.RegisterSSE(api, route("notification-inbox", http.MethodGet, prefix+"/inbox", "实时未读通知角标"), map[string]any{"badge": Badge{}}, h.Inbox)
}

// List 处理 GET /notifications，按时间从新到旧返回当前主体的通知。
func (h *Handlers) List(ctx context.Context, in *ListInput) (*ListOutput, error) {
	sub, _ := identity.FromContext(ctx)
	var before uuid.UUID
	if in.Before != "" {
		id, err := uuid.Parse(in.Before)
		if err != nil {
			return nil, huma.Error422UnprocessableEntity("invalid notification cursor", err)
		}
		before = id
	}
	rows, err := notification.List(ctx, h.db, notification.Query{
		Recipient: notification.RecipientOf(sub),
		Before:    before,
		Limit:     in.Limit,
	})
	if err != nil {
		return nil, err
	}
	format := h.opts.Format
	if format == nil {
		format = defaultFormat
	}
	items := make([]Item, 0, len(rows))
	for _, r := range rows {
		title, body, href := format(ctx, r)
		items = append(items, Item{
			ID:        r.ID.String(),
			Title:     title,
			Body:      body,
			Read:      r.Read(),
			CreatedAt: r.CreatedAt,
			Href:      href,
		})
	}
	out := &ListOutput{}
	out.Body.Items = items
	return out, nil
}

// Read 处理 POST /notifications/read，标记指定通知已读并通知打开的标签页刷新角标。
func (h *Handlers) Read(ctx context.Context, in *ReadInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	me := notification.RecipientOf(sub)
	if err := notification.MarkRead(ctx, h.db, me, in.Body.IDs...); err != nil {
		return nil, err
	}
	if h.hub != nil {
		if err := h.hub.Publish(ctx, Topic(me), nil); err != nil {
			slog.WarnContext(ctx, "broadcast notification read badge failed", "error", err, logging.AttrComponent, "notificationapi")
		}
	}
	return nil, nil
}

// ReadAll 处理 POST /notifications/read-all，将当前主体的全部通知标记已读并刷新角标。
func (h *Handlers) ReadAll(ctx context.Context, _ *struct{}) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	me := notification.RecipientOf(sub)
	if err := notification.MarkAllRead(ctx, h.db, me); err != nil {
		return nil, err
	}
	if h.hub != nil {
		if err := h.hub.Publish(ctx, Topic(me), nil); err != nil {
			slog.WarnContext(ctx, "broadcast notification read-all badge failed", "error", err, logging.AttrComponent, "notificationapi")
		}
	}
	return nil, nil
}

// Inbox 处理 GET /notifications/inbox，推送当前未读数并在收到广播时实时更新。
func (h *Handlers) Inbox(ctx context.Context, _ *struct{}) (*huma.StreamResponse, error) {
	sub, _ := identity.FromContext(ctx)
	me := notification.RecipientOf(sub)
	return rest.SSE(func(s *httpx.Stream) error {
		readCtx := database.Primary(s.Context())
		if h.hub == nil {
			n, err := notification.UnreadCount(readCtx, h.db, me)
			if err != nil {
				return err
			}
			if err := s.SendJSON(httpx.Event{Name: "badge"}, Badge{Unread: n}); err != nil {
				return nil
			}
			<-s.Done()
			return nil
		}
		events := h.hub.Subscribe(Topic(me)) // 先订阅再查询，避免漏掉期间的新通知
		defer events.Close()
		for {
			n, err := notification.UnreadCount(readCtx, h.db, me)
			if err != nil {
				return err
			}
			if err := s.SendJSON(httpx.Event{Name: "badge"}, Badge{Unread: n}); err != nil {
				return nil
			}
			select {
			case <-s.Done():
				return nil
			case _, ok := <-events.C():
				if !ok {
					return nil
				}
			}
		}
	}), nil
}

func defaultFormat(ctx context.Context, n notification.Notification) (string, string, string) {
	titleKey := "notification." + n.Event + ".title"
	bodyKey := "notification." + n.Event + ".body"
	title := i18n.T(ctx, titleKey, n.Data)
	body := i18n.T(ctx, bodyKey, n.Data)
	if body == bodyKey {
		body = ""
	}
	href, _ := n.Data["href"].(string)
	if !strings.HasPrefix(href, "/") || strings.HasPrefix(href, "//") || strings.HasPrefix(href, "/\\") {
		href = ""
	}
	return title, body, href
}
