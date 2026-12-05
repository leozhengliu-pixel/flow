package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	appconfig "flow/api/internal/config"
	"flow/api/internal/store"
)

// runRecordJournalCaptureCommand is `server record-journal-capture ACTION`,
// run against the same configuration as the server (MySQL journal capture,
// docs/bounded-metadata-activation.md):
//
//	status         print the configured choice and the database's recorded
//	               capture, triggers and gaps
//	resync         schedule a journal repair of every workspace (after
//	               canonical rows were changed with SQL outside Flow)
//	drop-triggers  remove the journal triggers once every replica captures
//	               in the application (needs the TRIGGER grant)
//
// It prints a JSON report and exits 0, or 2 on an error.
func runRecordJournalCaptureCommand(args []string) int {
	return recordJournalCaptureCommand(args, os.Stdout, os.Stderr)
}

func recordJournalCaptureCommand(args []string, stdout, stderr io.Writer) int {
	previousLogger, previousOutput := slog.Default(), log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, nil)))
	log.SetOutput(stderr)
	defer func() {
		slog.SetDefault(previousLogger)
		log.SetOutput(previousOutput)
	}()
	if len(args) == 0 || args[0] != "status" && args[0] != "resync" && args[0] != "drop-triggers" {
		fmt.Fprintln(stderr, "usage: server record-journal-capture status|resync|drop-triggers [--config FILE]")
		return 2
	}
	action := args[0]
	if _, err := appconfig.LoadFileFromArgs(args[1:]); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	configuration, err := appconfig.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report := map[string]any{"action": action}
	var status store.RecordJournalCaptureStatus
	if action == "status" {
		var inspection *store.DatabaseInspection
		if inspection, err = store.OpenDatabaseForInspection(ctx, configuration.Database); err == nil {
			defer inspection.Close()
			status, err = inspection.RecordJournalCaptureStatus(ctx)
		}
	} else {
		var maintenance *store.DatabaseMaintenance
		if maintenance, err = store.OpenDatabaseForMaintenance(ctx, configuration.Database); err == nil {
			defer maintenance.Close()
			if action == "resync" {
				var count int
				count, err = maintenance.ResyncRecordJournal(ctx)
				if err == nil {
					report["workspaces"] = count
				}
			} else {
				err = maintenance.DropRecordJournalTriggers(ctx)
			}
			if err == nil {
				status, err = maintenance.RecordJournalCaptureStatus(ctx)
			}
		}
	}
	if err == nil {
		report["status"] = status
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(report)
	if err != nil {
		fmt.Fprintf(stderr, "record-journal-capture %s: %v\n", action, err)
		return 2
	}
	return 0
}
