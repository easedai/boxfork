// Package count writes a number with a noun in the number that agrees with
// it, for the messages that a person reads: "1 sandbox", "2 sandboxes".
package count

import "strconv"

// Of is n with one after it where n is 1, and with many otherwise. The two
// forms can carry a verb as well: Of(n, "entry is", "entries are").
func Of(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
