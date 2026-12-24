//go:build documentmeasure

package main

import "testing"

// Exercise fresh documents so each edit starts a revision. Check all 200
// notifications after every timed write, before moving to the next sample.
func TestDocumentRecipientsCostMeasured(t *testing.T) {
	t.Run("one team", func(t *testing.T) { measureDocumentRecipients(t, false, 5) })
	t.Run("many teams", func(t *testing.T) { measureDocumentRecipients(t, true, 5) })
}
