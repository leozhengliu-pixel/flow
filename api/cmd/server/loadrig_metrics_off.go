//go:build !loadtest

package main

import (
	"context"
	"net/http"
	"time"
)

func recordLoadRigMetadataMode(bool)                                            {}
func startLoadRigMetrics() (string, func())                                     { return "", func() {} }
func observeLoadRigGates(*server)                                               {}
func withLoadRigRoute(ctx context.Context, _ string) context.Context            { return ctx }
func markLoadRigProjectViewer(http.ResponseWriter)                              {}
func workspaceCheckStart() time.Time                                            { return time.Time{} }
func diagnoseWorkspaceRefusal(*server, *http.Request, string, error, time.Time) {}
