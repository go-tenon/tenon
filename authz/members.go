package authz

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"
)

// Assign 给主体 ref 在 tenant 这个域中分配 roleID，幂等。roleID 的角色属于其他租户时返回 ErrInvalid，
// 角色不存在时返回 ErrRoleNotFound；只分配单个全局或当前租户角色时也可以使用它。
func (s *Store) Assign(ctx context.Context, ref identity.Ref, tenant, roleID string) error {
	if ref.Validate() != nil {
		return ErrInvalid.New(errorx.Field("subject"))
	}
	rid, err := uuid.Parse(roleID)
	if err != nil {
		return ErrRoleNotFound.New()
	}
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSubject(ctx, tx, tenant, ref); err != nil {
			return err
		}
		// 用 FOR SHARE 锁住角色行：多个并发 Assign 互不阻塞，且与 DeleteRole 的 FOR UPDATE 互斥。
		var role roleRow
		if err := tx.NewSelect().Model(&role).Column("tenant").Where("id = ?", rid).For("SHARE").Scan(ctx); errors.Is(err, sql.ErrNoRows) {
			return ErrRoleNotFound.New()
		} else if err != nil {
			return errors.Wrap(err, "authz: load role")
		}
		if role.Tenant != "" && role.Tenant != tenant {
			return ErrInvalid.New(errorx.Field("tenant"))
		}
		row := &assignmentRow{SubjectType: string(ref.Type), SubjectID: ref.ID, Tenant: tenant, RoleID: rid, CreatedAt: time.Now().UTC()}
		_, err := tx.NewInsert().Model(row).On("CONFLICT DO NOTHING").Exec(ctx)
		return errors.Wrap(err, "authz: assign")
	})
	if err != nil {
		return err
	}
	s.invalidate(ctx, s.subjectTag(ref))
	s.recheckSubject(ctx, ref)
	return nil
}

// SetRoles 在事务中原子替换主体 ref 在 tenant 中的全部角色为 roleIDs：roleIDs 为空时等同于清空该域角色。
// 通过对主体与租户加事务级咨询锁，避免并发改角色或分配角色时产生重复或幽灵角色；
// 对角色行按 ID 升序加 FOR SHARE 锁，与并发的 DeleteRole 互斥。
func (s *Store) SetRoles(ctx context.Context, ref identity.Ref, tenant string, roleIDs ...string) error {
	if ref.Validate() != nil {
		return ErrInvalid.New(errorx.Field("subject"))
	}
	rids := make([]uuid.UUID, 0, len(roleIDs))
	seen := make(map[uuid.UUID]struct{}, len(roleIDs))
	for _, raw := range roleIDs {
		rid, err := uuid.Parse(raw)
		if err != nil {
			return ErrRoleNotFound.New()
		}
		if _, dup := seen[rid]; dup {
			continue
		}
		seen[rid] = struct{}{}
		rids = append(rids, rid)
	}
	slices.SortFunc(rids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSubject(ctx, tx, tenant, ref); err != nil {
			return err
		}
		if len(rids) > 0 {
			var roles []roleRow
			if err := tx.NewSelect().Model(&roles).Column("id", "tenant").
				Where("id IN (?)", bun.List(rids)).OrderExpr("id").For("SHARE").Scan(ctx); err != nil {
				return errors.Wrap(err, "authz: load roles")
			}
			if len(roles) != len(rids) {
				return ErrRoleNotFound.New()
			}
			for _, role := range roles {
				if role.Tenant != "" && role.Tenant != tenant {
					return ErrInvalid.New(errorx.Field("tenant"))
				}
			}
		}
		if _, err := tx.NewDelete().Model((*assignmentRow)(nil)).
			Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Where("tenant = ?", tenant).Exec(ctx); err != nil {
			return errors.Wrap(err, "authz: clear assignments")
		}
		if len(rids) == 0 {
			return nil
		}
		now := time.Now().UTC()
		rows := make([]assignmentRow, len(rids))
		for i, rid := range rids {
			rows[i] = assignmentRow{SubjectType: string(ref.Type), SubjectID: ref.ID, Tenant: tenant, RoleID: rid, CreatedAt: now}
		}
		_, err := tx.NewInsert().Model(&rows).Exec(ctx)
		return errors.Wrap(err, "authz: set roles")
	})
	if err != nil {
		return err
	}
	s.invalidate(ctx, s.subjectTag(ref))
	s.recheckSubject(ctx, ref)
	return nil
}

// lockSubject 在事务 tx 中按租户与主体加事务级咨询锁，串行化同一主体在同一域下的并发角色变更。
func lockSubject(ctx context.Context, tx bun.Tx, tenant string, ref identity.Ref) error {
	key := "authz:" + lengthPrefixed(tenant, string(ref.Type), ref.ID)
	_, err := tx.NewRaw("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", key).Exec(ctx)
	return errors.Wrap(err, "authz: lock subject")
}

// Unassign 撤销主体 ref 在 tenant 这个域中的 roleID；确实删除了分配记录时使缓存失效并通知复查凭据。
func (s *Store) Unassign(ctx context.Context, ref identity.Ref, tenant, roleID string) error {
	rid, err := uuid.Parse(roleID)
	if err != nil {
		return ErrRoleNotFound.New()
	}
	res, err := s.db.NewDelete().Model((*assignmentRow)(nil)).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Where("tenant = ?", tenant).Where("role_id = ?", rid).Exec(ctx)
	if err != nil {
		return errors.Wrap(err, "authz: unassign")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return errors.Wrap(err, "authz: unassign")
	}
	if n > 0 {
		s.invalidate(ctx, s.subjectTag(ref))
		s.recheckSubject(ctx, ref)
	}
	return nil
}

// RemoveMember 撤销主体 ref 在 tenant 中的全部角色，返回撤销的个数，例如把成员移出租户；
// 确实删除了分配记录时使缓存失效并通知复查凭据。
func (s *Store) RemoveMember(ctx context.Context, ref identity.Ref, tenant string) (int, error) {
	res, err := s.db.NewDelete().Model((*assignmentRow)(nil)).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Where("tenant = ?", tenant).Exec(ctx)
	if err != nil {
		return 0, errors.Wrap(err, "authz: remove member")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, errors.Wrap(err, "authz: remove member")
	}
	if n > 0 {
		s.invalidate(ctx, s.subjectTag(ref))
		s.recheckSubject(ctx, ref)
	}
	return int(n), nil
}

// RolesOf 返回主体 ref 在 tenant 这个域中直接分配的角色，不包括 AllTenants 中的角色。
func (s *Store) RolesOf(ctx context.Context, ref identity.Ref, tenant string) ([]Role, error) {
	if ref.IsZero() {
		return nil, nil
	}
	members, err := s.members(ctx, tenant, ref)
	if err != nil || len(members) == 0 {
		return nil, err
	}
	return members[0].Roles, nil
}

// Members 返回在 tenant 这个域中有角色的全部主体及其角色，按主体的类型和 ID 排序，供成员管理界面使用。
func (s *Store) Members(ctx context.Context, tenant string) ([]Member, error) {
	return s.members(ctx, tenant, identity.Ref{})
}

// members 返回 tenant 中的成员；ref 不为零值时只返回这个主体。
func (s *Store) members(ctx context.Context, tenant string, ref identity.Ref) ([]Member, error) {
	q := s.db.NewSelect().Model((*assignmentRow)(nil)).Column("subject_type", "subject_id", "role_id").Where("tenant = ?", tenant)
	if !ref.IsZero() {
		q = q.Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID)
	}
	var rows []assignmentRow
	if err := q.Scan(ctx, &rows); err != nil {
		return nil, errors.Wrap(err, "authz: members")
	}
	if len(rows) == 0 {
		return nil, nil
	}
	seen := make(map[uuid.UUID]struct{}, len(rows))
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		if _, dup := seen[r.RoleID]; !dup {
			seen[r.RoleID] = struct{}{}
			ids = append(ids, r.RoleID)
		}
	}
	roles, err := loadRoles(ctx, s.db, s.db.NewSelect().Model((*roleRow)(nil)).Where("id IN (?)", bun.List(ids)))
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Role, len(roles))
	for _, r := range roles {
		byID[r.ID] = r
	}
	bySubject := map[identity.Ref][]Role{}
	for _, r := range rows {
		role, ok := byID[r.RoleID.String()]
		if !ok {
			continue
		}
		subj := identity.Ref{Type: identity.SubjectType(r.SubjectType), ID: r.SubjectID}
		bySubject[subj] = append(bySubject[subj], role)
	}
	members := make([]Member, 0, len(bySubject))
	for subj, roles := range bySubject {
		slices.SortFunc(roles, func(a, b Role) int {
			return cmp.Or(cmp.Compare(a.Tenant, b.Tenant), cmp.Compare(cmp.Or(a.Name, a.Code), cmp.Or(b.Name, b.Code)))
		})
		members = append(members, Member{Subject: subj, Roles: roles})
	}
	slices.SortFunc(members, func(a, b Member) int {
		return cmp.Or(cmp.Compare(a.Subject.Type, b.Subject.Type), cmp.Compare(a.Subject.ID, b.Subject.ID))
	})
	return members, nil
}

// Tenants 返回主体 ref 有角色的全部租户，按 ID 排序，不包括平台和 AllTenants，供租户切换界面使用。
func (s *Store) Tenants(ctx context.Context, ref identity.Ref) ([]string, error) {
	var tenants []string
	err := s.db.NewSelect().Model((*assignmentRow)(nil)).Distinct().Column("tenant").
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Where("tenant NOT IN (?)", bun.List([]string{"", AllTenants})).
		OrderExpr("tenant").Scan(ctx, &tenants)
	return tenants, errors.Wrap(err, "authz: tenants")
}

// RoleMemberCounts 统计域 tenant 中每个角色分配给多少个主体，返回 role_id -> count 映射。
func (s *Store) RoleMemberCounts(ctx context.Context, tenant string) (map[string]int, error) {
	var rows []struct {
		RoleID uuid.UUID `bun:"role_id"`
		Count  int       `bun:"count"`
	}
	err := s.db.NewSelect().Model((*assignmentRow)(nil)).
		Column("role_id").
		ColumnExpr("COUNT(DISTINCT (subject_type, subject_id)) AS count").
		Where("tenant = ?", tenant).
		GroupExpr("role_id").
		Scan(ctx, &rows)
	if err != nil {
		return nil, errors.Wrap(err, "authz: role member counts")
	}
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.RoleID.String()] = r.Count
	}
	return out, nil
}

// TenantCounts 批量统计一组主体 refs 各自加入了多少个租户（不包含平台域 "" 与 AllTenants），返回 ref -> count 映射。
func (s *Store) TenantCounts(ctx context.Context, refs []identity.Ref) (map[identity.Ref]int, error) {
	out := make(map[identity.Ref]int, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	byType := map[identity.SubjectType][]string{}
	for _, ref := range refs {
		if !ref.IsZero() {
			byType[ref.Type] = append(byType[ref.Type], ref.ID)
		}
	}
	for typ, ids := range byType {
		var rows []struct {
			SubjectID string `bun:"subject_id"`
			Count     int    `bun:"count"`
		}
		err := s.db.NewSelect().Model((*assignmentRow)(nil)).
			Column("subject_id").
			ColumnExpr("COUNT(DISTINCT tenant) AS count").
			Where("subject_type = ? AND subject_id IN (?)", typ, bun.List(ids)).
			Where("tenant NOT IN (?)", bun.List([]string{"", AllTenants})).
			GroupExpr("subject_id").
			Scan(ctx, &rows)
		if err != nil {
			return nil, errors.Wrap(err, "authz: tenant counts")
		}
		for _, r := range rows {
			out[identity.Ref{Type: typ, ID: r.SubjectID}] = r.Count
		}
	}
	return out, nil
}

// RoleNames 批量返回在域 tenant 中（或全局域 "" 中）指定角色 ids 对应的角色名称（名称为空时退回 Code），返回 role_id -> name 映射。
func (s *Store) RoleNames(ctx context.Context, tenant string, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	parsed := make([]uuid.UUID, 0, len(ids))
	for _, raw := range ids {
		if id, err := uuid.Parse(raw); err == nil {
			parsed = append(parsed, id)
		}
	}
	if len(parsed) == 0 {
		return out, nil
	}
	var rows []roleRow
	q := s.db.NewSelect().Model(&rows).Column("id", "code", "name").Where("id IN (?)", bun.List(parsed))
	if tenant == "" {
		q = q.Where("tenant = ''")
	} else {
		q = q.Where("(tenant = ? OR tenant = '')", tenant)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "authz: role names")
	}
	for _, r := range rows {
		out[r.ID.String()] = cmp.Or(r.Name, r.Code)
	}
	return out, nil
}
