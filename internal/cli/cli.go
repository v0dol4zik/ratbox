// Package cli exposes non-interactive ratbox commands using the TUI's store and lock.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/sub"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

const Usage = `Usage: ratbox [--debug] [--version]    (no command opens the TUI)
       ratbox <command> [flags] [argument]

  status                            Show saved settings and current CLI state
  nodes                             List configured nodes
  subs                              List subscriptions
  add-node <link|->                  Import a share link
  add-sub [--name NAME] <url|->       Import an HTTP(S) subscription
  update-sub <sub-id>                Refresh an existing subscription
  start [node-id]                    Run the loopback proxy in the foreground
  stop                              Request shutdown of a foreground CLI session
  test <node-id|--all>               Measure latency using a temporary core

All commands accept --json before positional arguments. Use "-" to read one
link or URL from stdin instead of passing credentials in the command line.
`

var errBusy = errors.New("another ratbox instance holds the lock")

// Lock keeps the TUI and CLI writes/core operations mutually exclusive.
func Lock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "ratbox.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, fmt.Errorf("acquire instance lock: %w", err)
	}
	return f, nil
}

func lockHeld(dir string) (bool, error) {
	f, err := os.Open(filepath.Join(dir, "ratbox.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

type output struct {
	w    io.Writer
	json bool
}

func (o output) write(data any, human func() error) error {
	if o.json {
		return json.NewEncoder(o.w).Encode(data)
	}
	return human()
}

func (o output) line(data any, format string, args ...any) error {
	return o.write(data, func() error { return o.printf(format, args...) })
}

func (o output) printf(format string, args ...any) error {
	_, err := fmt.Fprintf(o.w, format, args...)
	return err
}

func Run(ctx context.Context, args []string, in io.Reader, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "help" {
		_, err := io.WriteString(stdout, Usage)
		return err
	}
	cmd := args[0]
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	asJSON := flags.Bool("json", false, "emit JSON")
	var name string
	var all bool
	minArgs, maxArgs := 0, 0
	switch cmd {
	case "status", "nodes", "subs", "stop":
	case "start":
		maxArgs = 1
	case "add-node", "add-sub", "update-sub":
		minArgs, maxArgs = 1, 1
		if cmd == "add-sub" {
			flags.StringVar(&name, "name", "", "subscription name")
		}
	case "test":
		flags.BoolVar(&all, "all", false, "test all nodes in the active profile")
		minArgs, maxArgs = 1, 1
	default:
		return errors.New("unknown command; see ratbox help")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(stdout, Usage)
			return err
		}
		// Do not echo arguments that may be credentials.
		return fmt.Errorf("invalid %s flags; see ratbox help", cmd)
	}
	if all {
		minArgs, maxArgs = 0, 0
	}
	if flags.NArg() < minArgs || flags.NArg() > maxArgs {
		return fmt.Errorf("invalid %s arguments; see ratbox help", cmd)
	}
	arg := flags.Arg(0)
	if flags.NArg() != 0 && strings.TrimSpace(arg) == "" {
		return fmt.Errorf("empty %s argument; see ratbox help", cmd)
	}
	o := output{stdout, *asJSON}
	dir, _, err := store.DefaultDirs()
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "store.json")
	switch cmd {
	case "status":
		return status(ctx, dir, path, o)
	case "stop":
		return stop(ctx, dir, o)
	case "nodes", "subs":
		s, err := store.ReadSnapshot(path)
		if err != nil {
			return err
		}
		if cmd == "nodes" {
			rows := make([]nodeView, 0, len(s.Nodes))
			for _, n := range s.Nodes {
				rows = append(rows, showNode(n))
			}
			return o.write(rows, func() error {
				return printRows(o, rows, "No nodes.", nodeView.print)
			})
		}
		counts := make(map[string]int, len(s.Subs))
		for _, n := range s.Nodes {
			counts[n.SubID]++
		}
		rows := make([]subView, 0, len(s.Subs))
		for _, v := range s.Subs {
			rows = append(rows, showSub(v, counts[v.ID]))
		}
		return o.write(rows, func() error {
			return printRows(o, rows, "No subscriptions.", subView.print)
		})
	}

	if (cmd == "add-node" || cmd == "add-sub") && arg == "-" {
		arg, err = readInput(in)
		if err != nil {
			return err
		}
	}
	var manual *model.Node
	if cmd == "add-node" {
		manual, err = sub.ParseLink(arg)
		if err != nil {
			return errors.New("invalid or unsupported share link")
		}
	} else if cmd == "add-sub" && !validSubURL(arg) {
		return errors.New("expected an HTTP(S) subscription URL")
	}

	lock, err := Lock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	load := store.Load
	if cmd == "start" || cmd == "test" {
		load = store.ReadSnapshot
	}
	s, err := load(path)
	if err != nil {
		return err
	}
	switch cmd {
	case "add-node":
		if err := process.CheckNodes(ctx, s.CoreBinary, []*model.Node{manual}); err != nil {
			return err
		}
		s.AddManualNode(manual)
		if err := s.Save(); err != nil {
			return err
		}
		row := showNode(manual)
		return o.write(row, func() error { return row.print(o) })
	case "add-sub", "update-sub":
		return importSub(ctx, s, cmd == "update-sub", arg, name, o, sub.FetchSubContext)
	case "start":
		return start(ctx, s, dir, arg, o)
	case "test":
		return testNodes(ctx, s, dir, arg, all, o)
	}
	panic("unhandled ratbox command")
}

func readInput(in io.Reader) (string, error) {
	const maxInput = 64 << 10
	line, err := bufio.NewReader(io.LimitReader(in, maxInput+1)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("cannot read input")
	}
	if len(line) > maxInput {
		return "", errors.New("input is too long")
	}
	return strings.TrimSpace(line), nil
}

func validSubURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}

type subFetcher func(context.Context, string, time.Duration, string, string) (*sub.FetchResult, error)

func importSub(ctx context.Context, s *store.Store, update bool, arg, name string, o output, fetch subFetcher) error {
	raw, deviceID := arg, s.PendingDeviceID(arg)
	if !update && s.SubByURL(raw) != nil {
		return errors.New("subscription already exists; use update-sub")
	}
	var target *store.Subscription
	if update {
		target = s.Sub(arg)
		if target == nil {
			return errors.New("unknown subscription ID; see ratbox subs")
		}
		raw, deviceID = target.URL, target.DeviceID
	}
	res, err := fetch(ctx, raw, 15*time.Second, "", deviceID)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, sub.ErrDeviceIDRequired):
		return errors.New("subscription requires device registration; use the TUI to authorize it")
	case err != nil:
		return errors.New("subscription fetch or validation failed; saved nodes were not replaced")
	case res == nil || len(res.Nodes) == 0:
		return errors.New("subscription returned no nodes; saved nodes were not replaced")
	}
	if err := process.CheckNodes(ctx, s.CoreBinary, res.Nodes); err != nil {
		return err
	}
	undo := s.Checkpoint()
	if update {
		store.ReplaceSubNodes(s, target, res.Nodes)
	} else {
		if name == "" {
			name = res.Filename
		}
		target = s.AddSubscription(name, raw, res.Nodes)
	}
	if info := res.Info; info != nil {
		s.UpdateSubMeta(target.ID, info.Upload, info.Download, info.Total, info.Expire, time.Now().Unix())
	} else {
		target.LastUpdateUnix = time.Now().Unix()
	}
	if err := s.Save(); err != nil {
		undo()
		return err
	}
	row := struct {
		subView
		Skipped int `json:"skipped"`
	}{showSub(target, len(res.Nodes)), res.Skipped}
	return o.line(row, "%s  %s  %d nodes (%d skipped)\n", row.ID, row.Name, row.Nodes, row.Skipped)
}

type nodeView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	SubID    string `json:"subscription_id,omitempty"`
}

func showNode(n *model.Node) nodeView {
	return nodeView{textutil.Safe(n.ID), textutil.Safe(n.Tag), textutil.Safe(n.Protocol), textutil.Safe(n.SubID)}
}

func (n nodeView) print(o output) error {
	return o.printf("%s  %s  %s\n", n.ID, n.Protocol, n.Name)
}

type subView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Nodes       int    `json:"nodes"`
	LastUpdated int64  `json:"last_update_unix,omitempty"`
	Expires     int64  `json:"expires_unix,omitempty"`
	Quota       int64  `json:"quota_bytes,omitempty"`
}

func showSub(s *store.Subscription, n int) subView {
	return subView{textutil.Safe(s.ID), textutil.Safe(s.Name), n, s.LastUpdateUnix, s.ExpireUnix, s.TrafficTotal}
}

func (s subView) print(o output) error {
	return o.printf("%s  %s  %d nodes\n", s.ID, s.Name, s.Nodes)
}

func printRows[T any](o output, rows []T, empty string, print func(T, output) error) error {
	if len(rows) == 0 {
		return o.printf("%s\n", empty)
	}
	for _, row := range rows {
		if err := print(row, o); err != nil {
			return err
		}
	}
	return nil
}
