package dataimport

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/safelog"
)

const (
	// revokeTimeout bounds one revoke call at a source.
	revokeTimeout = 10 * time.Second
	// revokeLease hides a claimed revocation from every other claim while it is attempted. Far
	// longer than revokeTimeout, so it only runs out when the worker holding it died.
	revokeLease = 2 * time.Minute
	revokeBatch = 10
	// maxRevokeAttempts transient refusals, backed off 1 min doubling to 1 h (about five hours
	// in all), and the revocation is given up: logged, counted as abandoned, and alerted on.
	maxRevokeAttempts = 10
	revokeBackoffMin  = time.Minute
	revokeBackoffMax  = time.Hour
)

// errGrantShared: the credential's grant is still held by another import (GrantSharer), so it is not
// revoked at the source: the queue row is settled and the token dropped.
var errGrantShared = errors.New("another import still holds this credential's grant")

// GrantSharer is implemented by an adapter whose source revokes a whole GRANT by any one of its tokens
// (GA4: one grant per Google account and OAuth client, ruling 29-09-2026). GrantShareKey names the
// grant a credential belongs to as a source_options key and value ("google_sub", the account); ""
// when it cannot tell, which revokes as any other source does. The drain revokes only when no import
// of the source still holds a credential under that key — REFERENCE COUNTING. Drains are serialized
// under the worker's lock, so of two imports of one account the first to finish keeps the grant for
// the other, and the last one's drain revokes it.
type GrantSharer interface {
	GrantShareKey(credential []byte) (optionKey, value string)
}

// errUnrevocable marks a queued credential nothing here can ever revoke: it does not decrypt
// under ENCRYPTION_KEY. Retrying cannot help.
var errUnrevocable = errors.New("the credential does not decrypt")

// Revoker drains the revocation queue (data_import_revocations, migration 195): every source
// credential the estate has stopped holding is revoked at its source, at least once, whatever
// crashed in between.
//
// 🔑 WHY A QUEUE AND NOT A CALL. A credential is forgotten by a database write — finish, fail,
// cancel, expiry, erasure, a soft delete, or a cascade from a site, workspace or account delete.
// Revoking from memory after that write meant a pod killed between the two left a live grant
// that no row, metric or log could ever find again, and a HARD delete had to call the source
// synchronously, on the request path, before its cascade took the only copy. Now the write
// itself queues the credential (a trigger, in the same transaction), and this drains the queue:
// claimed under a lease, revoked, and only then deleted. A worker that dies mid-revoke leaves the
// row to be retried; a delete path never waits on a source.
//
// Wired into the worker whether or not the data-import-disabled kill switch lets it step imports:
// engaging the switch must not strand a queued credential.
type Revoker struct {
	db       *database.Client
	key      string
	registry *Registry
	now      func() time.Time
}

// NewRevoker returns a revoker that opens credentials with encryptionKey (ENCRYPTION_KEY) and
// revokes through the registry's adapters.
func NewRevoker(db *database.Client, encryptionKey string, registry *Registry) *Revoker {
	return &Revoker{db: db, key: encryptionKey, registry: registry, now: time.Now}
}

// Drain revokes queued credentials of the registered sources until none is due or `until`
// passes, and returns how many it settled (revoked, rescheduled or given up). A revocation whose
// source has no adapter here is never claimed: it goes overdue and the stuck alert names it.
func (r *Revoker) Drain(ctx context.Context, until time.Time) int {
	sources := r.registry.Sources()
	if len(sources) == 0 {
		return 0
	}
	settled := 0
	for ctx.Err() == nil && r.now().Before(until) {
		batch, err := r.db.ClaimDataImportRevocations(ctx, sources, revokeBatch, revokeLease)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("data import: failed to claim queued revocations", "component", "dataimport", "error", err)
			}
			return settled
		}
		if len(batch) == 0 {
			return settled
		}
		for _, rev := range batch {
			// * A claimed row is attempted even past `until`: leaving it would only make it wait out
			// * its lease. The batch bounds how far past.
			if r.settle(ctx, rev) {
				settled++
			}
		}
	}
	return settled
}

// settle attempts one claimed revocation and records the outcome. Reports false when the attempt
// was cut short by this process (shutdown, a lost lock): the row keeps its lease, and whoever
// claims it once the lease runs out tries again.
func (r *Revoker) settle(ctx context.Context, rev database.DataImportRevocation) bool {
	err := r.revoke(ctx, rev)
	if err != nil && ctx.Err() != nil {
		return false
	}
	// * The bookkeeping runs on its own context: a revoke that reached the source must be
	// * recorded even when shutdown begins a moment later.
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	log := slog.With("component", "dataimport", "import_id", rev.ImportID, "source", rev.Source)

	var term *TerminalError
	retryable := err != nil && !errors.Is(err, errUnrevocable) && !errors.As(err, &term)
	switch {
	case errors.Is(err, errGrantShared):
		// * Settled, nothing asked of the source: the token is dropped with the queue row, and the grant
		// * stays live for the import that still holds it. An outcome with the import id, never the account.
		metrics.DataImportRevocations.WithLabelValues("kept_shared").Inc()
		safelog.Printf("data import: grant kept for another import that still holds it; this import's token dropped, not revoked import_id=%s source=%s",
			rev.ImportID, rev.Source)
	case err == nil:
		metrics.DataImportRevocations.WithLabelValues("revoked").Inc()
		if a, ok := r.registry.Get(rev.Source); ok && cannotRevoke(a) {
			// * Settled, but nothing was revoked: the log must not say it was (Matomo, M10-j).
			log.Info("data import: credential forgotten; its source offers no way to revoke it, so it stays valid there until the account owner deletes it")
			break
		}
		log.Info("data import: credential revoked at its source")
	case retryable && rev.Attempts+1 < maxRevokeAttempts:
		after := revokeBackoff(rev.Attempts + 1)
		if rerr := r.db.RetryDataImportRevocation(bctx, rev.ID, after); rerr != nil {
			log.Error("data import: could not reschedule a refused revoke; its lease will expire and it is retried then",
				"error", rerr)
			return true
		}
		metrics.DataImportRevocations.WithLabelValues("retried").Inc()
		log.Warn("data import: the source refused a revoke; will retry", "attempt", rev.Attempts+1, "after", after, "error", err)
		return true
	default:
		metrics.DataImportRevocations.WithLabelValues("abandoned").Inc()
		log.Error("data import: gave up revoking a credential; it stays valid at the source until it expires or the account owner revokes it",
			"attempts", rev.Attempts+1, "error", err)
	}
	if derr := r.db.DeleteDataImportRevocation(bctx, rev.ID); derr != nil {
		// * The row stays and is claimed again when its lease runs out. A second revoke of a
		// * credential already revoked is harmless: Adapter.Revoke answers nil for one.
		log.Error("data import: a settled revocation could not be removed from the queue", "error", derr)
	}
	return true
}

// revoke opens one queued credential and revokes it at its source, bounded by revokeTimeout.
// The credential is decrypted here and in the worker only, and never logged.
func (r *Revoker) revoke(ctx context.Context, rev database.DataImportRevocation) error {
	adapter, ok := r.registry.Get(rev.Source)
	if !ok {
		// * Unreachable while Drain claims registered sources only; retried rather than dropped.
		return errors.New("no adapter is registered for this source")
	}
	plaintext, err := openCredential(r.key, rev.EncryptedCredential)
	if err != nil {
		return errUnrevocable
	}
	if g, ok := adapter.(GrantSharer); ok {
		if key, value := g.GrantShareKey(plaintext); key != "" && value != "" {
			holders, err := r.db.CountDataImportCredentialHolders(ctx, rev.Source, key, value)
			if err != nil {
				return err
			}
			if holders > 0 {
				return errGrantShared
			}
		}
	}
	rctx, cancel := context.WithTimeout(ctx, revokeTimeout)
	defer cancel()
	return adapter.Revoke(rctx, plaintext)
}

// Unrevocable is implemented by an adapter whose source offers no way to revoke a credential Pulse
// held (Matomo: a token_auth is deleted only from its owner's own session, PULSE-117 M10-j). Its
// Revoke answers nil, so the queue row settles without an alert for a permanent, non-actionable fact;
// the settle is logged as a credential forgotten, never as one revoked.
type Unrevocable interface {
	CannotRevoke() bool
}

func cannotRevoke(a Adapter) bool {
	u, ok := a.(Unrevocable)
	return ok && u.CannotRevoke()
}

// revokeBackoff is the wait before the n-th retry of a refused revoke.
func revokeBackoff(n int) time.Duration {
	return doubling(n, revokeBackoffMin, revokeBackoffMax)
}
