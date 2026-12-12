package sitescan

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Evidence is what the scan runner returns (runner/scan-page.mjs, finishEvidence): names, hosts and
// paths, never a value. Every string in it was chosen by the scanned page and is untrusted (review
// T11, T12): Decode sanitises all of them before anything else reads them.
type Evidence struct {
	Page struct {
		Status   int     `json:"status"`
		Ms       *int    `json:"ms"`
		Error    *string `json:"error"`
		FinalURL *string `json:"finalUrl"`
	} `json:"page"`
	Requests        []Request       `json:"requests"`
	RequestsDropped int             `json:"requestsDropped"`
	Cookies         []Cookie        `json:"cookies"`
	CookiesDropped  int             `json:"cookiesDropped"`
	Globals         map[string]bool `json:"globals"`
	UserAgent       string          `json:"userAgent"`
}

// Request is one request the page made: host and path, no query.
type Request struct {
	Host   string `json:"host"`
	Path   string `json:"path"`
	Type   string `json:"type"`
	Scheme string `json:"scheme"`
}

// Cookie is one cookie the page set, without its value.
type Cookie struct {
	Name     string `json:"name"`
	Domain   string `json:"domain"`
	Path     string `json:"path"`
	Expires  int64  `json:"expires"` // seconds since the epoch; -1 for a session cookie
	Secure   bool   `json:"secure"`
	HTTPOnly bool   `json:"httpOnly"`
	SameSite string `json:"sameSite"`
}

// Caps on what is kept, whatever the runner sent (it caps too; this does not trust it to).
const (
	maxText     = 200
	maxRequests = 300
	maxCookies  = 150
	maxGlobals  = 64
)

// Decode parses the runner's evidence and sanitises every string in it (review C10).
func Decode(raw []byte) (*Evidence, error) {
	var ev Evidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("sitescan: evidence unreadable: %w", err)
	}
	if ev.Page.Error != nil {
		s := Clean(*ev.Page.Error)
		ev.Page.Error = &s
	}
	if ev.Page.FinalURL != nil {
		s := Clean(*ev.Page.FinalURL)
		ev.Page.FinalURL = &s
	}
	if len(ev.Requests) > maxRequests {
		ev.RequestsDropped += len(ev.Requests) - maxRequests
		ev.Requests = ev.Requests[:maxRequests]
	}
	for i := range ev.Requests {
		r := &ev.Requests[i]
		r.Host = strings.ToLower(Clean(r.Host))
		r.Path = Clean(r.Path)
		r.Type = Clean(r.Type)
		r.Scheme = Clean(r.Scheme)
	}
	if len(ev.Cookies) > maxCookies {
		ev.CookiesDropped += len(ev.Cookies) - maxCookies
		ev.Cookies = ev.Cookies[:maxCookies]
	}
	for i := range ev.Cookies {
		c := &ev.Cookies[i]
		c.Name = Clean(c.Name)
		c.Domain = strings.ToLower(Clean(c.Domain))
		c.Path = Clean(c.Path)
		c.SameSite = Clean(c.SameSite)
	}
	if len(ev.Globals) > maxGlobals {
		ev.Globals = nil
	}
	ev.UserAgent = Clean(ev.UserAgent)
	return &ev, nil
}

// Clean makes a string from a scanned page safe to store and show (review C10, T12): printable
// characters only, without the control, bidirectional and zero-width characters that make one text
// read as another, at most 200 characters. The website still renders it as text, never as HTML.
func Clean(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxText {
			break
		}
		if !unicode.IsPrint(r) || isBidiOrInvisible(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func isBidiOrInvisible(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069: // embeddings, overrides, isolates
		return true
	case r == 0x200E, r == 0x200F, r == 0x061C: // marks
		return true
	case r >= 0x200B && r <= 0x200D, r == 0xFEFF, r == 0x2060: // zero-width
		return true
	}
	return false
}
