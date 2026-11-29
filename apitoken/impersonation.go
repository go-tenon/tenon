package apitoken

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"
)

// Impersonate 由操作者 actor 为目标主体 target 签发代为登录令牌（KindImpersonation），返回令牌明文。
// 操作者本身处于代为登录状态时返回 identity.ErrImpersonationForbidden（禁止嵌套代登）。
// 令牌的 Auth 始终为零值，默认有效期为 DefaultImpersonationLifetime（最长 MaxImpersonationLifetime），
// 支持按 opt.Tenant 锁定租户边界并按 opt.Scopes 限制权限（例如只读排查）。
func (s *Store) Impersonate(ctx context.Context, actor identity.Subject, target identity.Ref, opt Impersonation) (string, error) {
	lifetime, idle, joinedScopes, reason, err := validateImpersonation(actor, target, opt)
	if err != nil {
		return "", err
	}
	dev := resolveDevice(ctx, opt.Device)
	now := time.Now().UTC()
	end := now.Add(lifetime)
	sub := identity.Subject{Type: target.Type, ID: target.ID, Impersonator: actor.Ref()}
	r := &row{
		Kind:        KindImpersonation,
		Tenant:      opt.Tenant,
		Scopes:      joinedScopes,
		ReadOnly:    opt.ReadOnly,
		Reason:      reason,
		IdleTimeout: int64(idle / time.Second),
		EndsAt:      end,
		IP:          dev.IP,
		UserAgent:   truncate(dev.UserAgent, maxUserAgent),
		ExpiresAt:   deadline(end, idle, now),
	}
	return s.issue(ctx, sub, r, now)
}

// CreateImpersonationTicket 由操作者 actor 为目标主体 target 签发一次性代为登录交换票据，返回票据明文。
// 票据默认有效期为 DefaultTicketTTL（ttl 为 0 时），最长 MaxTicketTTL。目标域调用 ExchangeImpersonationTicket
// 原子消费票据后换取真正的代为登录令牌并写入目标域的会话 cookie，同源和跨子域/自定义域名均适用。
func (s *Store) CreateImpersonationTicket(ctx context.Context, actor identity.Subject, target identity.Ref, opt Impersonation, ttl time.Duration) (string, error) {
	lifetime, idle, joinedScopes, reason, err := validateImpersonation(actor, target, opt)
	if err != nil {
		return "", err
	}
	if ttl == 0 {
		ttl = DefaultTicketTTL
	}
	if ttl < 0 || ttl > MaxTicketTTL {
		return "", errors.Newf("apitoken: ticket ttl must be between 0 and %s", MaxTicketTTL)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return "", errors.Wrap(err, "apitoken: new ticket id")
	}
	now := time.Now().UTC()
	plain := rand.Text()
	r := &ticketRow{
		ID:               id,
		TicketHash:       hash(plain),
		SubjectType:      string(target.Type),
		SubjectID:        target.ID,
		Tenant:           opt.Tenant,
		ImpersonatorType: string(actor.Type),
		ImpersonatorID:   actor.ID,
		Scopes:           joinedScopes,
		ReadOnly:         opt.ReadOnly,
		Reason:           reason,
		Lifetime:         int64(lifetime / time.Second),
		IdleTimeout:      int64(idle / time.Second),
		ExpiresAt:        now.Add(ttl),
	}
	r.CreatedAt = now
	if _, err := s.db.NewInsert().Model(r).Exec(ctx); err != nil {
		return "", errors.Wrap(err, "apitoken: insert ticket")
	}
	return plain, nil
}

// ExchangeImpersonationTicket 原子消费一次性代为登录交换票据并签发真正的 KindImpersonation 令牌。
// 票据不存在、已被消费或已过期时返回 ErrTicketInvalid。
func (s *Store) ExchangeImpersonationTicket(ctx context.Context, ticket string, d Device) (ExchangedImpersonation, error) {
	if ticket == "" {
		return ExchangedImpersonation{}, ErrTicketInvalid.New()
	}
	now := time.Now().UTC()
	var tr ticketRow
	err := s.db.NewDelete().Model(&tr).
		Where("ticket_hash = ?", hash(ticket)).
		Where("expires_at > ?", now).
		Returning("*").
		Scan(database.Primary(ctx))
	if errors.Is(err, sql.ErrNoRows) {
		return ExchangedImpersonation{}, ErrTicketInvalid.New()
	}
	if err != nil {
		return ExchangedImpersonation{}, errors.Wrap(err, "apitoken: exchange ticket")
	}
	lifetime := time.Duration(tr.Lifetime) * time.Second
	idle := time.Duration(tr.IdleTimeout) * time.Second
	end := now.Add(lifetime)
	target := identity.Ref{Type: identity.SubjectType(tr.SubjectType), ID: tr.SubjectID}
	actor := identity.Ref{Type: identity.SubjectType(tr.ImpersonatorType), ID: tr.ImpersonatorID}
	sub := identity.Subject{Type: target.Type, ID: target.ID, Impersonator: actor}
	d = resolveDevice(ctx, d)
	r := &row{
		Kind:        KindImpersonation,
		Tenant:      tr.Tenant,
		Scopes:      tr.Scopes,
		ReadOnly:    tr.ReadOnly,
		Reason:      tr.Reason,
		IdleTimeout: tr.IdleTimeout,
		EndsAt:      end,
		IP:          d.IP,
		UserAgent:   truncate(d.UserAgent, maxUserAgent),
		ExpiresAt:   deadline(end, idle, now),
	}
	plain, err := s.issue(ctx, sub, r, now)
	if err != nil {
		return ExchangedImpersonation{}, err
	}
	return ExchangedImpersonation{
		Token:    plain,
		Subject:  target,
		Actor:    actor,
		Tenant:   tr.Tenant,
		ReadOnly: tr.ReadOnly,
		Reason:   tr.Reason,
		Lifetime: lifetime,
	}, nil
}

// validateImpersonation 校验代为登录的操作者、目标和时长限制，返回规范化后的参数。
func validateImpersonation(actor identity.Subject, target identity.Ref, opt Impersonation) (lifetime, idle time.Duration, scopes, reason string, err error) {
	if err := actor.Ref().Validate(); err != nil {
		return 0, 0, "", "", errors.Wrap(err, "apitoken: actor")
	}
	if actor.Impersonated() {
		return 0, 0, "", "", identity.ErrImpersonationForbidden.New()
	}
	if err := target.Validate(); err != nil {
		return 0, 0, "", "", errors.Wrap(err, "apitoken: target")
	}
	lifetime = opt.Lifetime
	if lifetime == 0 {
		lifetime = DefaultImpersonationLifetime
	}
	if lifetime < 0 || lifetime > MaxImpersonationLifetime {
		return 0, 0, "", "", errors.Newf("apitoken: impersonation lifetime must be between 0 and %s", MaxImpersonationLifetime)
	}
	idle = opt.IdleTimeout
	if idle == 0 {
		idle = DefaultImpersonationIdleTimeout
	}
	if idle < 0 {
		return 0, 0, "", "", errors.New("apitoken: impersonation idle timeout must not be negative")
	}
	if len(opt.Scopes) > 0 {
		scopes, err = joinScopes(opt.Scopes)
		if err != nil {
			return 0, 0, "", "", err
		}
	}
	reason = truncate(strings.TrimSpace(opt.Reason), maxReason)
	return lifetime, idle, scopes, reason, nil
}
