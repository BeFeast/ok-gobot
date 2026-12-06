package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	// Suppress OSC 11 background-color query by setting TERM=dumb before any
	// charmbracelet package init runs. envfix must NOT import lipgloss/bubbletea
	// so Go guarantees its init() runs first. The original TERM is restored
	// in tui.Run() before bubbletea starts.
	_ "ok-gobot/internal/tui/envfix"

	"github.com/spf13/cobra"

	"ok-gobot/internal/app"
	"ok-gobot/internal/cli"
	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	// Resolve the command with Cobra before loading configuration or storage.
	// A config-free lookup also handles invocations with flags before doctor.
	// The Find error is ignored on purpose: Find still returns the root, and
	// it fails for `help` and `completion`, which Cobra only adds during
	// Execute, and for unknown commands, which Execute reports with
	// suggestions. Both belong on the normal bootstrap path below.
	requested, _, _ := cli.NewRootCommand(&config.Config{}, nil).Find(args)
	var cmd *cobra.Command
	// Doctor checks the primary config and opens storage as part of its own
	// diagnostics. The usual bootstrap can fall back or migrate the database.
	if requested.Name() == "doctor" {
		cfg, err := config.Load()
		if err != nil {
			// Decoder errors can include values from the configuration file.
			return fmt.Errorf("config file: could not load configuration: %s", cli.SafeConfigError(err))
		}
		cmd = cli.NewRootCommand(cfg, nil)
	} else {
		cfg, _, err := config.LoadWithLastGoodFallback()
		if err != nil {
			return fmt.Errorf("failed to load config: %w", err)
		}
		store, err := storage.New(cfg.StoragePath)
		if err != nil {
			return fmt.Errorf("failed to initialize storage: %w", err)
		}
		defer store.Close()
		cmd = cli.NewRootCommand(cfg, app.New(cfg, store))
	}

	// Create context with cancellation for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle interrupt signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	go func() {
		select {
		case <-sigChan:
			fmt.Println("\nReceived shutdown signal, stopping gracefully...")
			cancel()
		case <-ctx.Done():
		}
	}()

	cmd.SetArgs(args)

	return cmd.ExecuteContext(ctx)
}
