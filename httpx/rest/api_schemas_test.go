package rest_test

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/activity/activityapi"
	"github.com/go-tenon/tenon/doctor"
	"github.com/go-tenon/tenon/doctor/doctorapi"
	"github.com/go-tenon/tenon/feature/featureapi"
	"github.com/go-tenon/tenon/filesystem"
	"github.com/go-tenon/tenon/filesystem/fileapi"
	"github.com/go-tenon/tenon/httpx/rest"
	"github.com/go-tenon/tenon/notification/notificationapi"
	"github.com/go-tenon/tenon/page"
	"github.com/go-tenon/tenon/queue/queueapi"
	"github.com/go-tenon/tenon/schedule/scheduleapi"
	"github.com/go-tenon/tenon/sheet/exports"
)

func TestFrameworkAPISchemasDoNotCollide(t *testing.T) {
	t.Parallel()

	api := rest.New(chi.NewRouter(), rest.Options{})
	doctorapi.Register(api, rest.Public(), func() []doctor.Group { return nil })
	queueapi.Register(api, rest.Public(), nil, queueapi.Options{})
	scheduleapi.Register(api, rest.Public(), nil, nil)
	featureapi.Register(api, rest.Public(), nil, nil)
	notificationapi.Register(api, rest.Public(), nil, nil)
	fileapi.Register(api, rest.Public(), nil, filesystem.MiB)

	type activityOut struct{ Body page.Offset[activityapi.Item] }
	auditOp := huma.Operation{OperationID: "audit-list", Method: http.MethodGet, Path: "/audit"}
	rest.Public()(&auditOp)
	rest.Register(api, auditOp, func(context.Context, *struct{}) (*activityOut, error) { return nil, nil })

	type exportOut struct{ Body exports.Progress }
	exportOp := huma.Operation{OperationID: "export-get", Method: http.MethodGet, Path: "/exports"}
	rest.Public()(&exportOp)
	rest.Register(api, exportOp, func(context.Context, *struct{}) (*exportOut, error) { return nil, nil })

	schemas := api.OpenAPI().Components.Schemas.Map()
	for _, want := range []string{
		"ActivityItem",
		"NotificationItem",
		"NotificationListOutputBody",
		"FeatureFlagDTO",
		"FeatureListOutputBody",
		"QueueStatus",
		"ScheduleTask",
		"DoctorReport",
		"Progress",
	} {
		if schemas[want] == nil {
			t.Errorf("missing schema %s in %v", want, slices.Collect(maps.Keys(schemas)))
		}
	}
}
