// Package ga4 is the Google Analytics 4 adapter (PULSE-140, M5; design
// an internal note §3.12m5, which applies §3.3, §3.4, §3.8 and
// §3.9 to the pull framework M10 built).
//
// The customer connects with Google (internal/googleoauth; the routes live in internal/api) and the
// import holds a refresh token for analytics.readonly while it runs. ListProperties is the picker
// (accountSummaries, then each property's web streams); ApplySelection validates the confirm step's
// streams and hostnames; Plan reads the property, checks every report shape's compatibility, probes the
// first day with data and cuts the range into report × month steps; FetchStep runs one report over one
// chunk, page by page, and maps its rows through the same server pipeline every other source's rows
// pass (internal/dataimport/upload); Revoke REALLY revokes the grant at Google.
//
// 🔴 EVERY runReport CARRIES THE SAME FILTER: platform == web AND streamId IN the import's streams AND
// hostName IN its hostnames, with orderBys on every dimension, so offset paging never depends on an
// unstated order (§3.3 step 2). reportRequest is the only place a runReport body is built.
package ga4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// The codes this source adds to §3.8's (the frontend maps each to a sentence). Stable.
const (
	// CodeReportIncompatible: a report shape Pulse needs is incompatible with the property
	// (checkCompatibility's INVALID_ARGUMENT, surfaced on the confirm screen, not mid-import).
	CodeReportIncompatible = "report_incompatible"
	// CodeStreamNotFound: a confirm naming a stream that is not one of the property's web streams.
	CodeStreamNotFound = "stream_not_found"
	// CodeInvalidSelection: a confirm whose streams or hostnames are missing or malformed.
	CodeInvalidSelection = "invalid_selection"
	// CodeBadSourceTimezone: the property's reporting timezone is not one Pulse can load.
	CodeBadSourceTimezone = "bad_source_timezone"
	// CodeNoMatchingProperty: no property the account can see has a web stream at the site's domain
	// (ruling 29-09-2026: the server chooses the property). The detail names the hosts found.
	CodeNoMatchingProperty = "no_matching_property"
	// CodeSeveralMatchingProperties: more than one does; the server will not guess between them.
	CodeSeveralMatchingProperties = "several_matching_properties"
)

// Flags a step raises, recorded under its report (sticky).
const (
	// FlagSampled: Google sampled a one-day chunk that cannot be split further; its rows are estimates.
	FlagSampled = "sampled"
	// FlagOtherRow: Google folded high-cardinality values into an (other) row (dataLossFromOtherRow).
	FlagOtherRow = "other_row"
	// FlagThresholded: Google withheld low-count rows (subjectToThresholding) — disclosed, never summed
	// around (M5-f).
	FlagThresholded = "thresholded"
)

// Limits on the confirm step's selection.
const (
	maxStreams   = 50
	maxHostnames = 200
	maxHostBytes = 253
)

// SiteReader is what FetchStep reads about the Pulse site it imports into. *database.Client is one.
type SiteReader interface {
	GetSiteByID(ctx context.Context, siteID string) (*database.Site, error)
	FirstCountedPageviewAt(ctx context.Context, siteID string) (*time.Time, error)
}

// Adapter is the GA4 source. Register it at boot whatever the ga4-import beta says: the beta gates the
// routes and the sources listing (M5-i), while the worker needs the adapter to finish a GA4 import and
// the revoker to revoke its grant.
type Adapter struct {
	sites SiteReader
	oauth *googleoauth.Client
	ep    Endpoints
	http  *http.Client
	now   func() time.Time
	// pageLimit is runReport's limit (§3.3: 100,000); tests lower it to page small fixtures.
	pageLimit int64

	// quotaMu guards quotaUntil: a property whose quota fell under its floor on the last answer waits
	// until the given instant before the next request (M5-f). Per process: a replica that has not seen
	// the low answer makes at most one request, whose own answer pauses it too.
	quotaMu    sync.Mutex
	quotaUntil map[string]time.Time
}

// New returns the GA4 adapter for Google's production APIs.
func New(sites SiteReader, oauth *googleoauth.Client) *Adapter {
	return NewWithEndpoints(sites, oauth, Google, nil)
}

// NewWithEndpoints returns the adapter for these API bases; hc nil is a plain client.
func NewWithEndpoints(sites SiteReader, oauth *googleoauth.Client, ep Endpoints, hc *http.Client) *Adapter {
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Minute}
	}
	return &Adapter{sites: sites, oauth: oauth, ep: ep, http: hc, now: time.Now, pageLimit: 100_000,
		quotaUntil: map[string]time.Time{}}
}

var (
	_ dataimport.Adapter          = (*Adapter)(nil)
	_ dataimport.PropertyLister   = (*Adapter)(nil)
	_ dataimport.EventLister      = (*Adapter)(nil)
	_ dataimport.SelectionApplier = (*Adapter)(nil)
	_ dataimport.HostnameLister   = (*Adapter)(nil)
	_ dataimport.PropertyResolver = (*Adapter)(nil)
	_ dataimport.GrantSharer      = (*Adapter)(nil)
	_ dataimport.PreviewTotaler   = (*Adapter)(nil)
)

// PreviewTotals implements dataimport.PreviewTotaler (the confirm screen's "In the property", state 5A):
// ONE runReport over [from, through] with the import's filter, by eventName, with Google's TOTAL row.
// Visitors, visits and pageviews are that totals row — Google's own deduplicated figures, never a sum
// over rows; events add up eventCount over every name but the four housekeeping events, which are
// never imported.
func (a *Adapter) PreviewTotals(ctx context.Context, job dataimport.Job, from, through string) (*dataimport.PreviewTotals, error) {
	s, err := a.open(job)
	if err != nil {
		return nil, err
	}
	f, err := a.filterFor(ctx, s, job)
	if err != nil {
		return nil, classify(err, a.now())
	}
	req := reportRequest(from, through, []string{"eventName"}, []string{"totalUsers", "sessions", "screenPageViews", "eventCount"},
		f.expression(nil), 0, dataimport.MaxPreviewEvents)
	req.MetricAggregations = []string{"TOTAL"}
	var out runReportResponse
	if err := s.call(ctx, http.MethodPost, a.ep.Data+"/"+job.PropertyID+":runReport", req, &out, reportTimeout); err != nil {
		return nil, classify(err, a.now())
	}
	t := &dataimport.PreviewTotals{}
	if len(out.Totals) > 0 && len(out.Totals[0].MetricValues) == 4 {
		m := out.Totals[0].MetricValues
		t.Visitors, t.Visits, t.Pageviews = metricInt(m[0].Value), metricInt(m[1].Value), metricInt(m[2].Value)
	}
	for _, r := range out.Rows {
		if len(r.DimensionValues) != 1 || len(r.MetricValues) != 4 || isHousekeeping(r.DimensionValues[0].Value) {
			continue
		}
		t.Events += metricInt(r.MetricValues[3].Value)
	}
	return t, nil
}

// GrantOptionKey is the source_options key naming the Google account a GA4 import's grant belongs to.
const GrantOptionKey = "google_sub"

// GrantShareKey implements dataimport.GrantSharer: Google revokes the whole (account, GA4 client) grant
// by any of its tokens, so a GA4 token is revoked only when no import still holds a credential of the
// same account. The account is read from the sealed credential itself; "" (a credential sealed without
// one) is revoked as before.
func (a *Adapter) GrantShareKey(raw []byte) (string, string) {
	c, err := decodeCredential(raw)
	if err != nil || c.GoogleSub == "" {
		return "", ""
	}
	return GrantOptionKey, c.GoogleSub
}

// Source implements dataimport.Adapter.
func (a *Adapter) Source() string { return sourceid.GA4 }

// Kind implements dataimport.Adapter.
func (a *Adapter) Kind() dataimport.Kind { return dataimport.KindOAuth }

// OAuth is the Google OAuth client the connect routes use: the same client id and secret the adapter
// refreshes with.
func (a *Adapter) OAuth() *googleoauth.Client { return a.oauth }

// Options is what a GA4 import keeps in data_imports.source_options: not secret, so not in the sealed
// credential. google_sub is what tells a reconnect by another account apart; google_email is shown on
// the import row only — 🔴 never in an audit payload or a log (Limited Use, §3.9).
type Options struct {
	GoogleSub   string   `json:"google_sub,omitempty"`
	GoogleEmail string   `json:"google_email,omitempty"`
	StreamIDs   []string `json:"stream_ids,omitempty"`
	Hostnames   []string `json:"hostnames,omitempty"`
}

// DecodeOptions reads an import's source options; unreadable options are empty ones.
func DecodeOptions(raw json.RawMessage) Options {
	var o Options
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &o)
	}
	return o
}

// Revoke implements dataimport.Adapter: the refresh token is revoked at Google, which revokes the whole
// grant. A grant Google already considers dead is success (the revocation queue retries). A credential
// that does not decode can never be revoked: Terminal, so it is given up and alerted on.
func (a *Adapter) Revoke(ctx context.Context, raw []byte) error {
	c, err := decodeCredential(raw)
	if err != nil {
		return dataimport.Terminal(dataimport.CodeReconnectRequired, err)
	}
	if err := a.oauth.Revoke(ctx, c.RefreshToken); err != nil {
		if errors.Is(err, googleoauth.ErrTokenInvalid) || errors.Is(err, googleoauth.ErrInvalidGrant) {
			return nil
		}
		return err
	}
	return nil
}

// accountSummaries is one page of accountSummaries.list.
type accountSummaries struct {
	AccountSummaries []struct {
		Account           string `json:"account"`
		DisplayName       string `json:"displayName"`
		PropertySummaries []struct {
			Property    string `json:"property"`
			DisplayName string `json:"displayName"`
		} `json:"propertySummaries"`
	} `json:"accountSummaries"`
	NextPageToken string `json:"nextPageToken"`
}

type dataStreams struct {
	DataStreams []struct {
		Name          string `json:"name"`
		Type          string `json:"type"`
		DisplayName   string `json:"displayName"`
		WebStreamData *struct {
			DefaultURI string `json:"defaultUri"`
		} `json:"webStreamData"`
	} `json:"dataStreams"`
	NextPageToken string `json:"nextPageToken"`
}

// maxListPages bounds a paging loop: 200 per page, so 100 pages is 20,000 accounts or streams.
const maxListPages = 100

// ListProperties implements dataimport.PropertyLister (M5-c): accountSummaries with the full pageToken
// loop, then each property's WEB streams — the resolver's input (there is no picker: the server
// chooses, ResolveProperty). An account with no property lists none, which resolves to
// no_matching_property.
func (a *Adapter) ListProperties(ctx context.Context, job dataimport.Job) ([]dataimport.Property, error) {
	s, err := a.open(job)
	if err != nil {
		return nil, err
	}
	var props []dataimport.Property
	token := ""
	for page := 0; ; page++ {
		if page == maxListPages {
			return nil, errors.New("ga4: accountSummaries did not stop paging")
		}
		q := url.Values{"pageSize": {"200"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		var out accountSummaries
		if err := s.call(ctx, http.MethodGet, a.ep.Admin+"/accountSummaries?"+q.Encode(), nil, &out, adminTimeout); err != nil {
			return nil, classify(err, a.now())
		}
		for _, acc := range out.AccountSummaries {
			for _, p := range acc.PropertySummaries {
				if !propertyIDPattern.MatchString(p.Property) {
					continue
				}
				props = append(props, dataimport.Property{ID: p.Property, Name: textclean.Clean(p.DisplayName)})
			}
		}
		if out.NextPageToken == "" {
			break
		}
		token = out.NextPageToken
	}
	for i := range props {
		streams, err := a.webStreams(ctx, s, props[i].ID)
		if err != nil {
			return nil, classify(err, a.now())
		}
		props[i].Streams = streams
		if len(streams) > 0 {
			props[i].URL = streams[0].URL
		}
	}
	return props, nil
}

// ResolveProperty implements dataimport.PropertyResolver (ruling 29-09-2026, Search Console's
// FindMatchingProperty precedent): the property one of whose WEB streams has a defaultUri host equal to
// the site's domain or its "www." variant — lower case, the port stripped, compared both ways. Exactly
// one is the import's property, returned with URL set to the matching stream's address. None is
// no_matching_property and several is several_matching_properties, each with a detail naming the
// web-stream HOSTS found: hosts only, never a property's name or an account's address.
func (a *Adapter) ResolveProperty(props []dataimport.Property, siteDomain string) (*dataimport.Property, error) {
	domain := bareHost(siteDomain)
	var matches []dataimport.Property
	hosts := map[string]bool{}
	for _, p := range props {
		match := ""
		for _, st := range p.Streams {
			h := StreamHost(st.URL)
			if h == "" {
				continue
			}
			hosts[h] = true
			if match == "" && domain != "" && bareHost(h) == domain {
				match = st.URL
			}
		}
		if match != "" {
			p.URL = match
			matches = append(matches, p)
		}
	}
	found := make([]string, 0, len(hosts))
	for h := range hosts {
		found = append(found, h)
	}
	sort.Strings(found)
	switch len(matches) {
	case 1:
		return &matches[0], nil
	case 0:
		detail := "No web data streams were found."
		if len(found) > 0 {
			detail = "Web data streams found: " + strings.Join(found, ", ")
		}
		return nil, dataimport.Terminal(CodeNoMatchingProperty, &dataimport.SourceDetail{Text: detail})
	}
	var matched []string
	seen := map[string]bool{}
	for _, m := range matches {
		if h := StreamHost(m.URL); !seen[h] {
			seen[h] = true
			matched = append(matched, h)
		}
	}
	sort.Strings(matched)
	return nil, dataimport.Terminal(CodeSeveralMatchingProperties, &dataimport.SourceDetail{
		Text: fmt.Sprintf("%d properties have a web data stream for %s", len(matches), strings.Join(matched, ", "))})
}

// StreamHost is a web stream's defaultUri as its host: lower case, the port and a trailing dot
// stripped; "" when it names none. A defaultUri without a scheme is read as https.
func StreamHost(uri string) string {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return ""
	}
	if !strings.Contains(uri, "://") {
		uri = "https://" + uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

// bareHost is a host without its "www." (and case, and a trailing dot): what "compared both ways" means.
func bareHost(h string) string {
	return strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), "."), "www.")
}

// webStreams is a property's WEB data streams (app streams are not a website's history).
func (a *Adapter) webStreams(ctx context.Context, s *session, propertyID string) ([]dataimport.PropertyStream, error) {
	var out []dataimport.PropertyStream
	token := ""
	for page := 0; ; page++ {
		if page == maxListPages {
			return nil, errors.New("ga4: dataStreams did not stop paging")
		}
		q := url.Values{"pageSize": {"200"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		var ds dataStreams
		if err := s.call(ctx, http.MethodGet, a.ep.Admin+"/"+propertyID+"/dataStreams?"+q.Encode(), nil, &ds, adminTimeout); err != nil {
			return nil, err
		}
		for _, d := range ds.DataStreams {
			if d.Type != "WEB_DATA_STREAM" {
				continue
			}
			id := d.Name[strings.LastIndexByte(d.Name, '/')+1:]
			if id == "" || !isDigits(id) {
				continue
			}
			uri := ""
			if d.WebStreamData != nil {
				uri = textclean.Clean(d.WebStreamData.DefaultURI)
			}
			out = append(out, dataimport.PropertyStream{ID: id, Name: textclean.Clean(d.DisplayName), URL: uri})
		}
		if ds.NextPageToken == "" {
			return out, nil
		}
		token = ds.NextPageToken
	}
}

// Selection is the confirm step's choice for a GA4 property (M5-d): the web streams to read and the
// hostnames to keep.
type Selection struct {
	StreamIDs []string `json:"stream_ids"`
	Hostnames []string `json:"hostnames"`
}

// ApplySelection implements dataimport.SelectionApplier: every stream must be one of the property's web
// streams as the credential sees them now, at least one of each is required, and the hostnames are
// stored lower case, deduplicated, in the order given. The import's other options (the Google account)
// are kept.
//
// * A hostname must be the site's own domain or its "www." variant (ruling 30-09-2026): a
// * property can measure other websites (a mirror, a staging copy, a scraper's copy), and their
// * traffic is not this site's history. The hostnames preview lists the others for information only;
// * this is where a crafted request is refused.
func (a *Adapter) ApplySelection(job dataimport.Job, prop dataimport.Property, siteDomain string, raw json.RawMessage) (json.RawMessage, error) {
	var sel Selection
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sel); err != nil {
		return nil, dataimport.Terminal(CodeInvalidSelection, fmt.Errorf("ga4: the selection does not decode: %w", err))
	}
	if len(sel.StreamIDs) == 0 || len(sel.StreamIDs) > maxStreams {
		return nil, dataimport.Terminal(CodeInvalidSelection, errors.New("ga4: choose at least one web stream"))
	}
	if len(sel.Hostnames) == 0 || len(sel.Hostnames) > maxHostnames {
		return nil, dataimport.Terminal(CodeInvalidSelection, errors.New("ga4: choose at least one hostname"))
	}
	web := map[string]bool{}
	for _, st := range prop.Streams {
		web[st.ID] = true
	}
	domain := bareHost(siteDomain)
	if domain == "" {
		return nil, fmt.Errorf("ga4: the site has no domain to match hostnames against")
	}
	opts := DecodeOptions(job.Options)
	opts.StreamIDs, opts.Hostnames = nil, nil
	seen := map[string]bool{}
	for _, id := range sel.StreamIDs {
		if !web[id] {
			return nil, dataimport.Terminal(CodeStreamNotFound, fmt.Errorf("ga4: %q is not a web stream of the property", truncate(id)))
		}
		if !seen["s:"+id] {
			seen["s:"+id] = true
			opts.StreamIDs = append(opts.StreamIDs, id)
		}
	}
	for _, h := range sel.Hostnames {
		host := strings.TrimSuffix(strings.ToLower(textclean.Clean(h)), ".")
		if host == "" || len(host) > maxHostBytes || strings.ContainsAny(host, " /?#@") {
			return nil, dataimport.Terminal(CodeInvalidSelection, fmt.Errorf("ga4: %q is not a hostname", truncate(h)))
		}
		if host != domain && host != "www."+domain {
			return nil, dataimport.Terminal(CodeInvalidSelection, fmt.Errorf("ga4: %q is not the site's domain", truncate(h)))
		}
		if !seen["h:"+host] {
			seen["h:"+host] = true
			opts.Hostnames = append(opts.Hostnames, host)
		}
	}
	return json.Marshal(opts)
}

// ListHostnames implements dataimport.HostnameLister (M5-d): hostName × screenPageViews over the plan's
// range, web streams only, most viewed first (at most maxHostnameRows), with the total over every
// hostname for the share.
func (a *Adapter) ListHostnames(ctx context.Context, job dataimport.Job, from, through string) (*dataimport.HostnameReport, error) {
	s, err := a.open(job)
	if err != nil {
		return nil, err
	}
	f, err := a.filterFor(ctx, s, job)
	if err != nil {
		return nil, classify(err, a.now())
	}
	req := reportRequest(from, through, []string{"hostName"}, []string{"screenPageViews"}, f.expression(nil), 0, maxHostnameRows)
	req.OrderBys = []orderBy{{Metric: &metricOrder{MetricName: "screenPageViews"}, Desc: true}, {Dimension: &dimensionOrder{DimensionName: "hostName"}}}
	req.MetricAggregations = []string{"TOTAL"}
	var out runReportResponse
	if err := s.call(ctx, http.MethodPost, a.ep.Data+"/"+job.PropertyID+":runReport", req, &out, reportTimeout); err != nil {
		return nil, classify(err, a.now())
	}
	rep := &dataimport.HostnameReport{Hosts: []dataimport.HostnameShare{}}
	for _, r := range out.Rows {
		if len(r.DimensionValues) < 1 || len(r.MetricValues) < 1 {
			continue
		}
		host := strings.ToLower(textclean.Clean(r.DimensionValues[0].Value))
		if host == "" {
			continue
		}
		rep.Hosts = append(rep.Hosts, dataimport.HostnameShare{Host: host, Pageviews: metricInt(r.MetricValues[0].Value)})
	}
	if len(out.Totals) > 0 && len(out.Totals[0].MetricValues) > 0 {
		rep.Total = metricInt(out.Totals[0].MetricValues[0].Value)
	} else {
		for _, h := range rep.Hosts {
			rep.Total += h.Pageviews
		}
	}
	sort.SliceStable(rep.Hosts, func(i, j int) bool { return rep.Hosts[i].Pageviews > rep.Hosts[j].Pageviews })
	return rep, nil
}

// maxHostnameRows bounds the hostnames list (spam hostnames can run to thousands).
const maxHostnameRows = 1000

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func truncate(s string) string { return googleoauth.Truncate(s, 80) }
