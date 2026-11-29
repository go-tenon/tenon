package login_test

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/page"
	"github.com/go-tenon/tenon/v2/ratelimit"
)

var errAccountDisabledTest = errorx.Define(errorx.Unauthenticated, "test.account_disabled")

func TestAuthEventsPasswordAndQuery(t *testing.T) {
	t.Parallel()

	db := dbtest.Open(t, login.Migrations())
	c := crypt.New(crypt.Config{Key: appKey})
	var disabled bool
	box := &mailbox{}
	r := login.New(db, login.Options{
		Type:     customer,
		Hasher:   hasher(4),
		Crypt:    c,
		Send:     box.send,
		Attempts: ratelimit.NewMemory(ratelimit.Config{Rate: 2, Interval: time.Minute, Burst: 2}),
		Sends:    ratelimit.NewMemory(ratelimit.Config{Rate: 10, Interval: time.Minute, Burst: 10}),
		Resolve: func(_ context.Context, sub identity.Subject) (identity.Subject, error) {
			if disabled {
				return identity.Subject{}, errAccountDisabledTest.New()
			}
			return sub, nil
		},
	})

	alice := identity.Ref{Type: customer, ID: "alice-1"}
	ctx := context.Background()
	if err := r.Attach(ctx, db, alice, login.Email("alice@example.com"), true); err != nil {
		t.Fatal(err)
	}
	if err := r.SetPassword(ctx, db, alice, "correct-pass-1"); err != nil {
		t.Fatal(err)
	}

	reqCtx := identity.WithClient(logging.WithRequestID(ctx, "req-100"), identity.Client{
		IP:        "203.0.113.8",
		UserAgent: "TenonTest/1.0",
	})

	// 1. 未知邮箱登录失败
	if _, err := r.Password(reqCtx, login.Email("nobody@example.com"), "wrong"); !errors.Is(err, login.ErrInvalidCredentials) {
		t.Fatalf("unknown email err = %v", err)
	}
	// 2. 密码错误两次，第三次触发限流
	if _, err := r.Password(reqCtx, login.Email("alice@example.com"), "wrong-1"); !errors.Is(err, login.ErrInvalidCredentials) {
		t.Fatalf("wrong pass 1 err = %v", err)
	}
	if _, err := r.Password(reqCtx, login.Email("alice@example.com"), "wrong-2"); !errors.Is(err, login.ErrInvalidCredentials) {
		t.Fatalf("wrong pass 2 err = %v", err)
	}
	if _, err := r.Password(reqCtx, login.Email("alice@example.com"), "correct-pass-1"); !errors.Is(err, ratelimit.ErrExceeded) {
		t.Fatalf("rate limited err = %v", err)
	}

	// 通过重置密码清空失败计数，同时产生 password_reset 事件
	reqID, err := r.SendCode(reqCtx, login.Reset, login.Email("alice@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	code := box.last(t, login.Email("alice@example.com"))
	ver, err := r.VerifyCode(reqCtx, reqID, code.Code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ResetPassword(reqCtx, ver.Proof, "new-pass-2"); err != nil {
		t.Fatal(err)
	}

	// 3. Resolve 拒绝（账号停用）
	disabled = true
	if _, err := r.Password(reqCtx, login.Email("alice@example.com"), "new-pass-2"); !errors.Is(err, errAccountDisabledTest) {
		t.Fatalf("disabled err = %v", err)
	}
	disabled = false

	// 4. 登录成功与退出登录
	out, err := r.Password(reqCtx, login.Email("alice@example.com"), "new-pass-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.RecordSignOut(reqCtx, out.Subject); err != nil {
		t.Fatal(err)
	}

	// 全量查询应记录全部 8 条事件（按时间从新到旧）
	all, err := login.ListEvents(ctx, db, login.EventQuery{SubjectType: customer})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 8 || len(all.Items) != 8 {
		t.Fatalf("all events = %d (total %d), want 8", len(all.Items), all.Total)
	}
	wantSeq := []struct {
		event  login.EventKind
		reason string
		subID  string
	}{
		{login.EventSignedOut, "", "alice-1"},
		{login.EventSignedIn, "", "alice-1"},
		{login.EventSignInFailed, "test.account_disabled", "alice-1"},
		{login.EventPasswordReset, "", "alice-1"},
		{login.EventSignInFailed, login.ReasonRateLimited, "alice-1"},
		{login.EventSignInFailed, login.ReasonWrongPassword, "alice-1"},
		{login.EventSignInFailed, login.ReasonWrongPassword, "alice-1"},
		{login.EventSignInFailed, login.ReasonUnknownIdentifier, ""},
	}
	for i, w := range wantSeq {
		got := all.Items[i]
		if got.Event != w.event || got.Reason != w.reason || got.SubjectID != w.subID {
			t.Errorf("item[%d] = (%s, %s, %q), want (%s, %s, %q)", i, got.Event, got.Reason, got.SubjectID, w.event, w.reason, w.subID)
		}
		if got.IP != "203.0.113.8" || got.UserAgent != "TenonTest/1.0" || got.RequestID != "req-100" {
			t.Errorf("item[%d] meta = ip:%q ua:%q req:%q", i, got.IP, got.UserAgent, got.RequestID)
		}
	}

	// 按 SubjectIDs 过滤（排除未知邮箱探测）
	byIDs, err := login.ListEvents(ctx, db, login.EventQuery{
		SubjectType: customer,
		SubjectIDs:  []string{"alice-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if byIDs.Total != 7 {
		t.Fatalf("byIDs total = %d, want 7", byIDs.Total)
	}

	// 非 nil 空切片 SubjectIDs 必须返回空结果，不泄露全表
	empty, err := login.ListEvents(ctx, db, login.EventQuery{
		SubjectType: customer,
		SubjectIDs:  []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Total != 0 || len(empty.Items) != 0 {
		t.Fatalf("empty subjectIDs returned %+v", empty)
	}

	// 按 Event、Method、Identifier 模糊查询、IP 筛选与分页
	failed, err := login.ListEvents(ctx, db, login.EventQuery{
		SubjectType: customer,
		Event:       login.EventSignInFailed,
		Method:      login.MethodPassword,
		Identifier:  "ALICE@",
		IP:          "203.0.113.8",
		Page:        page.OffsetParams{Page: 1, PerPage: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if failed.Total != 4 || len(failed.Items) != 2 {
		t.Fatalf("failed query = len:%d total:%d, want len:2 total:4", len(failed.Items), failed.Total)
	}

	// ExportEvents 返回按时间从旧到新的个人认证记录
	exported, err := login.ExportEvents(ctx, db, alice)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}
	var exportedList []map[string]any
	if err := json.Unmarshal(raw, &exportedList); err != nil {
		t.Fatal(err)
	}
	if len(exportedList) != 7 {
		t.Fatalf("exported len = %d, want 7", len(exportedList))
	}
	if exportedList[0]["event"] != string(login.EventSignInFailed) || exportedList[6]["event"] != string(login.EventSignedOut) {
		t.Fatalf("exported order unexpected: first=%v last=%v", exportedList[0]["event"], exportedList[6]["event"])
	}
}

func TestAuthEventsTwoFactorAndCleanup(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		db := dbtest.Open(t, login.Migrations())
		c := crypt.New(crypt.Config{Key: appKey})
		r := login.New(db, login.Options{
			Type:     customer,
			Hasher:   hasher(4),
			Crypt:    c,
			Issuer:   "Tenon",
			Attempts: ratelimit.NewMemory(ratelimit.Config{Rate: 10, Interval: time.Minute, Burst: 10}),
			Sends:    ratelimit.NewMemory(ratelimit.Config{Rate: 10, Interval: time.Minute, Burst: 10}),
		})

		ctx := identity.WithClient(context.Background(), identity.Client{IP: "198.51.100.3", UserAgent: "CLI"})
		bob := identity.Ref{Type: customer, ID: "bob-1"}
		if err := r.Attach(ctx, db, bob, login.Email("bob@example.com"), true); err != nil {
			t.Fatal(err)
		}
		if err := r.SetPassword(ctx, db, bob, "bob-pass-123"); err != nil {
			t.Fatal(err)
		}
		setup, err := r.SetupTOTP(ctx, db, bob, "bob@example.com")
		if err != nil {
			t.Fatal(err)
		}
		key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(setup.Secret)
		if err != nil {
			t.Fatal(err)
		}
		codes, err := r.ConfirmTOTP(ctx, db, bob, login.TOTP(key, time.Now().Unix()/30))
		if err != nil {
			t.Fatal(err)
		}

		// 密码通过进入 Pending（不记 signed_in）
		out, err := r.Password(ctx, login.Email("bob@example.com"), "bob-pass-123")
		if err != nil || out.Pending == "" {
			t.Fatalf("password pending = %+v err=%v", out, err)
		}
		// 输错一次 2FA 验证码
		if _, err := r.TwoFactor(ctx, out.Pending, "000000"); !errors.Is(err, login.ErrInvalidCode) {
			t.Fatalf("bad totp err = %v", err)
		}
		// 用恢复码完成 2FA 登录
		if _, err := r.TwoFactor(ctx, out.Pending, codes[0]); err != nil {
			t.Fatalf("recovery two factor err = %v", err)
		}
		// 关闭二次验证
		if err := r.DisableTwoFactor(ctx, db, bob); err != nil {
			t.Fatal(err)
		}

		got, err := login.ListEvents(ctx, db, login.EventQuery{SubjectType: customer, SubjectID: "bob-1"})
		if err != nil {
			t.Fatal(err)
		}
		if got.Total != 4 {
			t.Fatalf("bob events total = %d, want 4", got.Total)
		}
		if got.Items[0].Event != login.EventTwoFactorDisabled ||
			got.Items[1].Event != login.EventSignedIn || got.Items[1].Method != "password recovery" || got.Items[1].Identifier != "bob@example.com" ||
			got.Items[2].Event != login.EventSignInFailed || got.Items[2].Reason != login.ReasonInvalidCode ||
			got.Items[3].Event != login.EventTwoFactorEnabled {
			t.Fatalf("unexpected events: %+v", got.Items)
		}

		// 按 Method 筛选能同时匹配复合方式中的单个方式
		byRecovery, err := login.ListEvents(ctx, db, login.EventQuery{SubjectType: customer, Method: login.MethodRecovery})
		if err != nil {
			t.Fatal(err)
		}
		if byRecovery.Total != 1 {
			t.Fatalf("byRecovery total = %d, want 1", byRecovery.Total)
		}

		// 时间前进 190 天后，180 天保留期的 CleanupEvents 应清除这些历史记录
		time.Sleep(190 * 24 * time.Hour)
		deleted, err := login.CleanupEvents(db, 180*24*time.Hour)(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		if deleted != 4 {
			t.Fatalf("deleted = %d, want 4", deleted)
		}
		after, err := login.ListEvents(ctx, db, login.EventQuery{SubjectType: customer})
		if err != nil {
			t.Fatal(err)
		}
		if after.Total != 0 {
			t.Fatalf("after cleanup total = %d, want 0", after.Total)
		}
	})
}
