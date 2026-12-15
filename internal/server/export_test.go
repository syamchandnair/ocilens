package server

import "time"

// SetTagIndexBudget lets tests shorten tagIndexBudget; it returns a restore func.
func SetTagIndexBudget(d time.Duration) func() {
	old := tagIndexBudget
	tagIndexBudget = d
	return func() { tagIndexBudget = old }
}
