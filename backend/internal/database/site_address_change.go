package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lib/pq"
)

// Changing a site's address until its first visit (an internal note;
// ruling R10: free to change while the site has no data, locked once visits are counted).
//
// 🔑 ONE RULE, COMPOSED WHERE IT IS APPLIED. What keeps a site's address from being changed is written once below:
// siteAddressRowFreeSQL (the site's own row), siteHasCountedVisitsSQL (a visit the row does not show yet) and
// siteAddressAttachments (what a person connected). The readings the verdict makes (SiteHasCountedVisits,
// SiteAddressAttachments) and the change's own statement (ChangeSiteAddress) are built from those three, so the
// answer a person is given and what the statement then does cannot drift apart. Every fragment names the site's id
// as $1.

// What can be attached to a site that was matched to its address when the person connected it.
const (
	AttachedSearchConsole = "search_console"
	AttachedBing          = "bing"
	AttachedCDN           = "cdn"
	AttachedImport        = "import"
)

// siteAddressAttachments is every kind of thing matched to a site's address, with the test that the site whose id is
// $1 has one, in the order an answer lists them. An import is removed by cancelling it (CancelDataImport), so a
// cancelled one is not attached.
var siteAddressAttachments = []struct{ name, exists string }{
	{AttachedSearchConsole, `EXISTS (SELECT 1 FROM gsc_connections   WHERE site_id = $1)`},
	{AttachedBing, `EXISTS (SELECT 1 FROM bing_connections  WHERE site_id = $1)`},
	{AttachedCDN, `EXISTS (SELECT 1 FROM bunny_connections WHERE site_id = $1)`},
	{AttachedImport, `EXISTS (SELECT 1 FROM data_imports      WHERE site_id = $1 AND status <> 'cancelled')`},
}

// siteAddressRowFreeSQL is what the site's own row must say for its address to be changed: live, no first visit,
// not the demo.
const siteAddressRowFreeSQL = `id = $1 AND deleted_at IS NULL AND first_event_at IS NULL AND is_demo = false`

// MaxSiteNameLen is the longest name a site may have. The API refuses a longer one (api.MaxSiteNameLen is this
// number), and a change of address must not write one: a site named after its address is renamed only to an address
// that fits (ChangeSiteAddress).
const MaxSiteNameLen = 100

// siteHasCountedVisitsSQL is true when ingest has accepted an event for the site whose id is $1, whatever the
// site's own row says.
//
// 🔴 Why a second witness beside first_event_at. Since 04-12-2026 ingest stamps a site's first visit BEFORE it
// accepts the event (StampFirstVisitAt), so a visit accepted from then on is always on the row. This witness is for
// every visit that was accepted without that: by a server that ran the older rule (the buffer stamped a site only
// after its flush, and a stamp that failed was logged and not tried again until the site's next event, so a site
// could hold stored visits and still read as never visited). ingest_accepted_daily (migration 237) counts every
// event the buffer accepted, per site and day, from its own flusher, which keeps a failed flush and sends it again
// until it is stored. It lives in this database, so the change's statement can ask it in the same breath.
//
// What it does NOT cover: the flusher writes every ten seconds, and the count is of what was accepted before that
// write. A visit that a server of the older rule accepted in the seconds before a change is on neither witness
// yet. Only the minutes in which a release replaces those servers have such a server. No screen offers the change
// until the release that brings this rule is out everywhere; the route itself answers from the first server that
// has it, so a call made by hand in those minutes is not covered (the security review, 5.5).
const siteHasCountedVisitsSQL = `EXISTS (SELECT 1 FROM ingest_accepted_daily WHERE site_id = $1)`

// SiteAddressAttachments names what is attached to a site and was matched to its address: a Search Console, a Bing
// or a CDN connection, and a data import that was not removed. In that order; empty when nothing is attached.
//
// A site's address is not changed while any of them exists. The person removes it first: nothing a person connected
// is ever deleted for them by a change of address.
func (c *Client) SiteAddressAttachments(ctx context.Context, siteID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tests := make([]string, len(siteAddressAttachments))
	has := make([]bool, len(siteAddressAttachments))
	dest := make([]any, len(siteAddressAttachments))
	for i, a := range siteAddressAttachments {
		tests[i], dest[i] = a.exists, &has[i]
	}
	if err := c.getDB().QueryRowContext(ctx, `SELECT `+strings.Join(tests, ", "), siteID).Scan(dest...); err != nil {
		return nil, fmt.Errorf("read what is attached to a site's address: %w", err)
	}
	var attached []string
	for i, a := range siteAddressAttachments {
		if has[i] {
			attached = append(attached, a.name)
		}
	}
	return attached, nil
}

// SiteHasCountedVisits reports whether ingest has accepted an event for the site (siteHasCountedVisitsSQL): the
// lock's second witness, for a site whose first_event_at is still null.
func (c *Client) SiteHasCountedVisits(ctx context.Context, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var counted bool
	if err := c.getDB().QueryRowContext(ctx, `SELECT `+siteHasCountedVisitsSQL, siteID).Scan(&counted); err != nil {
		return false, fmt.Errorf("read whether a site has counted visits: %w", err)
	}
	return counted, nil
}

// ErrSiteAddressChanged: the site no longer has the address a result was made for, or the site is gone. The result
// was not written. It is no fault: the work was overtaken by a change of address, and whoever did it starts again
// from the site as it is now.
var ErrSiteAddressChanged = errors.New("the site's address is no longer the one this result describes")

// whileSiteHasAddress runs write in a transaction, and only while the site still has the address host: it takes a
// key-share lock on the site's row with that address in the condition, and answers ErrSiteAddressChanged without
// calling write when no such row exists.
//
// 🔴 Why this exists. Until 04-12-2026 a site's address never changed, so everything that looks at a site's address
// for a while and then stores what it found wrote under the site's id alone: the daily picture (rendered up to a
// quarter of an hour after the address was read), a performance check (minutes), and more. A site's address can
// now be changed until its first visit (ChangeSiteAddress), and that change deletes what described the old
// address. A look at the old address that finishes afterwards must not put it back.
//
// 🔑 Exact, not narrow: the change takes FOR UPDATE on the same row, which a key-share lock conflicts with. So
// either this lock comes first, the change waits, and its own deletes then take the row written here with them; or
// the change comes first, this waits, reads the row as it is afterwards, and finds another address. A key-share
// lock is the weakest there is: it holds up nothing but that change and the site's deletion.
//
// A result written on the site's own row needs none of this: its UPDATE carries `domain = $n` itself
// (UpdateDetectedSiteFramework, VerifySiteAt).
func (c *Client) whileSiteHasAddress(ctx context.Context, siteID, host string, write func(tx *sql.Tx) error) error {
	tx, err := c.getDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin a write for a site's address: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var one int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sites WHERE id = $1 AND domain = $2 FOR KEY SHARE`, siteID, host).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSiteAddressChanged
	}
	if err != nil {
		return fmt.Errorf("hold a site's address for a write: %w", err)
	}
	if err := write(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit a write for a site's address: %w", err)
	}
	return nil
}

// ErrSiteAddressTaken: another site holds the address the change asked for. The table's own unique rule on the
// address said so, in the statement itself: somebody took it between the verdict and the change.
var ErrSiteAddressTaken = errors.New("the site address is taken")

// sitesDomainUnique and sitesUserSlugUnique are the two unique rules a change of address can meet: the address
// (migration 001) and the slug per person (migration 109).
const (
	sitesDomainUnique   = "sites_domain_key"
	sitesUserSlugUnique = "idx_sites_user_slug"
)

// violatesUnique reports whether err is Postgres refusing a row for the unique rule named constraint.
func violatesUnique(err error, constraint string) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == constraint
}

// SiteAddressSlug is the slug a site's address gives: the address with its dots as hyphens, as CreateSite writes it.
func SiteAddressSlug(host string) string { return strings.ReplaceAll(host, ".", "-") }

// siteAddressSlugOfItsOwn is the slug a changed or created site gets when the plain one is another site's of the same
// person (two addresses can make one slug: a.b.com and a-b.com). It cannot be anybody's plain slug, now or later: an
// address holds only a to z, 0 to 9, hyphens and dots, so no plain slug ever holds an underscore. And it cannot be
// another site's fallback, because it ends in this site's own id. ChangeSiteAddress falls back to it, and so does
// CreateSite (since 10-12-2026: until then the second of two such addresses answered 500 at its creation).
//
// 🔴 Never the old slug kept. A site that moved from x.com and kept "x-com" would make the same person's later
// creation of x.com take the fallback slug for an address that was never taken.
func siteAddressSlugOfItsOwn(host, siteID string) string {
	return SiteAddressSlug(host) + "_" + siteID
}

// ChangeSiteAddress gives a live site that has no visit and nothing attached the address host, and takes along
// everything in this database that described the old address. One transaction: all of it happens or none of it.
// changed is false when the site does not qualify (a first visit or a connection came in between, the site waits
// to be deleted or is gone, or it is the demo) or has the address host already (another change to it came first).
// The caller reads the site again to say which. from is the address the site had, read under the lock: what
// the change replaced, whatever the caller read earlier. It is empty unless changed.
//
// How it decides, and why in this order:
//
//  1. The site's row is locked FOR UPDATE, and read: live, no first visit, not the demo. The lock is what lets the
//     next step be exact. Every row that points at a site (a connection, an import) holds a key-share lock on the
//     site's row from its insert until its transaction ends, and FOR UPDATE waits for those. It also waits for the
//     stamp of a first visit, which is an update of this row, and then reads the row as stamped. Ingest makes that
//     stamp before it accepts a site's first event, in a statement that carries the address (StampFirstVisitAt):
//     so a server that runs this rule accepts no visit under the old address once this lock is held, and none it
//     accepted before is missed. (A server of the rule before it stamps nothing at that point: see
//     siteHasCountedVisitsSQL for what covers its visits and what does not.)
//  2. The address is changed by ONE statement that carries every condition again (siteAddressRowFreeSQL, no counted
//     visit, nothing attached). It runs under READ COMMITTED, so it reads what was committed while step 1 waited.
//     A connection or an import whose row was written before the lock was taken is therefore always seen, and
//     none can be written until this transaction ends.
//  3. With the address go, on the row: the slug (SiteAddressSlug; siteAddressSlugOfItsOwn when the plain one is
//     taken), the detected platform, the verified mark (ingest sets it when a request for the site's address
//     arrives, so it spoke of the old one), and the site's NAME when the name is the old address itself. And
//     beside the row: the site's picture, its performance checks and the time of the next one (due at once, so
//     the new address is measured at the checker's next round and not a week or a month on), the
//     counts of visits ingest dropped for it (the install reminder reads them as "traffic arrives"), and its
//     default uptime monitor, which is replaced by one for the new address (replaceDefaultUptimeMonitorTx).
//
// Work that was looking at the old address while this ran cannot put any of it back: each of those writers stores
// its result only while the site still has the address it looked at (whileSiteHasAddress, which the performance
// check's row AND its move of the schedule go through; `domain = $n` on the site's own row; and for the counts of
// dropped visits FlushIngestDrops, which holds the site's row with the address each count was made under).
//
// 🔑 The order of locks is the site's row first, then the rows beside it, here and in every one of those writers.
// A writer that took them the other way round (a row beside the site, then the site's row for a foreign key)
// would deadlock with this transaction.
//
// The whole transaction has MediumQueryTimeout, its wait for the site's row included: that wait is behind writes
// of milliseconds (a picture being stored, a flush of counts), and the step that weighs most is the delete of a
// default uptime monitor with its checks, up to ninety days of them.
//
// 🔴 What this cannot see, on the OTHER side: a connect handler that read the site's old address before the change
// and writes its row after this transaction ends. The row waits for the lock and then lands on the changed site.
// Closing that is the connect handlers' own change (their insert must name the address it was matched to); the
// security review accepts it (an internal note, 5.2).
//
// 🔑 The name follows only when it IS the address (compared without case): most sites are named after their
// address (39 of 51 live sites on production, and 14 of the 16 without a first visit, 04-12-2026), and such a site
// would otherwise go on being called by the address it left, everywhere its name is shown. A name a person chose
// stays as it is, and so does any name when the new address is longer than a name may be (MaxSiteNameLen): the
// site's settings could not be saved with it.
//
// The site's id, key, timezone and switches stay. host is a site's address as sitescan.SiteHost returns it.
func (c *Client) ChangeSiteAddress(ctx context.Context, siteID, host string) (from string, changed bool, err error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * READ COMMITTED, said out loud: step 2 must read what was committed while step 1 waited for the row. Under
	// * a stricter level it would read the transaction's first picture, taken before the wait.
	tx, err := c.getDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", false, fmt.Errorf("change a site's address: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * 1. The row, locked. id::text is the id as Postgres spells it, for the slug that ends in it.
	var id, oldHost string
	err = tx.QueryRowContext(ctx, `SELECT id::text, domain FROM sites WHERE `+siteAddressRowFreeSQL+` FOR UPDATE`, siteID).Scan(&id, &oldHost)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("change a site's address: lock the site: %w", err)
	}
	// * The site has this address already: another change to it came first, between the caller's reading and this
	// * lock. Not a change. Run all the same, the statement below would clear the site's picture, its checks and its
	// * verified mark a second time, for an address it did not leave.
	if oldHost == host {
		return "", false, nil
	}

	// * 2. The statement, with every condition the verdict read (api.siteAddressVerdict), judged again here.
	where := ` WHERE ` + siteAddressRowFreeSQL + ` AND NOT ` + siteHasCountedVisitsSQL
	for _, a := range siteAddressAttachments {
		where += ` AND NOT ` + a.exists
	}
	update := func(slug string) (bool, error) {
		res, err := tx.ExecContext(ctx, `
			UPDATE sites
			   SET domain = $2, slug = $3, detected_framework = NULL, is_verified = false, updated_at = NOW(),
			       name = CASE WHEN lower(name) = domain AND char_length($2) <= $4 THEN $2 ELSE name END`+where,
			siteID, host, slug, MaxSiteNameLen)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		return n == 1, nil
	}
	// * A refused row aborts the whole transaction in Postgres, so the first try stands behind a savepoint: when
	// * the slug's rule refuses it, the transaction goes back there and the statement runs once more with a slug
	// * that cannot clash. A taken slug must never read as a taken address.
	if _, err := tx.ExecContext(ctx, `SAVEPOINT site_address_slug`); err != nil {
		return "", false, fmt.Errorf("change a site's address: savepoint: %w", err)
	}
	changed, err = update(SiteAddressSlug(host))
	if violatesUnique(err, sitesUserSlugUnique) {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT site_address_slug`); err != nil {
			return "", false, fmt.Errorf("change a site's address: back to the savepoint: %w", err)
		}
		changed, err = update(siteAddressSlugOfItsOwn(host, id))
	}
	if violatesUnique(err, sitesDomainUnique) {
		return "", false, ErrSiteAddressTaken
	}
	if err != nil {
		return "", false, fmt.Errorf("change a site's address: %w", err)
	}
	if !changed {
		return "", false, nil
	}

	// * 3. What described the old address beside the row. In the transaction, so a step that fails takes the change
	// * back with it: a site at a new address must never keep the old one's picture or go on checking its uptime.
	// * The picture's row is deleted and not emptied: the daily sweep takes a site without a row at its next round.
	if _, err := tx.ExecContext(ctx, `DELETE FROM site_captures WHERE site_id = $1`, siteID); err != nil {
		return "", false, fmt.Errorf("change a site's address: clear the picture: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM performance_checks WHERE site_id = $1`, siteID); err != nil {
		return "", false, fmt.Errorf("change a site's address: clear the performance checks: %w", err)
	}
	// * The schedule spoke of the old address too. A scheduled check that ran before this change moved the next one
	// * a day, a week or a month ahead, and the rows it stored are deleted above: left alone, the page would show
	// * nothing for the new address until then. Due now, so the checker's next round measures the address the site
	// * has from here on. A check of the old address that is still running cannot move it on again: its own write
	// * of the schedule holds the address it measured (UpdatePerformanceNextCheckOf). A site without a schedule has
	// * no row here, and one whose checks are switched off is not picked up whatever this says.
	if _, err := tx.ExecContext(ctx, `UPDATE performance_config SET next_check_at = NOW() WHERE site_id = $1`, siteID); err != nil {
		return "", false, fmt.Errorf("change a site's address: make the next performance check due: %w", err)
	}
	// * What ingest dropped for the site while it had the old address (site_ingest_drops, counts by reason). The
	// * install reminder reads their sum as "requests reach Pulse and are dropped" (GetInstallNeverStarted), which is
	// * no statement about the new address.
	if _, err := tx.ExecContext(ctx, `DELETE FROM site_ingest_drops WHERE site_id = $1`, siteID); err != nil {
		return "", false, fmt.Errorf("change a site's address: clear the dropped-visit counts: %w", err)
	}
	if err := replaceDefaultUptimeMonitorTx(ctx, tx, siteID, oldHost, host); err != nil {
		return "", false, err
	}

	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("change a site's address: commit: %w", err)
	}
	return oldHost, true, nil
}

// replaceDefaultUptimeMonitorTx makes a site's default uptime monitor follow a change of address. The default
// monitor checks the site's home page (DefaultUptimeURL), so after the change it would go on checking the old
// address, which may be another team's site by then, while its emails name the new one.
//
// A monitor whose URL is exactly the old address's default is DELETED and a new one is made for the new address,
// with the person's settings carried over (interval, expected status, timeout, switched on or off) and the name
// following when it was the old address, as the default's name is.
//
// 🔴 A new row, never the old one pointed elsewhere. Its checks, daily figures and incidents describe the old
// address and go with the old row (ON DELETE CASCADE, migrations 029 and 135), with its certificate dates and what
// it was last seen as. And a check of the old address that is still running when the change commits can write
// nothing to the new monitor: its result names the old row's id, which is gone (uptime_checks refuses it).
//
// A monitor with any other URL is left as it is: that address was somebody's own choice.
func replaceDefaultUptimeMonitorTx(ctx context.Context, tx *sql.Tx, siteID, oldHost, newHost string) error {
	if _, err := tx.ExecContext(ctx, `
		WITH gone AS (
			DELETE FROM uptime_monitors
			 WHERE site_id = $1::uuid AND url = $2::text
			RETURNING name, check_interval_seconds, expected_status_code, timeout_seconds, enabled
		)
		INSERT INTO uptime_monitors (site_id, name, url, check_interval_seconds, expected_status_code, timeout_seconds, enabled)
		SELECT $1::uuid, CASE WHEN name = $3::text THEN $4::text ELSE name END, $5::text,
		       check_interval_seconds, expected_status_code, timeout_seconds, enabled
		  FROM gone`,
		siteID, DefaultUptimeURL(oldHost), oldHost, newHost, DefaultUptimeURL(newHost)); err != nil {
		return fmt.Errorf("change a site's address: replace the default uptime monitor: %w", err)
	}
	return nil
}
