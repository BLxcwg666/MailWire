package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"mailwire/internal/app"
	"mailwire/internal/config"
	"mailwire/internal/log"
)

func main() {
	configPath := flag.String("config", "config.yml", "Path to the config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}

	logger, err := log.New(cfg.Log.Level)
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	defer logger.Sync() //nolint:errcheck

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	application, err := app.New(cfg, logger)
	if err != nil {
		logger.Fatal("failed to initialize app", log.Error(err))
	}
	defer application.Close()

	logger.Info("mailwire starting", log.StartField(), log.String("config", *configPath))

	if err := application.Run(ctx); err != nil && err != context.Canceled {
		logger.Fatal("mailwire stopped with error", log.Error(err))
	}

	logger.Info("mailwire stopped", log.SuccessField())
}
