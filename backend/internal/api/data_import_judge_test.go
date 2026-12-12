package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The route's state stage (M2-l(1)) on its own: each verdict for each state. The SQL guard in
// ApplyDataImportBatch holds exactly-once even without it (TestDataImportBatchCursorGuard); this is
// what makes a replay a 200 and a batch ahead of the cursor a 409 BEFORE any row is processed.
//
// MUTATION CHECK: drop judgeBatch's out-of-order branch and the "above the cursor" cases go red.
func TestDataImportJudgeBatch(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	steps := []database.UploadStep{{Start: "2025-01-01", End: "2025-01-31", Parts: 2}, {Start: "2025-02-01", End: "2025-02-28", Parts: 1}}
	two := 2
	upload := func(status string, code *string, step int, part int64) *database.DataImport {
		return &database.DataImport{ID: "i", Status: status, ErrorCode: code, CursorStep: step, CursorOffset: part, StepsTotal: &two,
			Flags: json.RawMessage(`{"upload":{"fingerprint":"` + fp + `"}}`)}
	}
	abandoned, other := database.DataImportErrUploadAbandoned, "source_unavailable"
	type want struct {
		proceed bool
		status  int
		code    string
		detail  string
	}
	for name, c := range map[string]struct {
		imp        *database.DataImport
		step, part int
		fp         string
		want       want
	}{
		"at the cursor":            {upload("running", nil, 0, 1), 0, 1, fp, want{proceed: true}},
		"the first batch":          {upload("pending", nil, 0, 0), 0, 0, fp, want{proceed: true}},
		"below the cursor":         {upload("running", nil, 1, 0), 0, 1, fp, want{status: 200, detail: "next=map[part:0 step:1]"}},
		"above: the next part":     {upload("running", nil, 0, 0), 0, 1, fp, want{status: 409, code: "batch_out_of_order", detail: "expected=map[part:0 step:0]"}},
		"above: the next step":     {upload("running", nil, 0, 1), 1, 0, fp, want{status: 409, code: "batch_out_of_order", detail: "expected=map[part:1 step:0]"}},
		"abandoned, at the cursor": {upload("failed", &abandoned, 1, 0), 1, 0, fp, want{proceed: true}},
		"failed for good":          {upload("failed", &other, 1, 0), 1, 0, fp, want{status: 409, code: "import_not_active"}},
		"another file":             {upload("running", nil, 0, 1), 0, 1, strings.Repeat("cd", 32), want{status: 409, code: "plan_mismatch"}},
		"a part the step lacks":    {upload("running", nil, 0, 1), 0, 2, fp, want{status: 400, code: "invalid_batch"}},
		"a step the plan lacks":    {upload("running", nil, 0, 1), 2, 0, fp, want{status: 400, code: "invalid_batch"}},
		"negative":                 {upload("running", nil, 0, 1), -1, 0, fp, want{status: 400, code: "invalid_batch"}},
		"completed: a replay":      {upload("completed", nil, 2, 0), 1, 0, fp, want{status: 200, detail: "next=<nil>"}},
	} {
		v := judgeBatch(c.imp, steps, c.step, c.part, c.fp)
		got := want{proceed: v.proceed, status: v.status}
		if v.body != nil {
			got.code, _ = v.body["code"].(string)
			switch {
			case v.body["already_applied"] == true:
				b, _ := json.Marshal(v.body["next"])
				var next any
				_ = json.Unmarshal(b, &next)
				got.detail = fmt.Sprintf("next=%v", next)
			case v.body["expected"] != nil:
				b, _ := json.Marshal(v.body["expected"])
				var exp any
				_ = json.Unmarshal(b, &exp)
				got.detail = fmt.Sprintf("expected=%v", exp)
			}
		}
		if c.want.status == http.StatusOK && c.want.code == "" && got.status == http.StatusOK && v.body["already_applied"] != true {
			t.Errorf("%s: a 200 that is not a replay", name)
		}
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}
