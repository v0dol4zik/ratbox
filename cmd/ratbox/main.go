// ratbox — a CLI/TUI proxy client for the sing-box core.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/v0dol4zik/ratbox/internal/cli"
	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/sub"
	"github.com/v0dol4zik/ratbox/internal/tui"
)

var version = "dev"

func main() {
	debug := flag.Bool("debug", false, "write a ratbox-debug.log file")
	showVersion := flag.Bool("version", false, "print version")
	flag.Usage = func() {
		fmt.Fprint(flag.CommandLine.Output(), cli.Usage)
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Println("ratbox", version)
		return
	}

	sub.AppVersion = version // subscription User-Agent matches the real build

	if flag.NArg() != 0 {
		args := flag.Args()
		ctx := context.Background()
		// Only commands supervising children need to intercept signals.
		// Keep Ctrl+C working normally when an import is waiting on stdin.
		if args[0] == "start" || args[0] == "test" {
			var cancel context.CancelFunc
			ctx, cancel = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
			defer cancel()
		}
		if err := cli.Run(ctx, args, os.Stdin, os.Stdout); err != nil {
			fatal(err)
		}
		return
	}

	storePath, err := store.DefaultPath()
	if err != nil {
		fatal(err)
	}
	dataDir := filepath.Dir(storePath)
	lk, err := cli.Lock(dataDir)
	if err != nil {
		fatal(err)
	}
	defer lk.Close()

	st, err := store.Load(storePath)
	if err != nil {
		fatal(fmt.Errorf("load store: %w", err))
	}

	mgr := process.NewManager(process.Config{
		Binary:    st.CoreBinary,
		MixedPort: st.MixedPort,
		DataDir:   filepath.Join(dataDir, "core"),
	})

	if *debug {
		if f, err := tea.LogToFile("ratbox-debug.log", "ratbox"); err == nil {
			defer func() { _ = f.Close() }()
		}
	}

	progOpts := []tea.ProgramOption{tea.WithAltScreen()}
	// headless e2e harness: feed keystrokes through a fifo (the pty is only
	// used for rendering in that mode, bubbletea there otherwise swallows input)
	if pipes := os.Getenv("RATBOX_TEST_INPUT"); pipes != "" {
		if f, err := os.OpenFile(pipes, os.O_RDWR, 0); err == nil {
			progOpts = append(progOpts, tea.WithInput(f))
		}
	}

	app := tui.New(st, mgr)
	p := tea.NewProgram(app, progOpts...)
	_, runErr := p.Run()
	stopErr := app.Shutdown()
	if err := runErr; err != nil {
		fatal(fmt.Errorf("tui: %w", err))
	}
	if err := stopErr; err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ratbox:", err)
	os.Exit(1)
}
