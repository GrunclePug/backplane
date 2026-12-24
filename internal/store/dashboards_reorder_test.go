package store

import (
	"context"
	"slices"
	"sync"
	"testing"
)

// Concurrent reorders must serialize: the result is one of the two serial
// outcomes, never a lost update where one move overwrites the other.
func TestReorderDashboardWidgetConcurrent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for range 20 {
		st := openTestStore(t)
		d, err := st.CreateDashboard(ctx, Dashboard{Name: "reorder"})
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, title := range []string{"A", "B", "C"} {
			id, err := st.CreateDashboardWidget(ctx, DashboardWidget{DashboardID: d.ID, Title: title, Kind: "clock"})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		a, b, c := ids[0], ids[1], ids[2]

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, id := range []int64{b, c} {
			wg.Go(func() { errs[i] = st.ReorderDashboardWidget(ctx, d.ID, id, "up") })
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("reorder: %v", err)
			}
		}

		widgets, err := st.ListDashboardWidgets(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, w := range widgets {
			got = append(got, w.ID)
		}
		// B up then C up: B C A. C up then B up: A B C.
		if !slices.Equal(got, []int64{b, c, a}) && !slices.Equal(got, []int64{a, b, c}) {
			t.Fatalf("order after concurrent reorders = %v, want a serial outcome (A=%d B=%d C=%d)", got, a, b, c)
		}
	}
}
