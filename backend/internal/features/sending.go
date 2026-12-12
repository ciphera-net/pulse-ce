package features

// MaySend reports whether a job that sends customer email may act now, and, when it may not, which
// switch stops it: the umbrella customer-email-disabled first, then the job's own switch. Both fail
// closed, so until the rules have loaded the answer is no (a pod start never sends before the
// switches are known), and so is Off's (no Unleash, no sending).
//
// A job asks once, at the top of its tick, and on no skips the whole tick: no selection, no ledger
// write, no send. Shadow mode is not the off state (it writes the ledger, which suppresses a later
// real send), so a skipped tick touches nothing; the job only stamps its heartbeat, because a paused
// job is alive.
func MaySend(f Flags, own string) (ok bool, engaged string) {
	if f.Disabled(CustomerEmailDisabled, FailClosed) {
		return false, CustomerEmailDisabled
	}
	if f.Disabled(own, FailClosed) {
		return false, own
	}
	return true, ""
}
