package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"

	"github.com/MagicNeko-Project/rcrypt/internal/cli"
)

var (
	version   = "dev"
	gitCommit = ""
	buildDate = ""
)

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		if version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			version = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				if gitCommit == "" {
					gitCommit = setting.Value
				}
			case "vcs.time":
				if buildDate == "" {
					buildDate = setting.Value
				}
			}
		}
	}
	if version == "" {
		version = "dev"
	}
	if gitCommit == "" {
		gitCommit = "none"
	}
	if buildDate == "" {
		buildDate = "unknown"
	}
}

// signalContext returns a context canceled on the first matching OS signal.
// Default OS signal disposition is restored synchronously before ctx is canceled,
// guaranteeing that a second signal terminates immediately.
func signalContext(parent context.Context, signals ...os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, signals...)
	done := make(chan struct{})
	go func() {
		defer signal.Stop(sigCh)
		select {
		case <-sigCh:
			signal.Stop(sigCh)
			cancel()
		case <-parent.Done():
			cancel()
		case <-done:
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			signal.Stop(sigCh)
			close(done)
			cancel()
		})
	}
}

func run() int {
	ctx, stop := signalContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	verString := fmt.Sprintf("%s (commit: %s, built: %s)", version, gitCommit, buildDate)
	app := cli.NewDefaultApp(verString)
	return app.Run(ctx, os.Args[1:])
}

func main() {
	os.Exit(run())
}
