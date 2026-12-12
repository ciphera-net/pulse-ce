package api

import "testing"

// * A flat request count is the wrong unit here: "yesterday's total" and "a year,
// * hourly, six dimensions" are both one request and are not the same load.
func TestQuotaCostUnits(t *testing.T) {
	cases := []struct {
		name string
		cost QuotaCost
		want int64
	}{
		{"a single day, one metric", QuotaCost{Days: 1, ShapeWeight: shapeWeightAggregate}, 1},
		{"a week, one metric", QuotaCost{Days: 7, ShapeWeight: shapeWeightAggregate}, 1},
		{"eight days rounds up to two weeks", QuotaCost{Days: 8, ShapeWeight: shapeWeightAggregate}, 2},
		{"a year of aggregate", QuotaCost{Days: 364, ShapeWeight: shapeWeightAggregate}, 52},
		{"dimensions multiply", QuotaCost{Days: 7, Dimensions: 2, ShapeWeight: shapeWeightAggregate}, 3},
		{"timeseries weighs double", QuotaCost{Days: 7, ShapeWeight: shapeWeightTimeseries}, 2},
		{"breakdown weighs triple", QuotaCost{Days: 7, ShapeWeight: shapeWeightBreakdown}, 3},
		{"export is the heaviest shape", QuotaCost{Days: 7, ShapeWeight: shapeWeightExport}, 20},
		{"filters multiply by five", QuotaCost{Days: 7, ShapeWeight: shapeWeightAggregate, Filtered: true}, 5},
		{
			"the worst realistic case",
			QuotaCost{Days: 364, Dimensions: 5, ShapeWeight: shapeWeightBreakdown, Filtered: true},
			52 * 6 * 3 * 5,
		},

		// * No request is ever free. An unpriced request is an unmetered one, and a
		// * loop of them is exactly the abuse the budget exists to bound.
		{"zero days still costs", QuotaCost{Days: 0, ShapeWeight: shapeWeightAggregate}, 1},
		{"negative days still costs", QuotaCost{Days: -5, ShapeWeight: shapeWeightAggregate}, 1},
		{"a missing shape weight still costs", QuotaCost{Days: 1}, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cost.Units(); got != tc.want {
				t.Errorf("Units() = %d, want %d", got, tc.want)
			}
		})
	}
}

// * A year of hourly export must cost meaningfully more than a day's aggregate,
// * or the budget is not actually bounding anything.
func TestQuotaCost_ExpensiveShapesCostMore(t *testing.T) {
	cheap := QuotaCost{Days: 1, ShapeWeight: shapeWeightAggregate}.Units()
	dear := QuotaCost{Days: 365, Dimensions: 5, ShapeWeight: shapeWeightExport, Filtered: true}.Units()
	if dear <= cheap*100 {
		t.Errorf("the expensive shape costs %d against %d for the cheap one — the spread is too small to bound abuse", dear, cheap)
	}
}
