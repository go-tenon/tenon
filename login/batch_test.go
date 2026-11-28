package login_test

import (
	"context"
	"slices"
	"testing"

	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
)

func TestIdentifiersManyAndSearchSubjectIDs(t *testing.T) {
	t.Parallel()
	e := newRealm(t, login.Options{})
	db, realm := e.db, e.realm
	ctx := context.Background()
	u1 := identity.Ref{Type: customer, ID: "u1"}
	u2 := identity.Ref{Type: customer, ID: "u2"}
	if err := realm.Attach(ctx, db, u1, login.Email("Alice@Example.com"), true); err != nil {
		t.Fatal(err)
	}
	if err := realm.Attach(ctx, db, u2, login.Email("bob@example.com"), true); err != nil {
		t.Fatal(err)
	}
	if err := realm.Attach(ctx, db, u2, login.Username("bobby"), true); err != nil {
		t.Fatal(err)
	}

	got, err := realm.IdentifiersMany(ctx, []string{"u1", "u2", "missing"}, login.KindEmail)
	if err != nil {
		t.Fatal(err)
	}
	if got["u1"] != "alice@example.com" || got["u2"] != "bob@example.com" || len(got) != 2 {
		t.Fatalf("IdentifiersMany = %v", got)
	}

	ids, err := realm.SearchSubjectIDs(ctx, login.KindEmail, "LIC")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []string{"u1"}) {
		t.Fatalf("SearchSubjectIDs = %v", ids)
	}
}
