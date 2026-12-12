//go:build community

// Package ceping is the Community Edition's daily check-in (an internal note,
// D7 and D14): once a day the server posts its version and a random install id to Ciphera, and the answer names the
// newest version, which the dashboard shows its admins as an update notice. On by default; PULSE_TELEMETRY=off turns
// it off, and then nothing is sent and there is no notice. Nothing else leaves the server: no address, no site, no
// count.
package ceping

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/distributed"
)

// DefaultURL is Ciphera's receiver (internal/api, Cloud: POST /api/v1/ce/ping).
const DefaultURL = "https://pulse-api.ciphera.net/api/v1/ce/ping"

const (
	// interval is how often the server checks in; firstDelay is the wait after a start, so a server that restarts in
	// a loop does not post on every start.
	interval   = 24 * time.Hour
	firstDelay = 10 * time.Minute
	timeout    = 15 * time.Second
	// maxAnswer bounds the answer read.
	maxAnswer = 4 << 10
)

// Pinger checks in once a day.
type Pinger struct {
	db      func() *sql.DB
	url     string
	version string
	client  *http.Client
	lock    *distributed.Lock
	now     func() time.Time
}

// New builds the pinger. db answers the current pool (the client's method value); version is this server's (the
// VERSION file); lock may be nil (one process).
func New(db func() *sql.DB, url, version string, lock *distributed.Lock) *Pinger {
	return &Pinger{db: db, url: url, version: version, client: &http.Client{Timeout: timeout}, lock: lock, now: time.Now}
}

// Start runs the daily check-in in its own goroutine until ctx ends, and returns at once (a boot step calls it).
func (p *Pinger) Start(ctx context.Context) {
	slog.Info("ping: on; once a day this server tells Ciphera its version and a random install id (PULSE_TELEMETRY=off turns it off)")
	go p.run(ctx)
}

func (p *Pinger) run(ctx context.Context) {
	timer := time.NewTimer(firstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if _, err := p.lock.RunLeased(ctx, "ce-ping", interval-time.Hour, func(ctx context.Context) {
			if err := p.Once(ctx); err != nil {
				slog.Warn("ping: the daily check-in did not go through; the next is in a day", "error", err)
			}
		}); err != nil {
			slog.Warn("ping: lock", "error", err)
		}
		timer.Reset(interval)
	}
}

type request struct {
	InstallID string `json:"install_id"`
	Version   string `json:"version"`
}

// Answer is the receiver's reply: the newest version, whether it fixes a security issue, and where its notes are.
type Answer struct {
	LatestVersion string `json:"latest_version"`
	Security      bool   `json:"security"`
	ReleaseURL    string `json:"release_url"`
}

// Once checks in now and keeps the answer.
func (p *Pinger) Once(ctx context.Context) error {
	var id string
	if err := p.db().QueryRowContext(ctx, `SELECT install_id FROM ce_install`).Scan(&id); err != nil {
		return fmt.Errorf("read the install id: %w", err)
	}
	a, err := p.exchange(ctx, id)
	if err != nil {
		return err
	}
	_, err = p.db().ExecContext(ctx, `UPDATE ce_install SET latest_version = NULLIF($1, ''), latest_is_security = $2,
		latest_release_url = NULLIF($3, ''), checked_at = $4`, a.LatestVersion, a.Security, a.ReleaseURL, p.now())
	return err
}

// exchange posts the check-in for installID and answers the receiver's reply, checked: a version of another shape is
// refused, and a release address that is not https is dropped.
func (p *Pinger) exchange(ctx context.Context, installID string) (Answer, error) {
	var a Answer
	body, err := json.Marshal(request{InstallID: installID, Version: p.version})
	if err != nil {
		return a, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return a, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "pulse-ce/"+p.version)
	resp, err := p.client.Do(req)
	if err != nil {
		return a, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return a, err
	}
	if resp.StatusCode != http.StatusOK {
		return a, fmt.Errorf("the receiver answered %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return Answer{}, fmt.Errorf("read the answer: %w", err)
	}
	if a.LatestVersion != "" && !versionShape.MatchString(a.LatestVersion) {
		return Answer{}, fmt.Errorf("the answer names an unusable version %q", a.LatestVersion)
	}
	a.ReleaseURL = releaseLink(a.ReleaseURL)
	return a, nil
}

// releaseLink keeps a release link only when it is a page of pulse-ce's own releases on GitHub, and answers "" for
// anything else (review F4, an internal note). The update notice shows the
// server's admins this link, sometimes as a security update, so whoever answers the check-in must not be able to send
// them to a page of their choosing: not another host, not another repository on GitHub (a "../" in the path would
// reach one once the browser resolves it, so any ".." or encoded path is refused), and no user, query or fragment.
func releaseLink(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || u.RawPath != "" || strings.Contains(u.Path, "..") ||
		!strings.HasPrefix(u.Path, "/ciphera-net/pulse-ce/releases/") {
		return ""
	}
	return u.String()
}

// Notice is what the dashboard's update notice shows.
type Notice struct {
	CurrentVersion  string     `json:"current_version"`
	LatestVersion   string     `json:"latest_version,omitempty"`
	UpdateAvailable bool       `json:"update_available"`
	Security        bool       `json:"security"`
	ReleaseURL      string     `json:"release_url,omitempty"`
	CheckedAt       *time.Time `json:"checked_at,omitempty"`
}

// ReadNotice answers the update notice for a server at version current, from the last answer kept.
func ReadNotice(ctx context.Context, db func() *sql.DB, current string) (Notice, error) {
	n := Notice{CurrentVersion: current}
	var latest, url sql.NullString
	var checked sql.NullTime
	err := db().QueryRowContext(ctx, `SELECT latest_version, latest_is_security, latest_release_url, checked_at
		FROM ce_install`).Scan(&latest, &n.Security, &url, &checked)
	if errors.Is(err, sql.ErrNoRows) {
		return n, nil
	}
	if err != nil {
		return n, err
	}
	n.LatestVersion, n.ReleaseURL = latest.String, url.String
	if checked.Valid {
		n.CheckedAt = &checked.Time
	}
	n.UpdateAvailable = Newer(n.LatestVersion, current)
	if !n.UpdateAvailable {
		n.Security = false
	}
	return n, nil
}

var versionShape = regexp.MustCompile(`^v?\d{1,4}\.\d{1,4}\.\d{1,4}$`)

// Newer reports whether version a is later than version b ("v1.2.3" or "1.2.3"). A version of any other shape, a
// development build's "dev" included, is never newer and never older.
func Newer(a, b string) bool {
	pa, okA := parse(a)
	pb, okB := parse(b)
	if !okA || !okB {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parse(v string) ([3]int, bool) {
	var out [3]int
	if !versionShape.MatchString(v) {
		return out, false
	}
	for i, part := range strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3) {
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
