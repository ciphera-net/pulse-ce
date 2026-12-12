package botfilter

// pinnedNoSignOfLifeID is no_sign_of_life's verdict id, pinned so a change to VerdictID fails loudly.
const pinnedNoSignOfLifeID = "27cb713b-5cb4-5c25-8166-d82aa53dbc8c"

// pinnedManualID is the manual hold's verdict id (UUIDv5 of "botfilter/manual" in the same namespace), pinned for the
// same reason: every hold an operator placed by hand carries it.
const pinnedManualID = "8e09bf90-46ca-5ceb-b6bc-d53219309ef3"
