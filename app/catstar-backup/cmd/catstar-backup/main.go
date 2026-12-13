package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/MagicNeko-Project/catstar-backup/internal/clock"
	"github.com/MagicNeko-Project/catstar-backup/internal/config"
	"github.com/MagicNeko-Project/catstar-backup/internal/runner"
)

var (
	version   = "dev"
	gitCommit = ""
	buildDate = ""
)

func resolveVersionInfo() (resolvedVersion, resolvedCommit, resolvedDate string) {
	resolvedVersion, resolvedCommit, resolvedDate = version, gitCommit, buildDate
	if buildInformation, isAvailable := debug.ReadBuildInfo(); isAvailable {
		if resolvedVersion == "dev" && buildInformation.Main.Version != "" && buildInformation.Main.Version != "(devel)" {
			resolvedVersion = buildInformation.Main.Version
		}
		for _, setting := range buildInformation.Settings {
			switch setting.Key {
			case "vcs.revision":
				if resolvedCommit == "" {
					resolvedCommit = setting.Value
				}
			case "vcs.time":
				if resolvedDate == "" {
					resolvedDate = setting.Value
				}
			}
		}
	}

	if resolvedVersion == "" {
		resolvedVersion = "dev"
	}
	if resolvedCommit == "" {
		resolvedCommit = "none"
	}
	if resolvedDate == "" {
		resolvedDate = "unknown"
	}
	return resolvedVersion, resolvedCommit, resolvedDate
}

const defaultExecutionTimeout = 12 * time.Hour

func main() {
	os.Exit(run())
}

func run() int {
	configPath := flag.String("config", "catstar-backup.yaml", "Path to the YAML configuration file")
	showVersion := flag.Bool("version", false, "Display version information and exit")
	flag.Parse()

	if *showVersion {
		binaryName := filepath.Base(os.Args[0])
		resolvedVersion, resolvedCommit, resolvedDate := resolveVersionInfo()
		fmt.Printf("%s %s (commit: %s, built: %s)\n", binaryName, resolvedVersion, resolvedCommit, resolvedDate)
		return 0
	}

	loadedConfig, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
		return 1
	}

	appInstance, err := runner.NewApp(loadedConfig, os.Stdout, clock.NewRealClock(loadedConfig.App.Location))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize application: %v\n", err)
		return 1
	}

	signalContext, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	timeoutContext, cancelTimeout := context.WithTimeout(signalContext, defaultExecutionTimeout)
	defer cancelTimeout()

	return appInstance.Run(timeoutContext)
}
