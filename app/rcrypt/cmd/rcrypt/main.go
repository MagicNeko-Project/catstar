package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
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

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	verString := fmt.Sprintf("%s (commit: %s, built: %s)", version, gitCommit, buildDate)
	app := cli.NewDefaultApp(verString)
	os.Exit(app.Run(ctx, os.Args[1:]))
}
