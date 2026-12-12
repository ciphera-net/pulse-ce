package ingestch

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Row is one accepted event in the shape the ClickHouse table stores it: every value already
// normalised to exactly what Postgres stores for the same ingest INSERT (database.EventInsertSQL
// with OwnerIngest), so the row this package writes equals the row pulse-cdc derives from the
// Postgres copy, column for column.
//
// It carries only the ingest-owned columns. The engagement measures (duration, visible_duration,
// scroll_depth, engaged_duration) and cerberus_verdict_id are never written by the ingest INSERT
// (eventcols.go: OwnerMetrics / OwnerPipeline), so the writer appends NULL for them.
//
// The JSON form is the ingest_spool payload (format 1). Timestamps travel as integer microseconds
// and revenue as its decimal text, so a spooled row is replayed bit for bit.
type Row struct {
	ID               string  `json:"id"`
	SiteID           string  `json:"site_id"`
	SessionID        string  `json:"session_id"`
	EventName        string  `json:"event_name"`
	Path             string  `json:"path"`
	Referrer         *string `json:"referrer"`
	Country          *string `json:"country"`
	City             *string `json:"city"`
	Region           *string `json:"region"`
	DeviceType       string  `json:"device_type"`
	ScreenResolution *string `json:"screen_resolution"`
	Browser          *string `json:"browser"`
	OS               *string `json:"os"`
	// TimestampMicros / CreatedAtMicros: microseconds since the Unix epoch, UTC, rounded the way
	// Postgres rounds the nanosecond text lib/pq sends (pgMicros). CreatedAtMicros is nil only for
	// an event with a zero CreatedAt, which the ingest handler never builds (it would be year 1 in
	// Postgres, outside DateTime64's range here).
	TimestampMicros int64   `json:"ts_us"`
	CreatedAtMicros *int64  `json:"created_us"`
	UTMSource       *string `json:"utm_source"`
	UTMMedium       *string `json:"utm_medium"`
	UTMCampaign     *string `json:"utm_campaign"`
	UTMTerm         *string `json:"utm_term"`
	UTMContent      *string `json:"utm_content"`
	// Properties is the jsonb column's text form exactly as Postgres prints it (pgJSONBText).
	Properties   string  `json:"properties"`
	Language     *string `json:"language"`
	Timezone     *string `json:"timezone"`
	RawReferrer  *string `json:"raw_referrer"`
	RawPath      *string `json:"raw_path"`
	Excluded     bool    `json:"excluded"`
	Revenue      *string `json:"revenue"` // the NUMERIC(12,4) text Postgres stores, e.g. "12.5000"
	IsDatacenter *bool   `json:"is_datacenter"`
	HumanSignals *int16  `json:"human_signals"`
	VisitorID    *string `json:"visitor_id"`
}

// FromEvent converts an event the ingest INSERT has just committed to Postgres into its ClickHouse
// row. Each conversion reproduces a Postgres behaviour, and each has a test against a real Postgres
// (row_postgres_test.go):
//
//   - strings: invalid UTF-8 becomes U+FFFD per run, the same strings.ToValidUTF8 every events INSERT
//     binds through (database.validUTF8Arg);
//   - timestamps: lib/pq sends nanoseconds as text and Postgres rounds them to microseconds with
//     rint(); the ClickHouse driver would TRUNCATE, so half of all rows would differ by 1 µs;
//   - properties: json.Marshal goes in, Postgres prints its own canonical jsonb text out (keys by
//     length then bytes, ", " and ": " separators, its own escaping), which is what pulse-cdc copies;
//   - revenue: the float lib/pq sends is rounded half away from zero to NUMERIC(12,4), as Postgres
//     stores it (the driver would truncate the fifth decimal instead).
//
// A value Postgres would have refused (a NUL byte, an out-of-range smallint or numeric) never gets
// here: the eventbuffer hands over only rows whose INSERT succeeded.
func FromEvent(e *database.Event) Row {
	r := Row{
		ID:               e.ID,
		SiteID:           e.SiteID,
		SessionID:        validUTF8(e.SessionID),
		EventName:        validUTF8(e.EventName),
		Path:             validUTF8(e.Path),
		Referrer:         validUTF8Ptr(e.Referrer),
		Country:          validUTF8Ptr(e.Country),
		City:             validUTF8Ptr(e.City),
		Region:           validUTF8Ptr(e.Region),
		DeviceType:       validUTF8(e.DeviceType),
		ScreenResolution: validUTF8Ptr(e.ScreenResolution),
		Browser:          validUTF8Ptr(e.Browser),
		OS:               validUTF8Ptr(e.OS),
		TimestampMicros:  pgMicros(e.Timestamp),
		CreatedAtMicros:  pgMicrosPtr(e.CreatedAt),
		UTMSource:        validUTF8Ptr(e.UTMSource),
		UTMMedium:        validUTF8Ptr(e.UTMMedium),
		UTMCampaign:      validUTF8Ptr(e.UTMCampaign),
		UTMTerm:          validUTF8Ptr(e.UTMTerm),
		UTMContent:       validUTF8Ptr(e.UTMContent),
		Properties:       pgJSONBText(e.Properties),
		Language:         validUTF8Ptr(e.Language),
		Timezone:         validUTF8Ptr(e.Timezone),
		RawReferrer:      validUTF8Ptr(e.RawReferrer),
		RawPath:          validUTF8Ptr(e.RawPath),
		Excluded:         e.Excluded,
		Revenue:          pgNumeric12_4(e.Revenue),
		IsDatacenter:     e.IsDatacenter,
		HumanSignals:     int16Ptr(e.HumanSignals),
		VisitorID:        validUTF8Ptr(e.VisitorID),
	}
	return r
}

// Timestamp returns the row's timestamp as a UTC time.
func (r Row) Timestamp() time.Time { return time.UnixMicro(r.TimestampMicros).UTC() }

// CreatedAt returns the row's created_at as a UTC time, or nil.
func (r Row) CreatedAt() *time.Time {
	if r.CreatedAtMicros == nil {
		return nil
	}
	t := time.UnixMicro(*r.CreatedAtMicros).UTC()
	return &t
}

func pgMicrosPtr(t time.Time) *int64 {
	if t.IsZero() {
		return nil
	}
	v := pgMicros(t)
	return &v
}

func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}

func validUTF8Ptr(p *string) *string {
	if p == nil {
		return nil
	}
	v := validUTF8(*p)
	return &v
}

func int16Ptr(p *int) *int16 {
	if p == nil {
		return nil
	}
	v := int16(*p)
	return &v
}

// pgMicros reproduces how Postgres stores a time.Time that lib/pq bound as a parameter: lib/pq
// writes the nanoseconds as text with trailing zeros trimmed ("…:05.1234565+00:00",
// vendor/github.com/lib/pq/encode.go FormatTimestamp), and Postgres' ParseFractionalSecond does
// `rint(strtod(fraction) * 1000000)` — a double multiply rounded half to even. strconv.ParseFloat is
// correctly rounded like strtod and math.RoundToEven is rint in the default rounding mode, so this
// returns the identical microsecond, ties included (TestPgMicrosMatchesPostgres).
func pgMicros(t time.Time) int64 {
	t = t.UTC()
	sec := t.Unix()
	ns := t.Nanosecond()
	if ns == 0 {
		return sec * 1_000_000
	}
	frac := strings.TrimRight(fmt.Sprintf("%09d", ns), "0")
	f, err := strconv.ParseFloat("0."+frac, 64)
	if err != nil { // unreachable: frac is 1–9 decimal digits
		return sec*1_000_000 + int64(ns/1000)
	}
	return sec*1_000_000 + int64(math.RoundToEven(f*1_000_000))
}

// pgJSONBText returns the text Postgres prints for the jsonb value the ingest INSERT stores from
// m (database.JSONBMap.Value: nil is "{}", anything else json.Marshal). pulse-cdc copies that text
// verbatim into pulse.events.properties, so this is the value every reader has read for months.
//
// Three Postgres behaviours are reproduced (TestPgJSONBTextMatchesPostgres):
//   - json.Marshal coerces invalid UTF-8 to U+FFFD per invalid BYTE (not per run), writes map keys
//     sorted by their original bytes, and jsonb keeps the LAST of two keys that coerce to the same
//     string;
//   - jsonb orders object keys by length, then by bytes;
//   - jsonb's output escapes only `"`, `\` and control characters (\b \f \n \r \t, the rest
//     \u00XX in lower case) and writes everything else raw, `<`, `&` and U+2028 included.
func pgJSONBText(m database.JSONBMap) string {
	if len(m) == 0 {
		return "{}"
	}
	orig := make([]string, 0, len(m))
	for k := range m {
		orig = append(orig, k)
	}
	sort.Strings(orig)
	coerced := make(map[string]string, len(m))
	for _, k := range orig {
		coerced[jsonCoerce(k)] = jsonCoerce(m[k])
	}
	keys := make([]string, 0, len(coerced))
	for k := range coerced {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) < len(keys[j])
		}
		return keys[i] < keys[j]
	})
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		pgEscapeJSON(&b, k)
		b.WriteString(": ")
		pgEscapeJSON(&b, coerced[k])
	}
	b.WriteByte('}')
	return b.String()
}

// jsonCoerce is encoding/json's string coercion: every byte that does not start a valid UTF-8
// sequence becomes U+FFFD on its own.
func jsonCoerce(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteString("�")
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// pgEscapeJSON is Postgres' escape_json (src/backend/utils/adt/json.c).
func pgEscapeJSON(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			if c < ' ' {
				fmt.Fprintf(b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

// pgNumeric12_4 is what Postgres stores in revenue NUMERIC(12,4) for the float lib/pq binds: the
// shortest exact decimal (strconv 'f', -1, which decimal.NewFromFloat also produces) rounded to four
// places half away from zero (numeric's apply_typmod), printed with its four places as numeric_out
// does. pulse-cdc hands exactly that text to the driver's Decimal(12,4) column. Passing the float's
// own text instead would let the driver TRUNCATE the fifth decimal (1.23455 → 1.2345, where Postgres
// and the CDC copy hold 1.2346; caught by TestIngestLeanColumnsRoundTripWhatPostgresStores).
// NaN and ±Inf cannot arrive (the tracker's JSON cannot encode them) and cannot be stored in a
// Decimal; they map to NULL rather than panic in decimal.NewFromFloat.
func pgNumeric12_4(p *float64) *string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return nil
	}
	v := decimal.NewFromFloat(*p).Round(4).StringFixed(4)
	return &v
}

// Batch is one write to ClickHouse: the rows of one eventbuffer flush, the version every one of
// them carries, and the insert's deduplication token. Version is assigned ONCE, when the batch is
// formed (the flush instant, before the first attempt), and travels into ingest_spool with the rows,
// so every replay writes the identical (key, version) and FINAL returns each row once.
type Batch struct {
	Version uint64
	Token   string
	Rows    []Row
	// Engagement holds the rows of an engagement batch (TargetEngagement) instead of Rows: a batch
	// carries one kind or the other, never both (NewBatch / NewEngagementBatch).
	Engagement []EngagementRow
}

// Len is the number of rows the batch carries, of either kind.
func (b *Batch) Len() int { return len(b.Rows) + len(b.Engagement) }

// NewBatch forms a batch at instant now. A batch with no rows is nil.
func NewBatch(rows []Row, now time.Time) *Batch {
	if len(rows) == 0 {
		return nil
	}
	v := uint64(now.UnixNano())
	return &Batch{Version: v, Token: batchToken(v, rows), Rows: rows}
}

// batchToken is the insert_deduplication_token: a hash of the version and the ids, in order. Equal
// for every replay of the batch; different for any other.
func batchToken(version uint64, rows []Row) string {
	h := sha256.New()
	var v [8]byte
	binary.BigEndian.PutUint64(v[:], version)
	h.Write(v[:])
	for _, r := range rows {
		h.Write([]byte{'\n'})
		h.Write([]byte(r.ID))
	}
	return "ingest-" + hex.EncodeToString(h.Sum(nil))[:40]
}

// oldestCreatedAt is the earliest created_at in the batch (ingest_spool.oldest_created_at), falling
// back to the timestamp for a row without one. The ingest handler sets both to the same instant.
func (b *Batch) oldestCreatedAt() time.Time {
	if len(b.Rows) == 0 {
		// An engagement batch: accepted when its flush formed it.
		return time.Unix(0, int64(b.Version)).UTC()
	}
	oldest := int64(math.MaxInt64)
	for _, r := range b.Rows {
		v := r.TimestampMicros
		if r.CreatedAtMicros != nil {
			v = *r.CreatedAtMicros
		}
		if v < oldest {
			oldest = v
		}
	}
	return time.UnixMicro(oldest).UTC()
}

// spoolFormat / spoolFormatEngagement are the payload encodings ingest_spool.format names: 1 is a
// JSON array of Row (an events batch), 2 a JSON array of EngagementRow. A change to either JSON shape
// that an older drainer could not read takes a new number, and decodePayload refuses one it does not
// know (the row stays spooled and the staleness alert fires) rather than guess.
const (
	spoolFormat           = 1
	spoolFormatEngagement = 2
)

// encodePayload returns the batch's payload and its format.
func encodePayload(b *Batch) ([]byte, int, error) {
	if len(b.Engagement) > 0 {
		p, err := json.Marshal(b.Engagement)
		return p, spoolFormatEngagement, err
	}
	p, err := json.Marshal(b.Rows)
	return p, spoolFormat, err
}

// decodePayload rebuilds a spooled batch's rows into b.
func decodePayload(format int, payload []byte, b *Batch) error {
	switch format {
	case spoolFormat:
		if err := json.Unmarshal(payload, &b.Rows); err != nil {
			return fmt.Errorf("decode ingest_spool payload: %w", err)
		}
	case spoolFormatEngagement:
		if err := json.Unmarshal(payload, &b.Engagement); err != nil {
			return fmt.Errorf("decode ingest_spool engagement payload: %w", err)
		}
	default:
		return fmt.Errorf("ingest_spool payload format %d is not one this binary reads (it reads %d and %d)",
			format, spoolFormat, spoolFormatEngagement)
	}
	return nil
}
