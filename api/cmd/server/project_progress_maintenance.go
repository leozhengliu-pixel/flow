package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/store"
)

func (s *server) runProjectProgressCompaction(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.store.CompactProjectProgress(ctx, func(report store.ProjectProgressMaintenanceReport) {
			if report.Examined > 0 {
				slog.Info("project progress compaction", "examined", report.Examined, "converted", report.Converted, "deferred", report.Deferred)
			}
		})
		if err != nil && ctx.Err() == nil {
			slog.Warn("project progress compaction deferred", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func runProjectProgressCommand(args []string) int {
	if len(args) == 0 || args[0] != "check" && args[0] != "unpack" {
		fmt.Fprintln(os.Stderr, "usage: flow-api project-progress check|unpack [--config FILE]")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, err := appconfig.LoadFileFromArgs(args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	configuration, err := appconfig.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	check := args[0] == "check"
	report, err := store.UnpackProjectProgress(ctx, configuration.Database, check, nil)
	if encodeErr := json.NewEncoder(os.Stdout).Encode(report); encodeErr != nil {
		fmt.Fprintln(os.Stderr, encodeErr)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "project progress:", err)
		return 2
	}
	if check && report.Examined > 0 {
		return 1
	}
	return 0
}
