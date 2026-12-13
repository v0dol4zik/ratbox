# ratbox — a simple proxy client

[![AI Slop Inside](https://sladge.net/badge.svg)](https://sladge.net)

```text
               __  __
   _________ _/ /_/ /_  ____  _  __
  / ___/ __ `/ __/ __ \/ __ \| |/_/  (\_/)
 / /  / /_/ / /_/ /_/ / /_/ />  <   ( o.o )
/_/   \__,_/\__/_.___/\____/_/|_|    > ^ <
```

## Overview

A lightweight, simple proxy client for **Linux**, written in **Go** and powered
by **sing-box**.

## Features

- **Import** subscriptions and individual server links.
- **Manage subscription profiles:** select, rename, clear, and update them.
- **Check server availability** with color-coded results.
- **Select the fastest server.**
- **Local HTTP/SOCKS proxy** and **TUN mode**.

## Goal

Built for performance and control directly from the terminal, without a complex
GUI. **sing-box is installed separately.**

## Getting started

Requirements: Linux, Go 1.27+, and a `sing-box` core binary in `PATH`.
TUN mode additionally needs `sudo`, `nft` (nftables), `resolvectl`
(systemd-resolved) and iproute2.

Build and install:

```sh
git clone https://github.com/v0dol4zik/ratbox
cd ratbox
make build
install -Dm755 bin/ratbox ~/.local/bin/ratbox
```

Put the core in `PATH` and allow it to create TUN devices:

```sh
install -Dm755 sing-box ~/.local/bin/sing-box
sudo setcap 'cap_net_admin,cap_net_raw=ep' ~/.local/bin/sing-box
```

The TUI can also grant this through a masked sudo prompt. Ratbox never saves
the password. After authorization, it refreshes sudo's own cache without
prompting while the app is open with TUN enabled, including across core
restarts. If sudo does not allow caching or the authorization expires or is
revoked, the next TUN start may ask again.

Run `ratbox` (`~/.local/bin` must be in `PATH`):

1. `2` → `a` — add a subscription url or a share link, Enter
2. `1` → `a` — test the current profile (`t` — the node under the cursor)
3. Enter — connect through that node; `s` — start/stop the core
4. `m` — TUN (system-wide) mode, `y` — auto (fastest node)

Use `?` for keyboard help, `j`/`k` to scroll and `g`/`G` to jump to either end.
Enter on a node overrides Auto for this run. On the Subs tab, Enter pins or
unpins a profile. Manual nodes belong to every profile.

Each latency check asks sing-box to make one HTTPS request through the node.
Up to ten probes run at once, each with a three-second timeout. A failed
probe means that this request failed. The result depends on the test site too.

The TUI checks for subscriptions older than 24 hours at startup and once an
hour while open. Use `u` in Subs to refresh manually. Changes to names alone
keep the current tunnel running. If the core is installed, ratbox runs
`sing-box check` on imported nodes before saving. Hysteria2 certificate
fingerprints (`pinSHA256`) require a different pin format from sing-box and
are rejected during import.

## CLI mode

Running `ratbox` without a command still opens the TUI. The CLI uses the same
store and node IDs:

```sh
ratbox status --json
ratbox nodes
ratbox subs
ratbox add-node -                         # read a share link from stdin
ratbox add-sub --name Example -           # read a subscription URL from stdin
ratbox update-sub <subscription-id>
ratbox test --json --all
ratbox test <node-id>
ratbox start <node-id>                    # leave this process running
ratbox stop                               # request shutdown from another shell
```

Use `ratbox help` for syntax. Put `--json` before positional arguments; errors
go to stderr. Use stdin for credentials so they are not passed in process
arguments. Subscription refresh uses a previously registered device ID, if
present; use the TUI if a provider requires a new registration.

`start` runs a foreground HTTP/SOCKS proxy on the saved loopback port. It uses
the current profile (including manual nodes); an explicit node overrides auto
selection for this run only. Without an ID, it uses the saved auto mode or the
saved node, falling back to the first node in the profile. The CLI never enables
TUN, changes host routing, or invokes sudo. Ctrl+C or `ratbox stop` ends the
session; `stop` does not control the TUI.

Read commands work while another ratbox instance is open. `status` reports
`busy` for a held lock with no ready CLI session; it cannot tell whether the
TUI is connected. `orphaned` means a matching sing-box command was found
without a supervisor lock. The next start using the same core directory
attempts cleanup. Close the TUI or stop the CLI session before imports or latency
tests. `test` starts a separate temporary core for the active profile, reports
all requested nodes in list order, and exits nonzero if any probe fails.

## References

Projects and documentation studied while writing ratbox. ratbox is an
independent MIT implementation and shares no code with the GPL projects
below; sing-box runs as a separate external program that ratbox configures
and supervises.

- **sing-box** (GPL-3.0) — the core itself: configuration schema, TUN inbound,
  DNS. https://sing-box.sagernet.org · https://github.com/SagerNet/sing-box
- **sing-tun** (MIT) — Linux TUN stacks, `auto_redirect` and nftables table
  semantics. https://github.com/sagernet/sing-tun
- **Throne** (GPL-3.0) — reference for the Linux TUN/DNS layout, subscription
  headers and auto-connect UX. https://github.com/throneproj/Throne
- **FlClash** (GPL-3.0) — reference for subscription conventions
  (User-Agent, `subscription-userinfo`, `content-disposition`).
  https://github.com/chen08209/FlClash
- Libraries: [Bubble Tea](https://github.com/charmbracelet/bubbletea) and
  [Lipgloss](https://github.com/charmbracelet/lipgloss) (MIT),
  [gopkg.in/yaml.v3](https://github.com/go-yaml/yaml) (Apache-2.0).

TUN research notes with sources: [docs/TUN_RESEARCH.md](docs/TUN_RESEARCH.md).

## License

[MIT License](LICENSE).
