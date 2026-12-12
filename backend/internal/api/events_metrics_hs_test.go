package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

type captureEngagementSink struct{ got []database.EngagementUpdate }

func (s *captureEngagementSink) Enqueue(u database.EngagementUpdate) bool {
	s.got = append(s.got, u)
	return true
}

// The engagement report's `hs` (tracker 1.11.0) reaches the buffer as sent when it is a bitmask byte,
// stays NULL when the report has none (an older script: not "no bits"), and is left out, with the
// report's other measures kept, when it is out of range, as a scroll depth over 100 is.
func TestUpdateMetricsHandlerPassesHumanSignals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const id = "00000000-0000-4000-8000-0000000000a1"
	cases := []struct {
		name string
		hs   string // the raw JSON member, "" for none
		want *int16
	}{
		{"bits", `,"hs":13`, i16(13)},
		{"no bits", `,"hs":0`, i16(0)},
		{"the largest byte", `,"hs":255`, i16(255)},
		{"absent", ``, nil},
		{"above a byte", `,"hs":256`, nil},
		{"negative", `,"hs":-1`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &captureEngagementSink{}
			r := gin.New()
			r.POST("/api/v1/engagement", UpdateMetricsHandler(sink))
			body := `{"event_id":"` + id + `","duration":12,"engaged_duration":9,"scroll_depth":40` + tc.hs + `}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/engagement", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK || len(sink.got) != 1 {
				t.Fatalf("status %d, %d updates enqueued", w.Code, len(sink.got))
			}
			u := sink.got[0]
			if u.EngagedDuration == nil || *u.EngagedDuration != 9 || u.ScrollDepth == nil || *u.ScrollDepth != 40 {
				t.Fatalf("the other measures were not kept: %+v", u)
			}
			switch {
			case tc.want == nil && u.HumanSignals != nil:
				t.Fatalf("hs %d, want NULL", *u.HumanSignals)
			case tc.want != nil && (u.HumanSignals == nil || *u.HumanSignals != *tc.want):
				t.Fatalf("hs %v, want %d", u.HumanSignals, *tc.want)
			}
		})
	}
}

func i16(v int16) *int16 { return &v }
