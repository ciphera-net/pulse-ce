//go:build community && !paid

package edition

// PaidFeatures is false in the free Community Edition: its build leaves the paid features' code out
// (features_paid.go says which features they are).
const PaidFeatures = false
