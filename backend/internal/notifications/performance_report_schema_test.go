package notifications

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// The performance-report payload's contract with Iris, pinned (02-12-2026).
//
// testdata/iris/pulse.performance_report.v1.json is a byte-for-byte copy of Iris's
// internal/schemas/documents/pulse.performance_report.v1.json at iris 5ce3b66 (the branch feat/performance-report-emails,
// ciphera-net/iris#160): the document Iris checks every produce of site_performance_first_report and
// site_performance_report against, where a payload it refuses is a 422 and a dead letter. The copy is pinned by its
// SHA-256 below, so it cannot change by accident: when Iris changes its document, the copy, this pin and (if a key moved)
// SitePerformanceReportPayload change together, in one pulse-backend change. internal/jobs validates every payload the
// job builds against the same copy (performance_report_schema_test.go there).

// irisPerformanceReportSchemaFile is the copy's path from this package; internal/jobs reads it from its own.
const irisPerformanceReportSchemaFile = "testdata/iris/pulse.performance_report.v1.json"

const irisPerformanceReportSchemaSHA256 = "3edccdd79af7d42c7d95002e50e0a8718d0e972f2591727354762a97f4d387af"

// irisPerformanceReportShape is Iris's own live shape, verbatim from its internal/schemas/performance_report_shape_test.go
// (perfReportShape, iris 5ce3b66): a weekly report as pulse-backend sends it.
const irisPerformanceReportShape = `{"site_id":"e6a95eb8-8edb-44d4-a4e2-c400aea174a4","domain":"example.com","frequency":"weekly",
	"checked_on":"2026-12-09","previous_checked_on":"2026-12-02",
	"scores":{"phone":{"performance":74,"accessibility":88,"best_practices":96,"seo":92},
	          "computer":{"performance":91,"accessibility":88,"best_practices":96,"seo":92}},
	"previous_scores":{"phone":{"performance":72,"accessibility":88,"best_practices":96,"seo":92},
	                   "computer":{"performance":91,"accessibility":88,"best_practices":96,"seo":92}},
	"timings":{"phone":{"fcp_ms":1600,"lcp_ms":3100,"tbt_ms":240,"cls":0.04,"si_ms":3000},
	           "computer":{"fcp_ms":500,"lcp_ms":900,"tbt_ms":30,"cls":0.02,"si_ms":900}},
	"fixes":[{"title":"Avoid multiple page redirects","savings_ms":800,"savings_bytes":null},
	         {"title":"Reduce unused JavaScript","savings_ms":500,"savings_bytes":null},
	         {"title":"Improve image delivery","savings_ms":null,"savings_bytes":872448}]}`

// irisPerformanceReportDocument reads the pinned copy: its bytes, decoded, and resolved for validation.
func irisPerformanceReportDocument(t *testing.T) (map[string]any, *jsonschema.Resolved) {
	t.Helper()
	raw, err := os.ReadFile(irisPerformanceReportSchemaFile)
	if err != nil {
		t.Fatalf("read the copy of Iris's document: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != irisPerformanceReportSchemaSHA256 {
		t.Fatalf("the copy of Iris's document changed (sha256 %s, pinned %s): copy Iris's current document byte for byte, "+
			"then update the pin, the iris commit in this file's header and SitePerformanceReportPayload together", got,
			irisPerformanceReportSchemaSHA256)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	rs, err := s.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://iris.invalid/schemas/"})
	if err != nil {
		t.Fatalf("resolve the copy of Iris's document: %v", err)
	}
	return doc, rs
}

// jsonKeys is a struct's JSON keys, sorted, and whether any carries omitempty.
func jsonKeys(typ reflect.Type) (keys []string, omitempty bool) {
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		keys = append(keys, name)
		omitempty = omitempty || strings.Contains(opts, "omitempty")
	}
	sort.Strings(keys)
	return keys, omitempty
}

func docKeys(node map[string]any) (props, required []string) {
	p, _ := node["properties"].(map[string]any)
	for k := range p {
		props = append(props, k)
	}
	r, _ := node["required"].([]any)
	for _, k := range r {
		required = append(required, k.(string))
	}
	sort.Strings(props)
	sort.Strings(required)
	return props, required
}

// TestPerformanceReportPayloadKeysAreIrisSchemas: at every level the payload's structs declare exactly the keys Iris's
// document declares, Iris requires every one of them, and none is omitempty: a missing value goes on the wire as null,
// never as a missing key, which Iris refuses.
//
// MUTATION CHECKS: rename a JSON tag (cls to cls_score), give a field omitempty, or add a field, and its level fails.
func TestPerformanceReportPayloadKeysAreIrisSchemas(t *testing.T) {
	doc, _ := irisPerformanceReportDocument(t)
	defs, _ := doc["$defs"].(map[string]any)
	props, _ := doc["properties"].(map[string]any)
	node := func(m map[string]any, k string) map[string]any { n, _ := m[k].(map[string]any); return n }
	for _, c := range []struct {
		level string
		typ   reflect.Type
		node  map[string]any
	}{
		{"the payload", reflect.TypeOf(SitePerformanceReportPayload{}), doc},
		{"scores", reflect.TypeOf(PerformanceReportScores{}), node(defs, "scores")},
		{"a device's scores", reflect.TypeOf(PerformanceReportCategoryScores{}), node(defs, "device_scores")},
		{"timings", reflect.TypeOf(PerformanceReportTimings{}), node(props, "timings")},
		{"a device's timings", reflect.TypeOf(PerformanceReportDeviceTimings{}), node(defs, "timings")},
		{"a fix", reflect.TypeOf(PerformanceReportFix{}), node(defs, "fix")},
	} {
		if c.node == nil {
			t.Errorf("%s: Iris's document has no node for it", c.level)
			continue
		}
		keys, omitempty := jsonKeys(c.typ)
		declared, required := docKeys(c.node)
		if !reflect.DeepEqual(keys, declared) {
			t.Errorf("%s: the struct sends %v, Iris declares %v", c.level, keys, declared)
		}
		if !reflect.DeepEqual(keys, required) {
			t.Errorf("%s: the struct sends %v, Iris requires %v", c.level, keys, required)
		}
		if omitempty {
			t.Errorf("%s: a field is omitempty; Iris requires every key, with null for no value", c.level)
		}
		if c.node["additionalProperties"] != false {
			t.Errorf("%s: Iris's node is no longer closed (additionalProperties false); re-read the document", c.level)
		}
	}
}

// TestPerformanceReportPayloadCarriesIrisShape: Iris's own live shape, a later report and the first report it makes of
// it, decode into SitePerformanceReportPayload with no key unknown, encode back to the same document, and validate
// against the copy; ValidatePayload accepts both for both types. So the producer's struct can say exactly what Iris's
// renderer reads, value types included.
func TestPerformanceReportPayloadCarriesIrisShape(t *testing.T) {
	_, rs := irisPerformanceReportDocument(t)
	var shape map[string]any
	if err := json.Unmarshal([]byte(irisPerformanceReportShape), &shape); err != nil {
		t.Fatal(err)
	}
	first := map[string]any{}
	for k, v := range shape {
		first[k] = v
	}
	first["previous_checked_on"], first["previous_scores"] = nil, nil
	for name, want := range map[string]map[string]any{"a later report": shape, "a first report": first} {
		raw, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var p SitePerformanceReportPayload
		if err := dec.Decode(&p); err != nil {
			t.Errorf("%s: Iris's shape does not decode into the struct: %v", name, err)
			continue
		}
		back, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal(back, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, any(want)) {
			t.Errorf("%s: the struct changes Iris's shape:\n got %s\nwant %s", name, back, raw)
		}
		if err := rs.Validate(got); err != nil {
			t.Errorf("%s: the copy of Iris's document refuses it: %v", name, err)
		}
		for _, typ := range []NotificationType{SitePerformanceFirstReport, SitePerformanceReport} {
			if err := ValidatePayload(typ, back); err != nil {
				t.Errorf("%s, %s: ValidatePayload refuses it: %v", name, typ, err)
			}
		}
	}
}
