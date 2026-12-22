//go:build !loadtest

package main

import "net/http"

// The first field of realtimeBudgetWriter has zero size in normal builds.
const traceSSEExits = false

type sseExitTrace struct{}

func (*sseExitTrace) start() bool                                  { return false }
func (*sseExitTrace) report()                                      {}
func noteSSEExit(http.ResponseWriter, string, string, error, bool) {}

func sseProjectionTrace(http.ResponseWriter) *sseExitTrace { return nil }
func (*sseExitTrace) beginProjection(int, bool)            {}
func (*sseExitTrace) projectionStep(string)                {}
func (*sseExitTrace) projectionFailed(error)               {}
