package main

import "testing"

// The closed lane is opt-in: anything the client sends that is not "open" must
// leave it closed, so a typo in the toggle script cannot pin the lane open.
func TestNormalizeBoardLanePreference(t *testing.T) {
	cases := map[string]string{
		"open":   boardLaneOpenValue,
		"OPEN":   boardLaneOpenValue,
		" open ": boardLaneOpenValue,
		"closed": boardLaneClosedValue,
		"true":   boardLaneClosedValue,
		"":       boardLaneClosedValue,
		"y":      boardLaneClosedValue,
	}
	for input, want := range cases {
		if got := normalizeBoardLanePreference(input); got != want {
			t.Errorf("normalizeBoardLanePreference(%q) = %q, want %q", input, got, want)
		}
	}
}
