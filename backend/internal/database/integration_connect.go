package database

// * "Connect again" (settings overhaul R31, an internal note): every connected
// * service on the Data settings page offers it beside Disconnect. It replaces the credential and keeps what Pulse
// * already fetched. ConnectGSCConnection and ConnectBunnyConnection are the two connect paths that, until then,
// * deleted every fetched row of the site before storing the new connection; ConnectBingConnection replaced Bing's
// * upsert, which kept another property's rows and announced a reconnect's first sync as a new connection's.

// * ConnectOutcome is what storing a Search Console, bunny.net or Bing connection did to the one the site already had.
// * The Search Console and bunny.net handlers record it in the audit log, and the bunny.net and Bing connects return it
// * to the client.
type ConnectOutcome string

const (
	// * ConnectNew: the site had no connection, and a new one was stored.
	ConnectNew ConnectOutcome = "new"
	// * ConnectAgain: the site had a connection to the same Search Console property, pull zone or Bing property. The
	// * credential was replaced, the error state cleared, and every row Pulse had fetched was kept.
	ConnectAgain ConnectOutcome = "again"
	// * ConnectSwitched: the site had a connection to a DIFFERENT property or pull zone. The rows Pulse had fetched
	// * belong to the old one, so they were deleted, and the connection starts over as a new one.
	ConnectSwitched ConnectOutcome = "switched"
)

// * connectOutcome is the outcome for a site that had a connection or not (exists), to the same property or pull zone
// * as the one being connected or not (sameSource). sameSource is ignored when there is no connection.
func connectOutcome(exists, sameSource bool) ConnectOutcome {
	switch {
	case !exists:
		return ConnectNew
	case sameSource:
		return ConnectAgain
	default:
		return ConnectSwitched
	}
}
