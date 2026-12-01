package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	appconfig "flow/api/internal/config"
	"flow/api/internal/store"
)

func runDocumentsCommand(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return documentsCommand(ctx, args, os.Stdout, os.Stderr)
}

func documentsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" && args[0] != "unpack" && args[0] != "confirm-rollout" {
		fmt.Fprintln(stderr, "usage: flow-api documents check|unpack|confirm-rollout [--config FILE]")
		return 2
	}
	if _, err := appconfig.LoadFileFromArgs(args[1:]); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	configuration, err := appconfig.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if args[0] == "confirm-rollout" {
		if err := store.ConfirmDocumentCheckpointRollout(ctx, configuration.Database); err != nil {
			fmt.Fprintf(stderr, "document checkpoint rollout: %v\n", err)
			return 2
		}
		fmt.Fprintln(stdout, "document checkpoint writer rollout confirmed")
		return 0
	}
	check := args[0] == "check"
	var progress func(store.DocumentUnpackReport)
	if !check {
		progress = func(report store.DocumentUnpackReport) {
			fmt.Fprintf(stderr, "document unpack: %d records converted\n", report.ConvertedRecords)
		}
	}
	report, err := store.UnpackDocuments(ctx, configuration.Database, check, progress)
	if encodeErr := json.NewEncoder(stdout).Encode(report); encodeErr != nil {
		fmt.Fprintln(stderr, encodeErr)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "document unpack: %v. Committed records are kept. Run the command again to resume.\n", err)
		return 2
	}
	if report.PendingCheckpoints {
		fmt.Fprintln(stderr, "document checkpoints are still pending. Drain them with the current release before running `flow-api documents unpack`")
	}
	if check && report.PackedRecords != 0 {
		fmt.Fprintln(stderr, "database contains packed document records. Before downgrading, stop Flow and run `flow-api documents unpack`")
	}
	if report.PendingCheckpoints || check && report.PackedRecords != 0 {
		return 1
	}
	return 0
}
