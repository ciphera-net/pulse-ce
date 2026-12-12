package partition

import "time"

// monthsBetween returns whole months from now to upperBound (0 if not in the future).
func monthsBetween(now, upperBound time.Time) int {
	m := (upperBound.Year()-now.Year())*12 + int(upperBound.Month()-now.Month())
	if m < 0 {
		return 0
	}
	return m
}
