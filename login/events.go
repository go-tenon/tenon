package login

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/page"
)

// DefaultEventsPerPage 是 ListEvents 在 EventQuery.Page.PerPage 不大于 0 时每页返回的条数。
const DefaultEventsPerPage = 20

const maxEventUserAgent = 255

// EventKind 是认证事件的类别。
type EventKind string

// 认证事件的固定类别取值。
const (
	EventSignedIn          EventKind = "signed_in"           // 登录成功
	EventSignInFailed      EventKind = "sign_in_failed"      // 登录失败
	EventSignedOut         EventKind = "signed_out"          // 退出登录
	EventPasswordReset     EventKind = "password_reset"      // 通过找回流程重设密码
	EventTwoFactorEnabled  EventKind = "two_factor_enabled"  // 启用二次验证
	EventTwoFactorDisabled EventKind = "two_factor_disabled" // 关闭二次验证
)

// 登录失败事件（EventSignInFailed）的内部原因码。
// Options.Resolve 返回业务错误时记录其 errorx 错误码，无错误码时记录 ReasonAccountRejected。
const (
	ReasonInvalidIdentifier = "invalid_identifier" // 登录标识格式不合法或不允许用于密码登录
	ReasonUnknownIdentifier = "unknown_identifier" // 登录标识未注册
	ReasonWrongPassword     = "wrong_password"     // 密码不正确或账号未设置密码
	ReasonRateLimited       = "rate_limited"       // 超过尝试次数限制
	ReasonMethodNotAllowed  = "method_not_allowed" // 登录策略不允许该登录方式
	ReasonInvalidCode       = "invalid_code"       // 验证码、TOTP 或恢复码不正确、已过期或超出尝试次数
	ReasonInvalidProof      = "invalid_proof"      // 待验证登录凭证无效、已过期或已用过
	ReasonAccountRejected   = "account_rejected"   // Options.Resolve 拒绝登录且未提供业务错误码
)

// Event 是一条认证事件记录，也是 auth_events 表的 Bun 模型。
type Event struct {
	bun.BaseModel `bun:"table:auth_events,alias:ae"`

	ID uuid.UUID `bun:"id,pk,type:uuid"` // UUIDv7，按时间递增
	database.Timestamps
	Tenant         string               `bun:"tenant,notnull"`          // PerTenant 账号体系所属租户；全局账号体系为空
	SubjectType    identity.SubjectType `bun:"subject_type,notnull"`    // 账号体系的主体类型
	SubjectID      string               `bun:"subject_id,notnull"`      // 命中的主体 ID；未匹配到已注册账号时为空
	Event          EventKind            `bun:"event,notnull"`           // 事件类别
	Method         string               `bun:"method,notnull"`          // 认证方式，多个方式以空格分隔
	Reason         string               `bun:"reason,notnull"`          // 失败原因码；成功事件为空
	IdentifierKind string               `bun:"identifier_kind,notnull"` // 本次尝试使用的登录标识类型
	Identifier     string               `bun:"identifier,notnull"`      // 本次尝试使用的登录标识规范化值
	IP             string               `bun:"ip,notnull"`              // 客户端 IP 地址
	UserAgent      string               `bun:"user_agent,notnull"`      // 客户端 User-Agent
	RequestID      string               `bun:"request_id,notnull"`      // 触发本次事件的请求 ID
}

// Subject 返回事件关联的主体引用；未命中已注册账号时 ID 为空。
func (e Event) Subject() identity.Ref {
	return identity.Ref{Type: e.SubjectType, ID: e.SubjectID}
}

// Methods 返回以切片形式拆分的认证方式列表。
func (e Event) Methods() []string {
	return strings.Fields(e.Method)
}

// EventQuery 是 ListEvents 的查询条件。各字段按需组合，零值返回全部认证事件，按时间从新到旧分页。
type EventQuery struct {
	Tenant         *string              // 非 nil 时限制租户（指向 "" 表示仅查全局账号体系）
	SubjectType    identity.SubjectType // 限制账号体系，为空时不限制
	SubjectID      string               // 限制单个主体 ID，为空时不限制
	SubjectIDs     []string             // 限制主体 ID 集合；nil 表示不限制，非 nil 空切片返回空结果
	Event          EventKind            // 限制事件类别，为空时不限制
	Method         string               // 限制认证方式（匹配包含该方式的记录），为空时不限制
	Reason         string               // 限制失败原因码，为空时不限制
	IdentifierKind string               // 限制标识类型，为空时不限制
	Identifier     string               // 按标识模糊搜索（不区分大小写），为空时不限制
	IP             string               // 限制客户端 IP，为空时不限制
	From           time.Time            // 仅返回 created_at >= From 的记录，零值不限制
	To             time.Time            // 仅返回 created_at <= To 的记录，零值不限制
	Page           page.OffsetParams    // 分页参数，零值为第 1 页、每页 DefaultEventsPerPage 条
}

// RecordSignOut 为主体 sub 记录一条退出登录事件（EventSignedOut）。
// 通常在应用退出接口撤销登录令牌后调用；客户端 IP、User-Agent 与请求 ID 自动取自 ctx。
func (r *Realm) RecordSignOut(ctx context.Context, sub identity.Subject) error {
	if err := r.check(sub.Ref()); err != nil {
		return err
	}
	tenant := ""
	if r.opts.PerTenant {
		tenant = sub.BoundTenant
		if tenant == "" {
			tenant = sub.Tenant
		}
		if tenant == "" {
			tenant = r.tenant(ctx)
		}
	}
	return r.recordEvent(ctx, r.db, Event{
		Tenant:    tenant,
		SubjectID: sub.ID,
		Event:     EventSignedOut,
		Method:    strings.Join(sub.Auth.Methods, " "),
	})
}

// ListEvents 按条件 q 从新到旧分页查询 auth_events 表中的认证事件。
func ListEvents(ctx context.Context, db bun.IDB, q EventQuery) (page.Offset[Event], error) {
	p := q.Page
	if p.Page <= 0 {
		p.Page = 1
	}
	if p.PerPage <= 0 {
		p.PerPage = DefaultEventsPerPage
	}
	if q.SubjectIDs != nil && len(q.SubjectIDs) == 0 {
		return page.NewOffset([]Event{}, p, 0), nil
	}

	events := []Event{}
	sel := db.NewSelect().Model(&events)
	if q.Tenant != nil {
		sel = sel.Where("tenant = ?", *q.Tenant)
	}
	if q.SubjectType != "" {
		sel = sel.Where("subject_type = ?", q.SubjectType)
	}
	if q.SubjectID != "" {
		sel = sel.Where("subject_id = ?", q.SubjectID)
	}
	if len(q.SubjectIDs) > 0 {
		sel = sel.Where("subject_id IN (?)", bun.List(q.SubjectIDs))
	}
	if q.Event != "" {
		sel = sel.Where("event = ?", q.Event)
	}
	if q.Method != "" {
		like := "% " + database.EscapeLike(q.Method) + " %"
		sel = sel.Where(`(' ' || method || ' ') LIKE ? ESCAPE '\'`, like)
	}
	if q.Reason != "" {
		sel = sel.Where("reason = ?", q.Reason)
	}
	if q.IdentifierKind != "" {
		sel = sel.Where("identifier_kind = ?", q.IdentifierKind)
	}
	if q.Identifier != "" {
		like := "%" + database.EscapeLike(strings.TrimSpace(q.Identifier)) + "%"
		sel = sel.Where(`identifier ILIKE ? ESCAPE '\'`, like)
	}
	if q.IP != "" {
		sel = sel.Where("ip = ?", strings.TrimSpace(q.IP))
	}
	if !q.From.IsZero() {
		sel = sel.Where("created_at >= ?", q.From.UTC())
	}
	if !q.To.IsZero() {
		sel = sel.Where("created_at <= ?", q.To.UTC())
	}

	total, err := sel.OrderExpr("id DESC").Limit(p.Limit()).Offset(p.Offset()).ScanAndCount(ctx)
	if err != nil {
		return page.Offset[Event]{}, errors.Wrap(err, "login: list events")
	}
	return page.NewOffset(events, p, int64(total)), nil
}

// ExportEvents 返回主体 ref 在所有租户中的认证事件，按时间从旧到新，用于导出个人数据；签名与 privacy.Source 的 Export 相同。
// 注销账号时认证事件保留，由 CleanupEvents 按保留期清理。
func ExportEvents(ctx context.Context, db bun.IDB, ref identity.Ref) (any, error) {
	if err := ref.Validate(); err != nil {
		return nil, errors.Wrap(err, "login")
	}
	var rows []Event
	err := db.NewSelect().Model(&rows).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).
		OrderExpr("id").
		Scan(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "login: export events")
	}
	type exported struct {
		Tenant         string    `json:"tenant,omitempty"`
		Event          EventKind `json:"event"`
		Method         string    `json:"method,omitempty"`
		Reason         string    `json:"reason,omitempty"`
		IdentifierKind string    `json:"identifier_kind,omitempty"`
		Identifier     string    `json:"identifier,omitempty"`
		IP             string    `json:"ip,omitempty"`
		UserAgent      string    `json:"user_agent,omitempty"`
		CreatedAt      time.Time `json:"created_at"`
	}
	out := make([]exported, len(rows))
	for i, e := range rows {
		out[i] = exported{
			Tenant:         e.Tenant,
			Event:          e.Event,
			Method:         e.Method,
			Reason:         e.Reason,
			IdentifierKind: e.IdentifierKind,
			Identifier:     e.Identifier,
			IP:             e.IP,
			UserAgent:      e.UserAgent,
			CreatedAt:      e.CreatedAt,
		}
	}
	return out, nil
}

// CleanupEvents 返回删除 keep 以前的认证事件的清理函数，每次最多删除 limit 条，交给 schedule.Cleanup。
// db 为 nil 或 keep 不大于 0 时 panic。
func CleanupEvents(db bun.IDB, keep time.Duration) func(ctx context.Context, limit int) (int, error) {
	if db == nil {
		panic("login: nil database")
	}
	if keep <= 0 {
		panic("login: event retention must be positive")
	}
	return func(ctx context.Context, limit int) (int, error) {
		if limit <= 0 {
			return 0, errors.New("login: cleanup limit must be positive")
		}
		cutoff := time.Now().UTC().Add(-keep)
		old := db.NewSelect().Model((*Event)(nil)).Column("id").
			Where("created_at < ?", cutoff).OrderExpr("created_at").Limit(int64(limit))
		n, err := affected(db.NewDelete().Model((*Event)(nil)).Where("id IN (?)", old).Exec(ctx))
		return int(n), errors.Wrap(err, "login: cleanup events")
	}
}

// recordEvent 向 db 写入一条认证事件，自动补全 ID、时间戳、主体类型、客户端信息与请求 ID。
func (r *Realm) recordEvent(ctx context.Context, db bun.IDB, e Event) error {
	id, err := uuid.NewV7()
	if err != nil {
		return errors.Wrap(err, "login: new event id")
	}
	now := r.now().UTC()
	client := identity.ClientFromContext(ctx)
	e.ID = id
	e.Timestamps = database.Timestamps{CreatedAt: now, UpdatedAt: now}
	e.SubjectType = r.opts.Type
	if e.IP == "" {
		e.IP = strings.TrimSpace(client.IP)
	}
	if e.UserAgent == "" {
		e.UserAgent = truncateEventString(client.UserAgent, maxEventUserAgent)
	}
	e.RequestID = logging.RequestID(ctx)
	_, err = db.NewInsert().Model(&e).Exec(ctx)
	return errors.Wrap(err, "login: record event")
}

// resolveFailureReason 从 Options.Resolve 返回的错误中提取稳定原因码。
func resolveFailureReason(err error) string {
	if code := errorx.CodeOf(err); code != "" {
		return code
	}
	return ReasonAccountRejected
}

// truncateEventString 去除控制字符并按字符数上限截断字符串，用于清洗 User-Agent。
func truncateEventString(s string, maxLen int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if len([]rune(s)) <= maxLen {
		return s
	}
	return string([]rune(s)[:maxLen])
}
