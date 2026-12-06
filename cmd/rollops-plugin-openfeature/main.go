// Command rollops-plugin-openfeature serves the Rollops v1 reviewed flag
// protocol and exposes committed flags through flagd's HTTP sync protocol.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	openfeature "github.com/klarlabs-studio/rollops-plugin-openfeature"
	"go.klarlabs.de/rollops/pkg/plugin"
)

const databaseEnv = "OPENFEATURE_FLAGD_DB"

// version is overwritten at build time via -ldflags.
var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Getenv(databaseEnv)); err != nil {
		fmt.Fprintln(os.Stderr, "rollops-plugin-openfeature:", err)
		os.Exit(1)
	}
}

func run(args []string, path string) error {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Println(version)
		return nil
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("set %s to an absolute database path", databaseEnv)
	}
	path = filepath.Clean(path)
	ctx := context.Background()
	if len(args) == 0 {
		store, err := openfeature.OpenExisting(ctx, path, false)
		if err != nil {
			return err
		}
		defer func() { _ = store.Close() }()
		return plugin.ServeReviewedFlagProvider("klarlabs/openfeature", version, store, plugin.Safety{
			FilePaths: []string{path, path + "-wal", path + "-shm"},
			EnvVars:   []string{databaseEnv},
			RiskClass: plugin.RiskActive,
		})
	}
	switch args[0] {
	case "seed":
		return seed(ctx, path, args[1:])
	case "serve":
		return serveSync(ctx, path, args[1:])
	default:
		return fmt.Errorf("unknown command %q (expected seed, serve, or version)", args[0])
	}
}

func seed(ctx context.Context, path string, args []string) error {
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	environment := flags.String("environment", "", "flag environment")
	key := flags.String("flag", "", "flag key")
	percentage := flags.Int("percentage", -1, "percentage of subjects enabled")
	disabled := flags.Bool("disabled", false, "disable flag evaluation")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *environment == "" || *key == "" || *percentage < 0 || *percentage > 100 {
		return errors.New("seed requires --environment, --flag, and --percentage (0–100)")
	}
	store, err := openfeature.Open(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	return store.Seed(ctx, plugin.FlagRef{Flag: *key, Environment: *environment},
		plugin.FlagValue{Percentage: *percentage, Disabled: *disabled})
}

func serveSync(ctx context.Context, path string, args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8085", "HTTP address for flagd sync")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *listen == "" {
		return errors.New("serve accepts only --listen with a nonempty address")
	}
	store, err := openfeature.OpenExisting(ctx, path, true)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	server := &http.Server{
		Addr:              *listen,
		Handler:           store.SyncHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}
