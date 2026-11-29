package loginapi_test

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/hashing"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/login/loginapi"
	"github.com/go-tenon/tenon/v2/ratelimit"
)

var errMemberDisabled = errorx.Define(errorx.Unauthenticated, "member.disabled")

func TestServiceListAndLocalization(t *testing.T) {
	t.Parallel()

	db := dbtest.Open(t, login.Migrations())
	c := crypt.New(crypt.Config{Key: crypt.GenerateKey()})
	var hcfg hashing.Config
	hcfg.SetDefaults()
	hcfg.Driver, hcfg.Bcrypt.Cost = "bcrypt", 4

	var disabled bool
	const memberType identity.SubjectType = "member"
	r := login.New(db, login.Options{
		Type:     memberType,
		Hasher:   hashing.New(hcfg),
		Crypt:    c,
		Attempts: ratelimit.NewMemory(ratelimit.Config{Rate: 10, Interval: time.Minute, Burst: 10}),
		Sends:    ratelimit.NewMemory(ratelimit.Config{Rate: 10, Interval: time.Minute, Burst: 10}),
		Resolve: func(_ context.Context, sub identity.Subject) (identity.Subject, error) {
			if disabled {
				return identity.Subject{}, errMemberDisabled.New()
			}
			return sub, nil
		},
	})

	alice := identity.Ref{Type: memberType, ID: "m-1"}
	ctx := identity.WithClient(context.Background(), identity.Client{IP: "203.0.113.5", UserAgent: "Chrome/130"})
	if err := r.Attach(ctx, db, alice, login.Email("alice@example.com"), true); err != nil {
		t.Fatal(err)
	}
	if err := r.SetPassword(ctx, db, alice, "secret-1234"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Password(ctx, login.Email("alice@example.com"), "wrong"); !errors.Is(err, login.ErrInvalidCredentials) {
		t.Fatalf("wrong pass err = %v", err)
	}
	disabled = true
	if _, err := r.Password(ctx, login.Email("alice@example.com"), "secret-1234"); !errors.Is(err, errMemberDisabled) {
		t.Fatalf("disabled err = %v", err)
	}
	disabled = false
	if _, err := r.Password(ctx, login.Email("alice@example.com"), "secret-1234"); err != nil {
		t.Fatal(err)
	}

	bundle, err := i18n.New("zh-CN", fstest.MapFS{
		"zh-CN.yaml": {Data: []byte("member.disabled: 成员账号已停用\n")},
		"en.yaml":    {Data: []byte("member.disabled: Member account is disabled\n")},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := loginapi.New(db, loginapi.Options{
		SubjectNames: func(_ context.Context, refs []identity.Ref) (map[identity.Ref]string, error) {
			return map[identity.Ref]string{alice: "Alice"}, nil
		},
	})

	zhRes, err := svc.List(i18n.WithLocale(ctx, bundle, "zh-CN"), login.EventQuery{SubjectType: memberType})
	if err != nil {
		t.Fatal(err)
	}
	if len(zhRes.Items) != 3 {
		t.Fatalf("zh items = %d, want 3", len(zhRes.Items))
	}
	if zhRes.Items[0].SubjectName != "Alice" || zhRes.Items[0].EventLabel != "登录成功" || zhRes.Items[0].MethodLabel != "密码" {
		t.Fatalf("zh item[0] = %+v", zhRes.Items[0])
	}
	if zhRes.Items[1].ReasonLabel != "成员账号已停用" {
		t.Fatalf("zh item[1] reason = %q, want 成员账号已停用", zhRes.Items[1].ReasonLabel)
	}
	if zhRes.Items[2].ReasonLabel != "密码错误" {
		t.Fatalf("zh item[2] reason = %q, want 密码错误", zhRes.Items[2].ReasonLabel)
	}

	enRes, err := svc.List(i18n.WithLocale(ctx, bundle, "en"), login.EventQuery{SubjectType: memberType})
	if err != nil {
		t.Fatal(err)
	}
	if enRes.Items[0].EventLabel != "Signed in" || enRes.Items[0].MethodLabel != "Password" {
		t.Fatalf("en item[0] = %+v", enRes.Items[0])
	}
	if enRes.Items[1].ReasonLabel != "Member account is disabled" {
		t.Fatalf("en item[1] reason = %q", enRes.Items[1].ReasonLabel)
	}
	if enRes.Items[2].ReasonLabel != "Wrong password" {
		t.Fatalf("en item[2] reason = %q", enRes.Items[2].ReasonLabel)
	}
}
