package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/natefinch/lumberjack.v2"
)

// setupLogging пишет и в консоль, и в файл с ротацией (5 МБ, 3 архива) — как у Python-версии.
func setupLogging(path string) *slog.Logger {
	var w io.Writer = os.Stdout
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "не удалось создать папку логов, пишу только в консоль:", err)
	} else {
		w = io.MultiWriter(os.Stdout, &lumberjack.Logger{Filename: path, MaxSize: 5, MaxBackups: 3})
	}

	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)
	return logger
}
