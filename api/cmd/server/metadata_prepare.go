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
	"strings"
	"syscall"

	appconfig "flow/api/internal/config"
	"flow/api/internal/store"
)

// runMetadataPrepareCommand repairs record journal coverage and completes the
// metadata catalog. It prints a JSON report and exits 0 when ready, 1 when
// coverage is incomplete and 2 on an error. Interrupted repairs can resume.
func runMetadataPrepareCommand(args []string) int {
	return metadataPrepare(args, os.Stdout, os.Stderr)
}

func metadataPrepare(args []string, stdout, stderr io.Writer) int {
	// Progress goes to stderr; stdout carries only the JSON report.
	previousLogger, previousOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, nil)))
	log.SetOutput(stderr)
	defer func() {
		slog.SetDefault(previousLogger)
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	}()
	if _, err := appconfig.LoadFileFromArgs(args); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	configuration, err := appconfig.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if configuration.Database.RecordJournalMode() == "off" {
		fmt.Fprintln(stderr, "metadata-prepare: set FLOW_RECORD_JOURNAL=on (as on the replicas) first; the repair and the catalog need the record journal")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	repository, err := store.OpenDatabaseForMaintenance(ctx, configuration.Database)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	defer repository.Close()
	report, err := repository.PrepareMetadata(ctx)
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(report)
	if err != nil {
		fmt.Fprintf(stderr, "metadata-prepare: %v (progress is kept; run it again to continue)\n", err)
		return 2
	}
	if !report.Ready {
		fmt.Fprintf(stderr, "metadata-prepare: %d workspaces still need the journal repair and %d collections the catalog; see the report\n", report.UncoveredWorkspaces, report.IncompleteCollections)
		for _, gap := range report.Uncovered {
			scopes := make([]string, 0, len(gap.Pending))
			for _, scope := range gap.Pending {
				scopes = append(scopes, fmt.Sprintf("%s from %s: %d keys", scope.Field, scope.Source, scope.Keys))
			}
			fmt.Fprintf(stderr, "metadata-prepare: workspace key %q (workspace exists: %t, activation walk unfinished: %t): %s\n", gap.Workspace, gap.WorkspaceExists, gap.ActivationWalk, strings.Join(scopes, "; "))
		}
		return 1
	}
	return 0
}
