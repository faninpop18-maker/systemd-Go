package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("[SYSTEMD] Необработанная паника", "panic", r)
			os.Exit(1)
		}
	}()

	loadEnvFiles()
	setupLogging(envOr("LOG_FILE", "logs/bot.log"))

	cfg, err := buildConfig()
	if err != nil {
		slog.Error("[SYSTEMD] Ошибка конфигурации", "err", err)
		os.Exit(1)
	}

	bot := NewBot(cfg)
	bot.Register("ai", newAIModule)
	bot.Register("ban", newBanModule)
	bot.Register("moderation", newModerationModule)
	bot.Register("rss", newRSSModule)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := bot.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("[SYSTEMD] Бот остановлен с ошибкой", "err", err)
		stop()
		os.Exit(1)
	}
	slog.Info("[SYSTEMD] Работа бота остановлена.")
}
