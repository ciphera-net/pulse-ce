package sitereset

import "time"

// SetClock pins the clock the reset's bound and phase 2's grace are read from, until restore.
func SetClock(f func() time.Time) (restore func()) {
	prev := now
	now = f
	return func() { now = prev }
}

// CrashAfter makes phase 1 fail right after step k (0: right after the transaction), until restore.
func CrashAfter(k int, err error) (restore func()) {
	prev := afterStep
	afterStep = func(step int) error {
		if step == k {
			return err
		}
		return nil
	}
	return func() { afterStep = prev }
}

// DelayAfter makes phase 1 take d longer, right after step k, until restore.
func DelayAfter(k int, d time.Duration) (restore func()) {
	prev := afterStep
	afterStep = func(step int) error {
		if step == k {
			time.Sleep(d)
		}
		return nil
	}
	return func() { afterStep = prev }
}
