package calendar

import "testing"

// SetMaxEvents is for the tests outside of the package.
func SetMaxEvents(t *testing.T, n int) {
	old := maxEvents
	maxEvents = n
	t.Cleanup(func() { maxEvents = old })
}

// SetMaxOccurrences is for the tests outside of the package.
func SetMaxOccurrences(t *testing.T, n int) {
	old := maxOccurrences
	maxOccurrences = n
	t.Cleanup(func() { maxOccurrences = old })
}
