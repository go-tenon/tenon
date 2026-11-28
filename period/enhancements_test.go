package period_test

import (
	"slices"
	"testing"

	"github.com/go-tenon/tenon/v2/period"
)

func TestBucketExprAndFillSeriesMap(t *testing.T) {
	t.Parallel()
	for gran, want := range map[period.Granularity]string{
		period.Hour:  "to_char(date_trunc('hour', created_at AT TIME ZONE ?), 'YYYY-MM-DD HH24:MI')",
		period.Day:   "to_char(date_trunc('day', created_at AT TIME ZONE ?), 'YYYY-MM-DD')",
		period.Week:  "to_char(date_trunc('week', created_at AT TIME ZONE ?), 'YYYY-MM-DD')",
		period.Month: "to_char(date_trunc('month', created_at AT TIME ZONE ?), 'YYYY-MM-DD')",
	} {
		w := period.Window{Granularity: gran}
		if got := w.BucketExpr("created_at"); got != want {
			t.Fatalf("%s: got %q, want %q", gran, got, want)
		}
	}

	w, err := period.Resolve(period.Params{From: "2026-11-01", To: "2026-11-03"}, period.Options{})
	if err != nil {
		t.Fatal(err)
	}
	type item struct {
		Bucket string
		Total  int
	}
	got := period.FillSeriesMap(w, map[string]item{"2026-11-02": {Bucket: "2026-11-02", Total: 9}}, func(b string) item {
		return item{Bucket: b}
	})
	want := []item{{Bucket: "2026-11-01"}, {Bucket: "2026-11-02", Total: 9}, {Bucket: "2026-11-03"}}
	if !slices.Equal(got, want) {
		t.Fatalf("FillSeriesMap = %+v, want %+v", got, want)
	}
}
