package chimport

// Test seams (see Reconciler's fields).

func SetAfterFirstPage(r *Reconciler, f func()) { r.afterFirstPage = f }
func SetBeforeReady(r *Reconciler, f func())    { r.beforeReady = f }
