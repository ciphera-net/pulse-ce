package aggregator

// SetAfterReadStartHookForTest installs a hook that aggregatePageDaily runs after it reads the
// clock and before it reads events. Compiled into the test binary only.
func SetAfterReadStartHookForTest(a *Aggregator, f func()) { a.afterReadStartForTest = f }
