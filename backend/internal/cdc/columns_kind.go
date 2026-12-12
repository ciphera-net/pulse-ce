package cdc

// chKind names the ClickHouse scalar shape behind a column's declared type in
// schema.sql, independent of whether it is Nullable(...). It drives the two
// generic helpers in clickhouse.go that build a scan destination and read a
// value back out of one — the one place that has to agree with schema.sql's
// column types, alongside Columns itself.
type chKind int

const (
	kString chKind = iota
	kBool
	kInt16
	kFloat64
	kDecimal
	kDateTime
)

// kinds gives every registry column's ClickHouse scalar shape, by name. Kept
// as a separate map (rather than another field threaded through the Columns
// literal in columns.go) so that file stays focused on the Postgres-text
// parse — the two are cross-checked by TestEveryColumnHasAKind.
var kinds = map[string]chKind{
	"id":                  kString,
	"site_id":             kString,
	"session_id":          kString,
	"event_name":          kString,
	"path":                kString,
	"referrer":            kString,
	"country":             kString,
	"city":                kString,
	"region":              kString,
	"device_type":         kString,
	"screen_resolution":   kString,
	"browser":             kString,
	"os":                  kString,
	"timestamp":           kDateTime,
	"created_at":          kDateTime,
	"utm_source":          kString,
	"utm_medium":          kString,
	"utm_campaign":        kString,
	"utm_term":            kString,
	"utm_content":         kString,
	"properties":          kString,
	"duration":            kFloat64,
	"language":            kString,
	"timezone":            kString,
	"scroll_depth":        kInt16,
	"visible_duration":    kFloat64,
	"raw_referrer":        kString,
	"raw_path":            kString,
	"excluded":            kBool,
	"revenue":             kDecimal,
	"is_datacenter":       kBool,
	"cerberus_verdict_id": kString,
	"human_signals":       kInt16,
	"visitor_id":          kString,
	"engaged_duration":    kFloat64,
}
