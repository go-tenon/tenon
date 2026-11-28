package authz_test

import (
	"context"
	"testing"

	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/identity"
)

func TestBatchCountAndRoleNameQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)

	admin := mustRole(t, s, authz.Role{Name: "admin", Permissions: []string{"*"}})
	agent := mustRole(t, s, authz.Role{Tenant: "t1", Name: "agent", Permissions: []string{"articles:read"}})
	t2Role := mustRole(t, s, authz.Role{Tenant: "t2", Name: "t2role", Permissions: []string{"articles:read"}})

	mustAssign(t, s, user("u1"), "t1", admin.ID)
	mustAssign(t, s, user("u1"), "t2", t2Role.ID)
	mustAssign(t, s, user("u1"), "", admin.ID) // 平台域不计入 TenantCounts
	mustAssign(t, s, user("u2"), "t1", agent.ID)

	roleCounts, err := s.RoleMemberCounts(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if roleCounts[admin.ID] != 1 || roleCounts[agent.ID] != 1 {
		t.Fatalf("RoleMemberCounts = %v", roleCounts)
	}

	tenantCounts, err := s.TenantCounts(ctx, []identity.Ref{user("u1"), user("u2"), user("u3")})
	if err != nil {
		t.Fatal(err)
	}
	if tenantCounts[user("u1")] != 2 || tenantCounts[user("u2")] != 1 || tenantCounts[user("u3")] != 0 {
		t.Fatalf("TenantCounts = %v", tenantCounts)
	}

	roleNames, err := s.RoleNames(ctx, "t1", []string{admin.ID, agent.ID, t2Role.ID, "invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if roleNames[admin.ID] != "admin" || roleNames[agent.ID] != "agent" || roleNames[t2Role.ID] != "" {
		t.Fatalf("RoleNames = %v", roleNames)
	}
}
