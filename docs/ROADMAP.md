# ratbox roadmap

Working plan, kept in sync with reality. Everything done gets crossed out
here in the same commit.

## Unreleased

### Terminal palette

- [x] Use the terminal's ANSI colors for headings, metadata, status, latency,
      logs and input borders. The active tab and cursor row reverse the cyan
      accent against the terminal's own background.
- [x] Check light and dark rendering with ANSI, ANSI256, TrueColor and plain
      output. Verify the built client in a pseudoterminal with synthetic nodes.

### Audit follow-up

- [x] Apply port, core binary and profile changes on the next launch. Cancel
      superseded starts and probes. Check readiness against child exit, drain
      bounded log lines and remove generated configs after the child exits.
- [x] Use the active profile for manual selection and latency tests. Limit the
      initial sweep to ten commands and refill as results arrive. Clear stale
      selector state and keep paused logs anchored as the buffer rotates.
- [x] Save device registration before retry. Cancel stale subscription requests
      on clear or delete. Validate imported nodes with the available core,
      match duplicate outbounds by name first and retain latency by node ID.
      Renames and identical refreshes keep the running session.
- [x] Restore in-memory collections on write failure. For a failed import
      restart, restore the previous collection and try starting it once if
      no later save or core operation superseded that import.
- [x] Correct link decoding, port validation, TUIC SNI and Clash transports.
      Reject unconvertible Hysteria2 certificate pins. Hide link input and
      keep reflected HTTP errors and provider details out of diagnostics.
- [x] Run `python3 e2e/terminal.py` after `make build` for a temporary-store
      terminal smoke test covering short help, navigation, input and quit.


Verification used sing-box 1.14.4, temporary data and synthetic endpoints.
The full Go race suite passed, including all seven TUN namespace scenarios.
The terminal smoke test, vet, build, Staticcheck and deadcode also passed.
Host TUN, real sudo and live subscription requests were skipped.

Additional regressions cover duplicate labels with reserved suffixes and
cancellation of a running bootstrap HTTP request on manual selection.

### Faster latency checks

- [x] TUI and CLI request one HTTPS delay test per node with a three-second
        timeout. Manual TUI checks and fastest-node bootstrap share ten slots.
        CLI checks fill free slots as probes finish and preserve list order.
- [x] Regression tests cover the HTTPS target, timeout, request count,
        concurrency and streamed TUI progress. With 50 simulated nodes and
        a fixed 100 ms local API delay, a TUI sweep took 1.03 s at five
        concurrent probes and 0.52 s at ten. Live nodes were not tested.

### Live latency results

- [x] show each probe result as it arrives, alongside footer progress. Nodes
        still waiting show a pending marker instead of their old latency; a
        cancelled sweep restores the previous completed results
- [x] TUI regressions cover live results, pending rows, duplicate responses,
        cancellation and results streamed from the temporary core

### Non-interactive CLI

- [x] status and inventory, share-link and subscription imports, subscription
        refresh, and scoped latency tests use the existing store and core;
        commands support JSON output and credential input over stdin
- [x] foreground start/stop runs only the local mixed proxy, with no TUN or
        sudo. A private local socket controls CLI sessions; the shared lock
        prevents conflicting writes and core launches alongside the TUI
- [x] full race suite, vet and build pass. An isolated real-core smoke check
        covered import and refresh, a failed refresh preserving saved nodes,
        start/status/stop, port cleanup and a failed latency probe. The
        installed client and live host TUN were not touched

### TUN authorization across core restarts

- [x] after masked authorization, ratbox refreshes sudo's existing timestamp
        non-interactively while TUN is enabled in the open app. Turning off TUN,
        quitting, or a failed refresh stops renewal; ratbox never retains the
        password or changes sudo policy
- [x] tests use a mock sudo to cover refresh, cancellation and authorization
        loss; live sudo was not used

### Strict, compatible imports

- [x] VMess preserves `ps` and validates full integer ports; unknown TLS
        security is rejected, TUIC `disable_sni` no longer disables certificate
        verification, and required credentials are checked before core launch
- [x] Hysteria2 `pinSHA256` maps to sing-box certificate public-key pinning;
        Clash Trojan honors `skip-cert-verify`, and Clash Hysteria2 pins are
        preserved in both common key spellings
- [x] import reports distinguish unsupported entries from malformed supported
        ones. Unsupported nodes are reported as skipped; a partial invalid
        refresh is rejected before it can replace last-good nodes
- [x] regressions cover invalid ports, VMess names, TLS verification, pins,
        partial refreshes and unsupported counts; parser race tests and real
        sing-box 1.14.4 config checks pass

### Private, bounded subscription fetches

- [x] all User-Agent fallbacks share one overall deadline and one cloned
        transport; idle connections close, direct fetches ignore proxy env,
        oversized responses fail instead of importing truncated data, and
        escaped Basic Auth credentials are decoded correctly
- [x] X-HWID is scoped per subscription with operation-scoped retries and a
        legacy migration that does not rotate existing ids. Stale fetch
        responses are ignored and automatic refresh survives HWID retry
- [x] subscription URLs are shown as `host/…`; errors remove reflected
        path/query/userinfo secrets, and imported names, legacy stores,
        statuses and logs are stripped of terminal control sequences
- [x] regressions cover overall timeout, oversized bodies, escaped auth,
        path-token redaction, ANSI/OSC input, stale fetches and independent
        device-id binding for new and existing subscriptions

### Isolated core operations

- [x] start/stop/restart transactions are serialized and carry operation ids;
        stale starts cannot run after quit, selector changes have their own
        sequence, and fastest-node bootstrap yields to manual selection
- [x] core failures reconcile the header/client with the locked manager state;
        node snapshots are deep copies, probes use the active profile and old
        sweeps are invalidated on session or node-set changes
- [x] Clash readiness uses one overall deadline, logs belong to one launch,
        instance-lock errors are fatal, TUI errors stop the core, custom core
        paths are honored by the caps flow, and masked cancellation clears
        input. Settings no longer ignore save failures
- [x] regressions cover stale core/select messages, immutable snapshots,
        password cancellation, early sudo errors and a hanging Clash API;
        the full race suite passes. Live-host TUN and real sudo were not enabled

### Stable refresh and cursor state

- [x] manual and legacy nodes receive unique ids; refreshes reuse ids by
        outbound identity, preserve the active selection and clear stale
        profile ids without dropping nodes
- [x] node/subscription cursors are clamped after every update, removed-node
        latency is pruned, and updates outside the active profile do not
        request a core restart. Repro regressions cover the former cursor
        panic, empty manual ids, duplicate legacy ids and renamed active nodes

### Unique outbound tags

- [x] subscription imports and refreshes assign tags unique within the batch
        and across other nodes; manual imports and old stores also avoid the
        reserved `ratbox`, `auto` and `direct` outbound tags
- [x] old duplicate, empty and reserved node tags are repaired on load without
        changing the active node id; refreshing a subscription does not treat
        the nodes being replaced as collisions
- [x] regressions cover Unicode duplicates, reserved tags and refresh naming;
        the full race suite, `go vet`, `go build` and `git diff --check` pass.
        Live-host TUN and real-sudo tests were not enabled

### Adaptive TUI polish

- [x] two-line responsive header, accented active tab, muted node metadata,
        right-aligned latency and scroll context; endpoint is hidden below 90
        columns and secondary chrome is compact below 65
- [x] concise per-tab footer plus a full keyboard-help screen on `?`;
        subscription traffic bars, level-only log coloring with following /
        paused state, and one bordered input panel for links, names, settings
        and masked sudo entry
- [x] render regressions cover header/tab styling, scroll cursor visibility,
        usage bars, logs, help and masked/long Unicode inputs; every tab is
        checked at 60/80/120 columns. Full race suite, `go vet`, `go build`
        and `git diff --check` pass; live-host TUN and real sudo remain opt-in

### Quiet, isolated ping sweeps

- [x] replace the per-row braille spinner with a static pending marker; the
        footer shows live `done/total` progress without a success checkmark,
        and results stay hidden until the whole sweep finishes. The blue
        full-width cursor bar remains visible in the pending state
- [x] restore all-node probe dispatch with a running core and keep the
        throwaway no-TUN core path for stopped-core tests. Both paths report
        progress as probes finish. Repeated `t`/`a`/`T` keys cannot overlap an
        active sweep; stale or duplicate results are ignored, and a cancelled
        sweep leaves the previous complete results intact
- [x] regression tests cover running/stopped dispatch, partial-result hiding,
        streamed progress, cursor rendering, repeated keys, stale and duplicate
        messages, cancellation and temporary-core failure. Verified with the
        full race suite, `go vet`, `go build`, and all seven private-namespace
        TUN cases using sing-box 1.14.4; live-host TUN and real-sudo tests
        were not enabled

## v0.6.0 "Honesty + navigation"

- [x] **F0 tabs with arrows, no more `:`
        (←/→ switch nodes/subs/logs/config from anywhere; the vim-style
        command mode is removed entirely: settings live on the tab)
- [x] **P1.9** drop xray everywhere (decision: sing-box only, xray is
        outdated); resolveBinary no longer falls back to xray
- [x] **P1.1** Manager.UpdateConfig — mixed_port/core_binary changes
        actually apply to a running core instead of lying
- [x] **P1.5** reset traffic counters on core stop/restart (negative rates)
- [x] **P1.6** renderLogs coloring was dead code (local copy); fix + paint
        FATAL/ERROR red
- [x] **P1.7** padRight byte-slice/panic on very narrow terminals
- [x] **P1.8** sudo password: zeroize the append() copy; document that the
        inputBuf string cannot be wiped in Go
- [x] **P1.2/P1.3/P1.4** move all model mutations from Cmd goroutines into
        Update (data races); refuse subscriptions that yield 0 nodes;
        surface restart errors; ensureSelection() whenever the active node
        disappears (update/remove/delete) — no silent dead-node default
        under tun; e2e runs under -race

## v0.6.1 "Tests without a running core"

- [x] pressing t/a with the core stopped spins up a throwaway no-tun
        sing-box on random free ports, probes, and kills it — testing no
        longer requires the main core (tempActive guard, core-test data
        dir, orphan cleanup by config path)

## v0.6.2 "Start reliability + subscription profiles"

- [x] second 's' while a start is in flight no longer kills the just
        started core (starting flag + 3s grace period with an explicit
        "core just started — press s again to stop" status)
- [x] single-instance flock (ratbox.lock): a second ratbox refuses to
        start instead of murdering the first one's core
- [x] pinned list scrolling (top-anchored, one line at a time) — no more
        one-line drift when browsing nodes
- [x] subscription-as-profile: Enter on a subscription pins the tunnel to
        its nodes (header shows the profile, enter again to unpin)

## v0.6.20 "Always-visible cursor, honest markers, animated pings"

- [x] the cursor row is now a blue full-width bar on every screen: while
        scrolling a long list looking for a node, the cursor position is
        never lost (the previous bold-yellow-only text was easy to miss)
- [x] the connected node keeps its gray bar + ● only while the core runs;
        after a stop the remembered node downgrades to a quiet hollow ○
        marker — no more gray row masquerading as a stuck cursor after the
        VPN is off; on the cursor row the blue bar wins but the ●/○ marker
        still tells the connected/remembered node apart
- [x] while a sweep pings, the latency column animates (braille spinner) and
        stale or partial green/red marks stay hidden — verdicts appear only
        when the whole sweep finishes (single-node `t` behaves the same);
        the status line carries the same spinner so long sweeps do not look
        frozen; the ticker self-stops when no work is in flight and is
        disarmed on temp-core failure too

## v0.6.19 "Find the active node at a glance"

- [x] the active node row now renders as a full-width highlighted bar (dark
        background + ● marker, bold colored name): while pinging all nodes
        and scanning for the lowest latency the connected server is visible
        immediately instead of being marked by a lone "*"
- [x] the cursor keeps the bold yellow style; when it sits on the active row
        the name turns yellow on the same bar (styles compose, no flicker)
- [x] latency colors stay meaningful on the bar (untested switches to a
        lighter dim); inactive rows keep the previous compact layout

## v0.6.18 "As simple as Throne, as compatible as FlClash"

Principles were studied from the referenced projects' code, then implemented
in ratbox's own way (no GPL code copied).

From FlClash (lib/models/profile.dart, lib/common/request.dart):

- [x] subscription downloads lead with a plain browser User-Agent (the
        FlClash approach: panels rarely gate browsers, default formats are
        served), client identities follow as fallback
- [x] credentials in the url userinfo (user:pass@host) become an
        Authorization header; the request url keeps no userinfo
- [x] subscription-userinfo header parsed: upload/download/total/expire
        stored per subscription and shown in the subs tab (traffic with
        warn/error near the limit, expiry date, "3d left", "expired", "upd 2h")
- [x] content-disposition filename becomes the default subscription name
- [x] subscriptions auto-refresh when older than a day (the FlClash/Throne
        default interval) — silently, through the direct service channel;
        a refresh that does not change the node set does not restart the core

From Throne (mainwindow_events.cpp, HTTPRequestHelper.cpp, GroupUpdater.cpp):

- [x] fresh installs auto-start the core on launch (existing stores keep
        their setting); the launch flow batches auto-refresh and start
- [ ] Throne-style hotkey coverage and per-subscription manual device-id
        override (sub_custom_hwid_params analog) are not implemented yet

## v0.6.17 "Device-ID (HWID) subscriptions"

- [x] the user's hunch was right: an HWID-gating provider answered http 400 with
        "Для подписки нужен ID устройства. Включите X-HWID в настройках
        клиента." Two providers observed demanding X-HWID. With an arbitrary
        device id the first request claims a device slot (limit 1 observed),
        other ids then get 403 "Достигнут лимит устройств"
- [x] design: a random-but-stable device id persisted in the store, sent as
        X-HWID only after the service demands it (privacy: hardware data is
        never used); the demand is detected from the response text and the
        fetch is retried once with the generated id
- [x] short plain-text refusals ("Достигнут лимит устройств (1)…") are now
        surfaced to the user instead of a bare http code
- [x] json-shaped clash configs ("proxies": [...]) parse; sing-box-config
        responses skip outbounds with xray-only transports (xhttp) instead of
        poisoning the whole config; Karing added to the identity list
- [x] live-verified against the provider: 3 usable vless reality/tcp
        nodes import end-to-end; the rest of their fleet is xhttp (xray-only,
        unusable with a sing-box core by design)

## v0.6.16 "Subscription gates and empty-subscription verdicts"

- [x] probed the real failing panel (Remnawave-style) with ~23
        client identities: all got the app-not-supported placeholder (as a
        base64 link, an embedded sing-box-json node or a clash yaml node), and
        ClashforWindows passed the gate but received a valid but EMPTY config
        (proxies: []). The user's subscription has no nodes to serve — not a
        ratbox or HWID problem; nothing in ratbox sends a hardware id
- [x] expanded the identity list (sing-box, SFM, singbox, v2rayNG,
        ClashMetaForAndroid, ClashforWindows) so more allowlists have a match
- [x] an authoritative empty response (empty body, proxies: [], a sing-box
        config without proxy outbounds) now stops the retries and reports a
        clear verdict instead of chasing placeholders
- [x] test polish: controller port in TestCoreStartSmoke chosen dynamically
        (TIME_WAIT collision caused a flaky failure)

## v0.6.15 "Clash YAML subscriptions"

- [x] parse the clash/mihomo `proxies:` format: ss (obfs/v2ray-plugin),
        vmess, vless (reality/ws/grpc/http), trojan, hysteria2 (obfs, up/down),
        tuic. Unsupported proxy types/plugins are skipped; a response with
        nothing supported fails with a count
- [x] yaml payloads also accepted base64-wrapped; placeholders (0.0.0.0)
        still rejected at the Fetch level
- [x] new dependency gopkg.in/yaml.v3 (Apache-2.0, interface-compatible with
        an MIT project); converted nodes validated with the real core via
        `sing-box check` in tests

## v0.6.14 "Sing-box config subscriptions"

- [x] some panels serve a full sing-box config JSON to a sing-box client
        identity instead of share links; the user hit this as "no share links
        found". Parse such responses: proxy outbounds become nodes, selector/
        urltest/direct/block/dns outbounds are skipped
- [x] unrecognized formats now name themselves in the error (clash yaml,
        html page, json without outbounds, empty) instead of a generic
        "no share links found"; the body itself is never echoed (credentials)

## v0.6.13 "Subscriptions that gate on client identity"

- [x] diagnosed panels rejecting the unknown `ratbox/0.1` User-Agent: they serve
        a placeholder "app not supported" node (0.0.0.0:1) or answer 400;
        confirmed by the user, not a HWID issue (ratbox sends no hardware id)
- [x] negotiate the client identity: identify as sing-box first (truthful,
        ratbox routes through a real sing-box core), then recognized fallbacks;
        use the first response that yields real nodes, stop after that
- [x] detect placeholder responses (unspecified/loopback servers, localized
        unsupported tags) instead of importing garbage nodes
- [x] User-Agent derives from main.version instead of the hardcoded
        "ratbox/0.1" (P2.4); fetch errors redact url query tokens

## v0.6.12 "Adopt the upstream Linux TUN layout and explicit DNS lifecycle"

- [x] use Throne 1.2.4 / sing-box's recommended Linux architecture in the TUI:
        system + auto_redirect, MTU 1500, strict_route=false. Independent MIT
        implementation; GPL Throne code inspected, not copied
- [x] read actual nft tables before the core starts; refuse existing inet
        sing-box without modifying it. Use dedicated marks/queue/fallback rule
        (shared table is still a core limitation; preflight is not an atomic
        lock against a foreign client launching concurrently)
- [x] discover physical-uplink DNS before TUN; configure direct bootstrap UDP
        separately from application DoH through the selector to avoid a DNS loop
- [x] apply resolved DNS/~./default-route only to ratbox0 after core and selector
        readiness, through bounded sudo -n; use existing masked sudo authorization
        flow when needed. No persistent helper, sudoers/polkit policy or password
        file; failed DNS setup stops the core, link removal clears link DNS
- [x] namespace tests: actual bootstrap UDP DNS, remote HTTPS DNS, verified TLS
        site request, IPv4/IPv6 bulk upload/echo, growing counters, restart and
        ownership protection. sudo/resolved are mocked inside the namespace
- [x] correct v0.6.11 overclaim: fwmark rules alone do not prove packet capture
        or the root cause of all failures. Details in TUN_RESEARCH.md
- [x] user verified v0.6.12 TUN on the real host: Telegram loads, messages and
        photos send successfully, YouTube plays at 1080p. Initial lag subsided;
        its cause is unmeasured. This is functional user confirmation, not a
        throughput benchmark, DNS-leak audit or long-duration stability test

## v0.6.11 "Detect nftables OUTPUT capture by another client"

- [x] live-host repro: with ThroneCore (auto_redirect) running, mixed of the
        same node serves 1 MiB fine while TUN HTTPS fails with TLS unexpected
        eof; the completed ingress probe is absent from ratbox connections —
        IPv4 TCP is captured by the other client's nftables OUTPUT redirect and
        its fwmark 0x2023/0x2024 rules (observed active on the host)
- [x] root cause documented in TUN_RESEARCH.md; sing-box 1.14 hardcodes the
        shared sing-box nft table and default marks, so the first auto_redirect
        client wins and a second TUN client cannot receive local TCP
- [x] ratbox now detects the mark-mode rules and warns in status + log;
        read-only, never blocks or deletes foreign rules
- [x] existing through-TUN diagnostics extended: 1 MiB upload/download with
        per-phase timings, popular-site check and system resolver timings,
        with mixed-path equivalents for the same node

## Linux TUN upstream research (after v0.6.10)

- [x] inspect official sing-box guidance, versioned Throne 1.2.4 generator and
        sing-tun implementation; findings and links in [TUN_RESEARCH.md](TUN_RESEARCH.md)
- [x] test upstream system + auto_redirect with INPUT DROP, IPv4/IPv6 bulk
        uploads and cleanup/restart in private namespaces
- [x] compare gvisor vs system+redirect with a netem 20 Mbit/s, ~50 ms RTT
        uplink; both pass, observed ~2.15 s for 2 MiB POST+echo. This does not
        reproduce or explain the live Telegram upload failure
- [x] keep auto_redirect opt-in for tests only: sing-box 1.14's shared nft table
        cleanup could disrupt another running core. No live host rules changed
- [ ] same-node Telegram TUN vs built-in SOCKS comparison and complete errors
        during failed media transfer; do not claim an untested performance fix

## Post-v0.6.10: media-upload investigation

- [x] user confirmed Telegram messages work through TUN after the stack fix;
        photo uploads still stall. End-to-end Telegram media remains unresolved
- [x] extend namespace regression with 2 MiB POST + full byte-for-byte echo,
        both IPv4 and IPv6, with and without INPUT default DROP. Verify upload
        and download API totals grow by at least the payload size per transfer
- [x] no-TUN selected-node comparison using generated bytes (not user files):
        1 MiB to Cloudflare upload endpoint completed on Poland SS (~316 KB/s)
        and Finland TLS (~825 KB/s). This does not establish Telegram/TUN speed
- [ ] capture the photo failure in the running core and compare the same upload
        with Finland TLS. Do not infer a node fault or change MTU without evidence

## v0.6.10 "Fix TUN TCP with default-deny INPUT firewalls"

- [x] user-provided nft snapshot contains UFW IPv4/IPv6 INPUT default DROP,
        no ratbox0 allowance, and no third-party redirect rules in that snapshot.
        Earlier attribution to Throne was not established for this failing run
- [x] reproduced in private namespaces with an UFW-like INPUT policy: mixed
        stack TCP times out; ratbox0 INPUT drop counter increases. UDP ingress
        in the user's log is consistent with mixed TCP/UDP taking different paths
- [x] explicitly use gvisor for TUN instead of sing-box's implicit mixed stack;
        userspace TCP avoids Linux INPUT reinjection. No host firewall changes,
        sudo rules, broad accept rules or disabling UFW are required
- [x] same namespace topology/firewall succeeds with the new default: exact
        ingress probe, IPv4/IPv6 proxy payload, growing totals, cleanup/restart
- [x] config default/override regression; real core config validation and race tests
- [ ] verify the new default on the real host without competing interception;
        active node's REALITY verification error remains a separate failure

## v0.6.9 "Do not confuse probe dial timeout with TUN failure"

- [x] poll exact probe connection concurrently with dialing, not after a
        successful TCP handshake; node/stack delays no longer prevent observing
        ingress. A dial timeout with no observation is explicitly inconclusive
- [x] regression: ingress visible before dial completes; unrelated mixed
        connections and different source ports must not match
- [x] opt-in host diagnostic accepts explicit stack/node overrides without
        saving the store; gvisor did not cure the observed IPv4 bypass
- [x] host logs also showed reality verification failed for the currently
        selected VLESS node; this is separate from ingress timeout. A known
        Shadowsocks node answered through mixed; system requests bypassed it
- [ ] actual host TUN remains unresolved; test with competing interception
        disabled by the user and capture the failing running core's logs

## v0.6.8 "Detect traffic interception, not just routing-table ownership"

- [x] host comparison: same endpoint via ratbox mixed used the selected Poland
        exit; system/TUN request used a Finland exit and added no ratbox traffic
        while ThroneCore was running. Kernel route alone was a false positive
- [x] bounded asynchronous TUN ingress probe: hold a partial HTTP request open,
        match source port/destination and tun/tun-in in this core's connections
- [x] persistent header state: tun checking / tun ingress ok / tun unverified;
        failures warn but never block startup or stop another client
- [x] namespace regression proves probe success on an isolated TUN data path;
        host diagnostic detects missing ingress and compares mixed/TUN timings
- [x] context-aware Clash connection requests, deadline and stale-message tests
- [ ] validate throughput on the host without external packet interception;
        ingress success does not establish node health, speed, DNS or UDP support

## v0.6.7 "Remove false TUN blocking; prove the data path"

- [x] remove blanket refusal when any TUN exists: persistent/disconnected
        interfaces are not proof of a routing conflict; reserve only ratbox0
- [x] log the kernel route to 1.1.1.1 after startup and show a warning if
        another interface wins; do not call a route lookup a connectivity test
- [x] surface selector failures instead of silently reporting core started
- [x] recover only exact-config-path orphan cores with SIGINT first, allowing
        route cleanup; SIGKILL remains a fallback with process identity recheck
- [x] serialize Manager Start/Stop and make Stop safe to call after exit
- [x] isolated Linux user/network namespace regression with a fake HTTP proxy:
        IPv4 and IPv6 payloads must traverse TUN; Clash counters must increase;
        disconnected throne-tun must not block startup; clean stop removes
        interface/rules, destination fails without TUN, restart works
- [x] bounded test subprocess cleanup; no host routing changes in default tests
- [x] opt-in host diagnostic test checks this core's counters, not just HTTP
        success (another VPN can intercept packets after kernel route lookup)
- [ ] real host/browser validation without another client's packet interception

## v0.6.6 "TUN route conflicts, not imaginary counters"

**Correction (v0.6.7):** checking for any existing TUN was too broad and
blocked disconnected persistent interfaces. Only ratbox's own interface is
reserved now; other route ownership is diagnosed, not prohibited.

- [x] found concurrent Throne TUN and ratbox using table 2022 and the same
        addresses; `ip route get` selected throne-tun, invalidating earlier
        curl-based claims that ratbox TUN worked
- [x] dedicated ratbox0 interface, table 12334, rules from 12300, separate
        IPv4/IPv6 addresses and MTU 1500
- [x] preflight refuses TUN start while another active TUN exists; does not
        kill another client or delete its routes (mixed mode still works)
- [x] discard unproven sysfs-counter workaround: sing-box /connections totals
        are cumulative, confirmed by a local real-core download regression
- [x] reset counters on every session, ignore stale traffic ticks after
        restart, calculate rates using actual elapsed time
- [x] DNS hijack rule before private-IP bypass; document that native DNS
        configuration remains disabled and stub/LAN DNS may bypass the tunnel
- [ ] verify real TUN end-to-end with Throne and the old ratbox core stopped;
        not safe to run automatically on the current live network

## v0.6.5 "The tun that started and froze"

**Correction (v0.6.6):** the following diagnosis overstated what was proven.
Disabling native DNS removed the resolve1 interaction, but successful curl
requests did not prove ratbox carried them: another VPN was present. Shared
routing leftovers are not generally harmless. See v0.6.6 above.

- [x] root cause of "tun core runs but 0 traffic, mixed/clash api dead":
        sing-box 1.14 tun defaults to dns_mode=hijack and calls
        systemd-resolved over D-Bus; as a user process it blocks on
        polkit authorization (pkttyagent prompt lands on our tty, nobody
        answers) — the core starts, then freezes answering nothing.
        Fixed by generating dns_mode "disabled": no resolve1 calls,
        no prompts, nothing to hang on. Verified live: clash api
        answers, outward curl exits with the node IP, traffic counter
        turns. Remaining [detached] ip rules are old crash leftovers and
        are harmless (auto_route re-claims the slots)
- [x] the polkit-rule branch of the sudo grant dropped (no longer needed);
        x in settings stays as a re-grant of the core caps
- [x] latency column colorized: <=150ms green, <=300ms yellow, worse red

## v0.6.4 "The polkit interrogation of systemd-resolved"

- [x] live -race build caught the second one: isRunning() read
        cmd.ProcessState under our mutex while Wait() writes the field
        without taking it — the mutex protects nothing there. isRunning
        now answers from m.started only (single source of truth, updated
        exclusively under the lock)
- [x] why a polkit prompt appears on every TUN start: sing-box 1.14 tun
        dns_mode=hijack talks to systemd-resolved over D-Bus; our core is
        a regular user, resolve1 asks polkit, no desktop agent → the text
        prompt lands right on our tty. The sudo grant flow now installs
        an idempotent polkit rule (49-ratbox-tun-dns.rules) for the
        current user; x in the settings tab re-runs the grant

## v0.6.3 "Profile management + the first caught race"

- [x] profile management keys in the subs tab: c clears the profile's
        nodes (subscription stays, u re-imports), r renames it
- [x] the -race build caught a real one: two concurrent cmd.Wait() calls
        (Start's waiter goroutine vs Stop's timeout waiter) race on
        ProcessState — fixed with single-waiter semantics (waitDone
        channel), Stop waits the channel instead of calling Wait
- [x] clearing the last nodes no longer tries to restart the core with an
        empty node set; the core stops cleanly with an explanatory status
- [x] latency map pruned when nodes/subscriptions are removed (P2.7)

## v0.7.0 "Order"

- [x] P2.1 single-instance lock (flock) — done in v0.6.2
- [x] P2.2 duplicate URLs point to the existing subscription update command
- [x] P2.3 tab-specific footer hints and scrollable keyboard help
- [x] P2.4 subscription User-Agent uses the build version
- [x] P2.5 log navigation and rendering share the same visible height
- [x] P2.6 (obsolete with the `:` removal) — case ":" without return
- [x] P2.7 clean latency map of removed nodes — done in v0.6.3
- [x] P2.8 remove unused wrappers and exercise `NodesOfSub` through refresh
- [x] Cover key normalization, row padding, child matching and duplicate IDs
- [x] Keep a reproducible terminal smoke test in `e2e/`

## v0.8.0 "Convenience"

- [x] F1 rename subscriptions with `r` on the Subs tab
- [x] F2 `g`/`G` navigation in Nodes, Logs and help
- [x] F3 check subscription age on startup and hourly. At most four fetches
      run at once. The direct service channel is used when available.

## v1.0.0

- [ ] final polish, full hotkey docs in README, harness regression suite

## Known limitations (documented honestly, not fixed)

- A single instance lock covers one data directory. The shared sing-box
  nftables table can still race with a different client starting after
  preflight. Never flush a foreign table.
- Forced termination can leave a separate core and config behind. CLI status
  detects an exact matching sing-box command with a generated config on disk.
  The next launch with that same config path attempts recovery.
- Local ports are probed before launch. A concurrent bind can still win.
- An unusually long data directory can exceed the Linux Unix socket path
  limit. The CLI reports this before starting the core.
- Go strings cannot be reliably zeroized (the sudo inputBuf);
  the byte buffers are wiped, the string copy is a documented tradeoff
- terminals do not report Caps Lock; normKey handles it except g/G and T
