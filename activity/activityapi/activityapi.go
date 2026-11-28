// Package activityapi 为操作日志查询提供标准的展示 DTO 与分页组装服务：
// 查询 activity.List、批量解析操作人/目标对象名称、补全 name 与 changed 属性，并按当前请求语言翻译为界面可读条目。
package activityapi

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"
)

// TargetRef 唯一标识一条日志指向的业务对象。
type TargetRef struct {
	Type string
	ID   string
}

// Item 是操作日志表格中的一条展示记录，字段与 @go-tenon/ui 的 ActivityLog 组件约定一致。
type Item struct {
	ID           string    `json:"id"`
	Event        string    `json:"event"`
	TargetType   string    `json:"target_type,omitempty"`
	TargetID     string    `json:"target_id,omitempty"`
	Text         string    `json:"text"`
	Actor        string    `json:"actor,omitempty"`
	Impersonator string    `json:"impersonator,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	Href         string    `json:"href,omitempty"`
}

// Options 配置操作日志的批量名称解析器与文案格式化行为。
type Options struct {
	ActorNames     func(ctx context.Context, refs []identity.Ref) (map[identity.Ref]string, error)             // 可选：批量查询操作人与代为操作人姓名
	TargetNames    func(ctx context.Context, tenant string, targets []TargetRef) (map[TargetRef]string, error) // 可选：批量查询目标对象的显示名称
	TargetHref     func(targetType, targetID string) string                                                    // 可选：返回条目跳转路径
	EventPrefix    string                                                                                      // 可选：事件翻译键前缀，默认 "activity."
	SystemActorKey string                                                                                      // 可选：系统操作人的翻译键，默认 "activity.actor.system"
}

// Service 按 Options 分页读取操作日志并转换为界面展示结构。
type Service struct {
	db   bun.IDB
	opts Options
}

// New 创建操作日志展示查询服务。
func New(db bun.IDB, opts Options) *Service {
	return &Service{db: db, opts: opts}
}

// List 按查询条件 q 分页读取操作日志，批量解析操作人与目标对象名称并翻译为当前请求语言。
func (s *Service) List(ctx context.Context, q activity.Query) (page.Offset[Item], error) {
	res, err := activity.List(ctx, s.db, q)
	if err != nil {
		return page.Offset[Item]{}, err
	}
	actors, err := s.resolveActors(ctx, res.Items)
	if err != nil {
		return page.Offset[Item]{}, err
	}
	targets, err := s.resolveTargets(ctx, q.Tenant, res.Items)
	if err != nil {
		return page.Offset[Item]{}, err
	}

	prefix := s.opts.EventPrefix
	if prefix == "" {
		prefix = "activity."
	}
	systemKey := s.opts.SystemActorKey
	if systemKey == "" {
		systemKey = "activity.actor.system"
	}

	items := make([]Item, 0, len(res.Items))
	for _, r := range res.Items {
		props := maps.Clone(r.Properties)
		if props == nil {
			props = map[string]any{}
		}
		if _, ok := props["name"]; !ok {
			if name := targets[TargetRef{Type: r.TargetType, ID: r.TargetID}]; name != "" {
				props["name"] = name
			} else if r.TargetID != "" {
				props["name"] = r.TargetID
			}
		}
		switch ch := props["changed"].(type) {
		case []any:
			parts := make([]string, 0, len(ch))
			for _, v := range ch {
				if str, ok := v.(string); ok && str != "" {
					parts = append(parts, str)
				}
			}
			props["changed"] = strings.Join(parts, ", ")
		case []string:
			props["changed"] = strings.Join(ch, ", ")
		}
		actorName := actors[r.Actor()]
		if actorName == "" && r.Actor().Type == identity.System {
			actorName = i18n.T(ctx, systemKey, nil)
		}
		var href string
		if s.opts.TargetHref != nil {
			href = s.opts.TargetHref(r.TargetType, r.TargetID)
		}
		items = append(items, Item{
			ID:           r.ID.String(),
			Event:        r.Event,
			TargetType:   r.TargetType,
			TargetID:     r.TargetID,
			Text:         i18n.T(ctx, prefix+r.Event, props),
			Actor:        actorName,
			Impersonator: actors[r.Impersonator()],
			CreatedAt:    r.CreatedAt,
			Href:         href,
		})
	}
	return page.NewOffset(items, page.OffsetParams{Page: res.Page, PerPage: res.PerPage}, res.Total), nil
}

func (s *Service) resolveActors(ctx context.Context, rows []activity.Activity) (map[identity.Ref]string, error) {
	if s.opts.ActorNames == nil {
		return map[identity.Ref]string{}, nil
	}
	var refs []identity.Ref
	add := func(ref identity.Ref) {
		if !ref.IsZero() && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	for _, r := range rows {
		add(r.Actor())
		add(r.Impersonator())
	}
	if len(refs) == 0 {
		return map[identity.Ref]string{}, nil
	}
	names, err := s.opts.ActorNames(ctx, refs)
	if err != nil {
		return nil, err
	}
	if names == nil {
		return map[identity.Ref]string{}, nil
	}
	return names, nil
}

func (s *Service) resolveTargets(ctx context.Context, tenant string, rows []activity.Activity) (map[TargetRef]string, error) {
	if s.opts.TargetNames == nil {
		return map[TargetRef]string{}, nil
	}
	var targets []TargetRef
	for _, r := range rows {
		if r.TargetID == "" {
			continue
		}
		ref := TargetRef{Type: r.TargetType, ID: r.TargetID}
		if !slices.Contains(targets, ref) {
			targets = append(targets, ref)
		}
	}
	if len(targets) == 0 {
		return map[TargetRef]string{}, nil
	}
	names, err := s.opts.TargetNames(ctx, tenant, targets)
	if err != nil {
		return nil, err
	}
	if names == nil {
		return map[TargetRef]string{}, nil
	}
	return names, nil
}
