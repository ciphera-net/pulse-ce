package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// * An inverted range used to yield a header-only CSV with a 200. A caller whose
// * from/to were swapped loaded nothing and reconciled to zero forever, with no
// * signal — the exact "silent failure" the engineering rules forbid.
func TestParseDateRangeExport_RejectsInvertedRange(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name      string
		from, to  string
		wantError bool
	}{
		{"normal range", "2026-08-01", "2026-08-07", false},
		{"single day", "2026-08-07", "2026-08-07", false},
		{"inverted by one day", "2026-08-07", "2026-08-06", true},
		{"inverted by a year", "2026-08-07", "2025-08-07", true},
		{"missing both", "", "", true},
		{"missing to", "2026-08-01", "", true},
		{"over the 366-day cap", "2024-01-01", "2026-08-07", true},
		{"bad format", "07-08-2026", "08-08-2026", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/?from="+tc.from+"&to="+tc.to, nil)

			_, _, err := parseDateRangeExport(c, "UTC")
			if tc.wantError && err == nil {
				t.Errorf("from=%q to=%q: expected an error, got nil", tc.from, tc.to)
			}
			if !tc.wantError && err != nil {
				t.Errorf("from=%q to=%q: expected no error, got %v", tc.from, tc.to, err)
			}
		})
	}
}

// * The end boundary has to survive the trip into Postgres.
// *
// * parseDateRangeExport returns "end of the last requested day" as an instant,
// * and the queries downstream cast it with ($3 AT TIME ZONE tz)::date to bound a
// * generate_series. Postgres timestamps hold MICROSECONDS and round rather than
// * truncate, so an end of 23:59:59.999999999 is stored as the next day at
// * 00:00:00 and the series emits one extra day. Against production on
// * 07-08-2026, from=2026-08-01&to=2026-08-02 returned three rows of CSV while
// * /stats over the same range returned the correct two-day total.
// *
// * time.Round(time.Microsecond) models exactly what the driver hands over and
// * what Postgres then stores, so this fails on a nanosecond boundary without
// * needing a database. The DB-backed companion is
// * TestTimeSeriesDayBoundaryDoesNotOvershoot in ./internal/database.
func TestParseDateRangeExport_EndBoundarySurvivesMicrosecondRounding(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name     string
		from, to string
	}{
		{"multi-day range", "2026-08-01", "2026-08-02"},
		{"single day", "2026-08-07", "2026-08-07"},
		{"month boundary", "2026-07-30", "2026-07-31"},
		{"year boundary", "2026-12-30", "2026-12-31"},
		{"leap day", "2024-02-28", "2024-02-29"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/?from="+tc.from+"&to="+tc.to, nil)

			_, end, err := parseDateRangeExport(c, "UTC")
			if err != nil {
				t.Fatalf("from=%q to=%q: %v", tc.from, tc.to, err)
			}

			// * The value Postgres actually stores.
			stored := end.Round(time.Microsecond)
			if got := stored.Format("2006-01-02"); got != tc.to {
				t.Errorf("end boundary lands on %s once rounded to microseconds, want %s — "+
					"the series bound is a ::date cast of this value, so it will emit an extra day",
					got, tc.to)
			}

			// * And it must still be the LAST instant of that day: rounding down to
			// * 23:59:59 would be safe here but would start excluding real events.
			if h, m, s := stored.Clock(); h != 23 || m != 59 || s != 59 {
				t.Errorf("end boundary is %02d:%02d:%02d, want 23:59:59 — events late in the day would be dropped", h, m, s)
			}
		})
	}
}

// * The public API promises one error shape. A client parsing error.code worked
// * for 401/404 and broke on 400 until BadRequest became auth-mode aware.
func TestBadRequest_ShapeDependsOnAuthMode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("api-key caller gets the structured envelope", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Set(ctxAuthMode, AuthModeAPIKey)

		BadRequest(c, "something was wrong")

		body := w.Body.String()
		for _, want := range []string{`"type"`, `"code"`, `"message"`, "something was wrong"} {
			if !contains(body, want) {
				t.Errorf("api-key 400 body missing %s: %s", want, body)
			}
		}
	})

	t.Run("session caller keeps the flat shape the dashboard parses", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

		BadRequest(c, "something was wrong")

		if got := w.Body.String(); got != `{"error":"something was wrong"}` {
			t.Errorf("session 400 shape changed — the frontend parses this: %s", got)
		}
	})
}
