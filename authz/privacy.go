package authz

import (
	"context"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"
)

// Erase 在 db 中撤销主体 ref 在所有域中的全部角色，用于注销账号。db 通常是注销所在的事务，
// 签名与 privacy.Source 的 Erase 相同。
//
// 有缓存时，db 支持提交后钩子则在外层事务提交之后使缓存失效，是其他事务时返回错误：
// 提交之前删除的缓存可能被并发的读取用旧数据重新填上。
func (s *Store) Erase(ctx context.Context, db bun.IDB, ref identity.Ref) error {
	if err := ref.Validate(); err != nil {
		return errors.Wrap(err, "authz")
	}
	if _, isAC := db.(afterCommitter); (s.cache != nil || s.credentials != nil) && !isAC {
		switch db.(type) {
		case bun.Tx, *bun.Tx:
			return errors.New("authz: erase with Cache or Credentials needs a database.Tx: post-commit hooks must run after commit")
		}
	}
	_, err := db.NewDelete().Model((*assignmentRow)(nil)).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Exec(ctx)
	if err != nil {
		return errors.Wrap(err, "authz: erase")
	}
	if s.cache != nil {
		tag := s.subjectTag(ref)
		afterCommit(ctx, db, func(ctx context.Context) error { return s.cache.Invalidate(ctx, tag) }, "invalidate cached permissions failed")
	}
	if s.credentials != nil {
		afterCommit(ctx, db, func(ctx context.Context) error { return s.credentials.RecheckSubject(ctx, ref) }, "recheck subject credentials failed")
	}
	return nil
}

// Export 在 db 中读取主体 ref 在各个域中的角色，用于导出个人数据；签名与 privacy.Source 的 Export 相同。
// 每个分配是一个对象：tenant（"" 为平台本身，* 为所有租户）、role（角色名称）、assigned_at。
func (s *Store) Export(ctx context.Context, db bun.IDB, ref identity.Ref) (any, error) {
	if err := ref.Validate(); err != nil {
		return nil, errors.Wrap(err, "authz")
	}
	type exported struct {
		Tenant     string    `bun:"tenant"      json:"tenant"`
		Role       string    `bun:"role"        json:"role"`
		AssignedAt time.Time `bun:"assigned_at" json:"assigned_at"`
	}
	out := []exported{}
	err := db.NewSelect().TableExpr("authz_assignments AS a").
		Join("JOIN authz_roles AS r ON r.id = a.role_id").
		ColumnExpr("a.tenant, r.name AS role, a.created_at AS assigned_at").
		Where("a.subject_type = ? AND a.subject_id = ?", ref.Type, ref.ID).
		OrderExpr("a.tenant, r.name").Scan(ctx, &out)
	if err != nil {
		return nil, errors.Wrap(err, "authz: export")
	}
	return out, nil
}
