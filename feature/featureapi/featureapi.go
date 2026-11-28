// Package featureapi 提供基于 feature.Store 的功能开关管理 JSON 接口与标准 DTO，
// 支持列表查看（含全员设置与租户覆盖详情）、设置全员开关/百分比放量/租户覆盖以及清除规则。
package featureapi

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/contract"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/enum"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/feature"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
)

var (
	// ErrNotFound 表示请求的开关不在代码声明的目录中。
	ErrNotFound = errorx.Define(errorx.NotFound, "feature.not_found")
	// ErrTenantRequired 表示作用域为 tenant 时缺少有效的 tenant_id。
	ErrTenantRequired = errorx.Define(errorx.InvalidArgument, "feature.tenant_required")
)

// ScopeKind 是功能开关管理接口中的作用域类型。
type ScopeKind string

const (
	// ScopeEveryone 表示全员生效的作用域。
	ScopeEveryone ScopeKind = "everyone"
	// ScopeTenant 表示针对单个租户覆盖的作用域。
	ScopeTenant ScopeKind = "tenant"
)

// ScopeKinds 是功能开关作用域的枚举定义。
var ScopeKinds = enum.New("feature.scope", enum.Item(ScopeEveryone), enum.Item(ScopeTenant))

// Schema 为 OpenAPI 生成 ScopeKind 的枚举约束和译文。
func (ScopeKind) Schema(r huma.Registry) *huma.Schema { return contract.EnumSchema(r, ScopeKinds) }

// Mode 是功能开关的设置模式。
type Mode string

const (
	// ModeOn 表示全员开启（租户/主体单独设置优先）。
	ModeOn Mode = Mode(feature.ModeOn)
	// ModeOff 表示全员关闭（租户/主体单独设置优先）。
	ModeOff Mode = Mode(feature.ModeOff)
	// ModeForceOn 表示强制全员开启并覆盖单独设置。
	ModeForceOn Mode = Mode(feature.ModeForceOn)
	// ModeForceOff 表示强制全员关闭并覆盖单独设置（紧急关闭）。
	ModeForceOff Mode = Mode(feature.ModeForceOff)
	// ModePercent 表示按百分比放量（仅用于全员）。
	ModePercent Mode = Mode(feature.ModePercent)
)

// Modes 是全部功能开关设置模式的枚举定义。
var Modes = enum.New("feature.mode",
	enum.Item(ModeOn),
	enum.Item(ModeOff),
	enum.Item(ModeForceOn),
	enum.Item(ModeForceOff),
	enum.Item(ModePercent),
)

// Schema 为 OpenAPI 生成 Mode 的枚举约束和译文。
func (Mode) Schema(r huma.Registry) *huma.Schema { return contract.EnumSchema(r, Modes) }

// TenantInfo 描述按租户覆盖规则中要展示的租户名称与地址标识。
type TenantInfo struct {
	Name string
	Slug string
}

// RuleDTO 是一条生效中的开关设置。
type RuleDTO struct {
	Scope      ScopeKind `json:"scope"`
	TenantID   string    `json:"tenant_id,omitempty"`
	TenantName string    `json:"tenant_name,omitempty"`
	TenantSlug string    `json:"tenant_slug,omitempty"`
	Mode       Mode      `json:"mode"`
	Percent    int       `json:"percent,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// FlagDTO 是一个功能开关及其全员默认规则和租户覆盖列表。
type FlagDTO struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	ByTenant    bool      `json:"by_tenant"`
	DefaultOn   bool      `json:"default_on"`
	Everyone    *RuleDTO  `json:"everyone,omitempty"`
	Overrides   []RuleDTO `json:"overrides" nullable:"false"`
}

// ListOutput 是全部功能开关列表响应。
type ListOutput struct {
	Body struct {
		Items []FlagDTO `json:"items" nullable:"false"`
	}
}

// SetInput 是设置开关状态的请求。
type SetInput struct {
	Name string `path:"name"`
	Body struct {
		Scope    ScopeKind `json:"scope"`
		TenantID string    `json:"tenant_id,omitempty"`
		Mode     Mode      `json:"mode"`
		Percent  int       `json:"percent,omitempty" minimum:"0" maximum:"100"`
	}
}

// ClearInput 是清除开关设置的请求。
type ClearInput struct {
	Name     string    `path:"name"`
	Scope    ScopeKind `query:"scope"`
	TenantID string    `query:"tenant_id"`
}

// FlagOutput 是单个开关详情响应。
type FlagOutput struct {
	Body FlagDTO
}

// Options 配置 featureapi 的路由与扩展行为，零值可用。
type Options struct {
	LookupTenants  func(ctx context.Context, ids []string) (map[string]TenantInfo, error) // 可选：按 ID 批量补充租户名称与 slug
	RecordActivity bool                                                                   // 为 true 时在 Set/Clear 同事务中记录 feature.changed / feature.cleared 操作日志
	PathPrefix     string                                                                 // 可选：路由前缀，默认 "/features"
	Tags           []string                                                               // 可选：OpenAPI 标签，默认 ["feature"]
}

// Handlers 提供功能开关列表、设置与清除的业务动作及 HTTP 处理器。
type Handlers struct {
	db    *bun.DB
	store *feature.Store
	opts  Options
}

// NewHandlers 创建功能开关处理器。离线构造路由时 db 与 store 可为 nil；
// 启用 RecordActivity 时若提供了 store 但 db 为 nil 则 panic。
func NewHandlers(db *bun.DB, store *feature.Store, opts ...Options) *Handlers {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if store != nil && o.RecordActivity && db == nil {
		panic("featureapi: RecordActivity requires non-nil db")
	}
	return &Handlers{db: db, store: store, opts: o}
}

// Register 在 api 上注册功能开关管理接口，protect 保护全部路由。
//
//	GET    /features         功能开关列表（feature-list）
//	PUT    /features/{name}  设置功能开关（feature-set）
//	DELETE /features/{name}  清除功能开关设置（feature-clear）
func Register(api *rest.API, protect func(*huma.Operation), db *bun.DB, store *feature.Store, opts ...Options) {
	if api == nil || protect == nil {
		panic("featureapi: nil API or protect")
	}
	h := NewHandlers(db, store, opts...)
	prefix := cmp.Or(h.opts.PathPrefix, "/features")
	tags := h.opts.Tags
	if len(tags) == 0 {
		tags = []string{"feature"}
	}
	route := func(id, method, path, summary string) huma.Operation {
		op := huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Tags: tags}
		protect(&op)
		return op
	}
	rest.Register(api, route("feature-list", http.MethodGet, prefix, "功能开关列表"), h.List)
	rest.Register(api, route("feature-set", http.MethodPut, prefix+"/{name}", "设置功能开关"), h.Set)
	rest.Register(api, route("feature-clear", http.MethodDelete, prefix+"/{name}", "清除功能开关设置"), h.Clear)
}

// ListAll 返回目录中的全部功能开关及其生效配置。
func (h *Handlers) ListAll(ctx context.Context) ([]FlagDTO, error) {
	catalog := h.store.Catalog()
	grouped, err := h.store.AllSettings(ctx)
	if err != nil {
		return nil, err
	}
	var tenantIDs []string
	for _, f := range catalog {
		for _, item := range grouped[f.Name] {
			if tid := item.Scope.Tenant(); tid != "" && !slices.Contains(tenantIDs, tid) {
				tenantIDs = append(tenantIDs, tid)
			}
		}
	}
	tenants, err := h.lookupTenants(ctx, tenantIDs)
	if err != nil {
		return nil, err
	}
	items := make([]FlagDTO, len(catalog))
	for i, f := range catalog {
		items[i] = buildFlagDTO(ctx, f, grouped[f.Name], tenants)
	}
	return items, nil
}

// List 处理 GET /features。
func (h *Handlers) List(ctx context.Context, _ *struct{}) (*ListOutput, error) {
	items, err := h.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	out := &ListOutput{}
	out.Body.Items = items
	return out, nil
}

// ApplySet 写入功能开关在指定作用域的状态，并返回更新后的开关详情。
func (h *Handlers) ApplySet(ctx context.Context, sub identity.Subject, in SetInput) (FlagDTO, error) {
	f, err := findFlag(h.store, in.Name)
	if err != nil {
		return FlagDTO{}, err
	}
	scope, err := toScope(in.Body.Scope, in.Body.TenantID)
	if err != nil {
		return FlagDTO{}, err
	}
	state, err := toState(in.Body.Mode, in.Body.Percent)
	if err != nil {
		return FlagDTO{}, err
	}
	if h.opts.RecordActivity && h.db != nil {
		err = database.RunInTx(ctx, h.db, nil, func(ctx context.Context, tx database.Tx) error {
			if err := h.store.WithDB(tx).Set(ctx, f, scope, state); err != nil {
				return err
			}
			return activity.Record(ctx, tx, sub, activity.Activity{
				Event: "feature.changed", TargetType: "feature", TargetID: f.Name,
				Properties: map[string]any{
					"name": f.Name, "scope": string(in.Body.Scope),
					"tenant_id": in.Body.TenantID, "mode": string(in.Body.Mode), "percent": in.Body.Percent,
				},
			})
		})
	} else {
		err = h.store.Set(ctx, f, scope, state)
	}
	if err != nil {
		return FlagDTO{}, err
	}
	return h.loadOne(ctx, f)
}

// Set 处理 PUT /features/{name}。
func (h *Handlers) Set(ctx context.Context, in *SetInput) (*FlagOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := h.ApplySet(ctx, sub, *in)
	if err != nil {
		return nil, err
	}
	return &FlagOutput{Body: dto}, nil
}

// ApplyClear 清除功能开关在指定作用域的配置，并返回更新后的开关详情。
func (h *Handlers) ApplyClear(ctx context.Context, sub identity.Subject, in ClearInput) (FlagDTO, error) {
	f, err := findFlag(h.store, in.Name)
	if err != nil {
		return FlagDTO{}, err
	}
	scope, err := toScope(in.Scope, in.TenantID)
	if err != nil {
		return FlagDTO{}, err
	}
	if h.opts.RecordActivity && h.db != nil {
		err = database.RunInTx(ctx, h.db, nil, func(ctx context.Context, tx database.Tx) error {
			if err := h.store.WithDB(tx).Clear(ctx, f, scope); err != nil {
				return err
			}
			return activity.Record(ctx, tx, sub, activity.Activity{
				Event: "feature.cleared", TargetType: "feature", TargetID: f.Name,
				Properties: map[string]any{"name": f.Name, "scope": string(in.Scope), "tenant_id": in.TenantID},
			})
		})
	} else {
		err = h.store.Clear(ctx, f, scope)
	}
	if err != nil {
		return FlagDTO{}, err
	}
	return h.loadOne(ctx, f)
}

// Clear 处理 DELETE /features/{name}。
func (h *Handlers) Clear(ctx context.Context, in *ClearInput) (*FlagOutput, error) {
	sub, _ := identity.FromContext(ctx)
	dto, err := h.ApplyClear(ctx, sub, *in)
	if err != nil {
		return nil, err
	}
	return &FlagOutput{Body: dto}, nil
}

func (h *Handlers) lookupTenants(ctx context.Context, ids []string) (map[string]TenantInfo, error) {
	if len(ids) == 0 || h.opts.LookupTenants == nil {
		return map[string]TenantInfo{}, nil
	}
	tenants, err := h.opts.LookupTenants(ctx, ids)
	if err != nil {
		return nil, err
	}
	if tenants == nil {
		return map[string]TenantInfo{}, nil
	}
	return tenants, nil
}

func (h *Handlers) loadOne(ctx context.Context, f feature.Flag) (FlagDTO, error) {
	s, err := h.store.Settings(ctx, f)
	if err != nil {
		return FlagDTO{}, err
	}
	var tenantIDs []string
	for _, item := range s {
		if tid := item.Scope.Tenant(); tid != "" && !slices.Contains(tenantIDs, tid) {
			tenantIDs = append(tenantIDs, tid)
		}
	}
	tenants, err := h.lookupTenants(ctx, tenantIDs)
	if err != nil {
		return FlagDTO{}, err
	}
	return buildFlagDTO(ctx, f, s, tenants), nil
}

func findFlag(store *feature.Store, name string) (feature.Flag, error) {
	for _, f := range store.Catalog() {
		if f.Name == name {
			return f, nil
		}
	}
	return feature.Flag{}, ErrNotFound.New()
}

func toScope(kind ScopeKind, tenantID string) (feature.Scope, error) {
	switch kind {
	case ScopeEveryone:
		return feature.Everyone, nil
	case ScopeTenant:
		if tenantID == "" {
			return feature.Scope{}, ErrTenantRequired.New(errorx.Field("tenant_id"))
		}
		return feature.Tenant(tenantID), nil
	default:
		return feature.Scope{}, feature.ErrInvalid.New(errorx.Field("scope"))
	}
}

func toState(mode Mode, percent int) (feature.State, error) {
	switch mode {
	case ModeOn:
		return feature.On, nil
	case ModeOff:
		return feature.Off, nil
	case ModeForceOn:
		return feature.ForceOn, nil
	case ModeForceOff:
		return feature.ForceOff, nil
	case ModePercent:
		return feature.Percent(percent), nil
	default:
		return feature.State{}, feature.ErrInvalid.New(errorx.Field("mode"))
	}
}

func buildFlagDTO(ctx context.Context, f feature.Flag, settings []feature.Setting, tenants map[string]TenantInfo) FlagDTO {
	defaultOn := f.Default != nil && f.Default(ctx, identity.Subject{})
	dto := FlagDTO{
		Name:        f.Name,
		Description: f.Description,
		ByTenant:    f.ByTenant,
		DefaultOn:   defaultOn,
		Overrides:   []RuleDTO{},
	}
	for _, s := range settings {
		tid := s.Scope.Tenant()
		if tid == "" && s.Scope.Subject().IsZero() {
			r := RuleDTO{Scope: ScopeEveryone, Mode: Mode(s.State.Mode), Percent: s.State.Percent, UpdatedAt: s.UpdatedAt}
			dto.Everyone = &r
			continue
		}
		if tid != "" {
			info := tenants[tid]
			dto.Overrides = append(dto.Overrides, RuleDTO{
				Scope: ScopeTenant, TenantID: tid, TenantName: info.Name, TenantSlug: info.Slug,
				Mode: Mode(s.State.Mode), UpdatedAt: s.UpdatedAt,
			})
		}
	}
	return dto
}
