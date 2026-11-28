package activityapi_test

import (
	"context"
	"testing"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/activity/activityapi"
	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"
)

func TestActivityAPIListAndResolvers(t *testing.T) {
	t.Parallel()
	db := dbtest.Open(t, activity.Migrations())
	ctx := context.Background()

	actor := identity.Subject{ID: "m1", Type: "member", Tenant: "t1"}
	sys := identity.Subject{Type: identity.System, Tenant: "t1"}

	if err := activity.Record(ctx, db, actor, activity.Activity{
		Event: "settings.updated", TargetType: "settings", TargetID: "general",
		Properties: map[string]any{"changed": []string{"site_name", "logo"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := activity.Record(ctx, db, sys, activity.Activity{
		Event: "team.created", TargetType: "team", TargetID: "team-1",
	}); err != nil {
		t.Fatal(err)
	}

	svc := activityapi.New(db, activityapi.Options{
		ActorNames: func(_ context.Context, refs []identity.Ref) (map[identity.Ref]string, error) {
			return map[identity.Ref]string{{Type: "member", ID: "m1"}: "Alice"}, nil
		},
		TargetNames: func(_ context.Context, tenant string, targets []activityapi.TargetRef) (map[activityapi.TargetRef]string, error) {
			if tenant != "t1" {
				t.Fatalf("unexpected tenant %q", tenant)
			}
			return map[activityapi.TargetRef]string{{Type: "team", ID: "team-1"}: "Support"}, nil
		},
		TargetHref: func(targetType, targetID string) string {
			if targetType == "team" {
				return "/teams/" + targetID
			}
			return ""
		},
	})

	bundle := i18n.MustNew("zh-CN")
	reqCtx := i18n.WithLocale(ctx, bundle, "zh-CN")
	res, err := svc.List(reqCtx, activity.Query{Tenant: "t1", Page: page.OffsetParams{Page: 1, PerPage: 10}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 2 || len(res.Items) != 2 {
		t.Fatalf("unexpected total=%d len=%d", res.Total, len(res.Items))
	}
	// 最新一条为 system 操作
	if res.Items[0].Actor != "系统" || res.Items[0].Href != "/teams/team-1" {
		t.Fatalf("item[0] = %+v", res.Items[0])
	}
	if res.Items[1].Actor != "Alice" {
		t.Fatalf("item[1] = %+v", res.Items[1])
	}

	// 零值分页参数应继承底层标准化后的页码与每页条数。
	zeroRes, err := svc.List(reqCtx, activity.Query{Tenant: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if zeroRes.Page != 1 || zeroRes.PerPage != activity.DefaultPerPage {
		t.Fatalf("zero Page result = (Page=%d, PerPage=%d), want (1, %d)", zeroRes.Page, zeroRes.PerPage, activity.DefaultPerPage)
	}
}
