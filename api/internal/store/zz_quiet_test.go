package store

import (
	"io"
	"log"
	"log/slog"
)

func init() {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
}
