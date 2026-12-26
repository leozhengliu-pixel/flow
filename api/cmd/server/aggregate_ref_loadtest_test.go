//go:build loadtest

package main

func checkAggregateRefsDuringTests() func() int {
	return func() int { return 0 }
}
