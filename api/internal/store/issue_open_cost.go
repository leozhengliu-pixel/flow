//go:build !loadtest

package store

import "time"

type issueOpenCost struct{}

func (*issueOpenCost) mark(time.Time)               {}
func (*issueOpenCost) finish(time.Duration, string) {}

type issueHoldCost struct{}

func (*issueHoldCost) begin(time.Time, *issueOpenCost) {}
func (*issueHoldCost) opened(time.Duration, string)    {}
func (*issueHoldCost) end()                            {}
