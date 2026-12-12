package botfiltersettle

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// PassReport is one finished pass, as the operator page shows it.
type PassReport struct {
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Error    string    `json:"error,omitempty"`
	Visits   int       `json:"visits"`
	Waiting  int       `json:"waiting"`
	Added    int       `json:"added"`
	Released int       `json:"released"`
	Exempt   int       `json:"exempt"`
	TookMS   int64     `json:"took_ms"`
}

// Status is what the operator page reads: the newest pass on any replica, and the newest one that
// succeeded. Either is nil when none was recorded.
type Status struct {
	Last        *PassReport `json:"last"`
	LastSuccess *PassReport `json:"last_success"`
}

// StatusStore keeps the newest pass reports where every replica can read them: the pass runs on one
// replica (a lease) and the operator's request can land on the other.
type StatusStore interface {
	Save(ctx context.Context, r PassReport) error
	Read(ctx context.Context) (Status, error)
}

const (
	statusKeyLast        = "pulse:botfilter:settle:last"
	statusKeyLastSuccess = "pulse:botfilter:settle:last_success"
	// statusTTL keeps a report readable well past any outage worth showing; a key that expired reads as
	// "no pass recorded", which is the same answer.
	statusTTL = 7 * 24 * time.Hour
	// maxErrorLen bounds a stored error: an operator needs its start, not a full ClickHouse trace.
	maxErrorLen = 300
)

// RedisStatus is the StatusStore on the shared Redis.
type RedisStatus struct{ rdb *redis.Client }

// NewRedisStatus returns a StatusStore on rdb.
func NewRedisStatus(rdb *redis.Client) *RedisStatus { return &RedisStatus{rdb: rdb} }

// Save records r as the newest pass and, when it succeeded, as the newest success.
func (s *RedisStatus) Save(ctx context.Context, r PassReport) error {
	if len(r.Error) > maxErrorLen {
		r.Error = r.Error[:maxErrorLen]
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("botfiltersettle: encode pass report: %w", err)
	}
	pipe := s.rdb.TxPipeline()
	pipe.Set(ctx, statusKeyLast, raw, statusTTL)
	if r.OK {
		pipe.Set(ctx, statusKeyLastSuccess, raw, statusTTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("botfiltersettle: save pass report: %w", err)
	}
	return nil
}

// Read returns the newest pass and the newest success.
func (s *RedisStatus) Read(ctx context.Context) (Status, error) {
	vals, err := s.rdb.MGet(ctx, statusKeyLast, statusKeyLastSuccess).Result()
	if err != nil {
		return Status{}, fmt.Errorf("botfiltersettle: read pass reports: %w", err)
	}
	var st Status
	for i, v := range vals {
		raw, ok := v.(string)
		if !ok {
			continue // missing key
		}
		var r PassReport
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return Status{}, fmt.Errorf("botfiltersettle: decode pass report: %w", err)
		}
		if i == 0 {
			st.Last = &r
		} else {
			st.LastSuccess = &r
		}
	}
	return st, nil
}
