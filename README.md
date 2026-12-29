<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
    <img src="assets/logo.svg" alt="node-tracker logo: an NT shield above a chain of blocks, the last one hollow (a node behind the tip), and the name NODETRACKER following the shield outline" width="200">
  </picture>
</p>

# node-tracker

[![CI](https://github.com/al-maisan/node-tracker/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/al-maisan/node-tracker/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/al-maisan/node-tracker)](https://github.com/al-maisan/node-tracker/releases/latest)
[![Go version](https://img.shields.io/github/go-mod/go-version/al-maisan/node-tracker)](go.mod)
[![License: GPL-3.0-only](https://img.shields.io/github/license/al-maisan/node-tracker)](LICENSE)

**Get a Telegram message when your Bitcoin node falls behind the chain tip, and another when it catches up.**

A node that has lost its peers, is eclipsed, or hangs after a crash often
*looks* healthy: the process runs and the RPC port answers. node-tracker
compares its height with independent views of the chain (mempool.space,
blockstream.info or your own nodes) and alerts when the gap crosses a
threshold, in either direction.

[Install](#install) · [Quick start](#quick-start) · [Configuration](#configuration) · [Commands](#commands) · [Running it](#running-it) · [How it works](#how-it-works) · [Security](#security) · [Documentation](#documentation)

![node-tracker demo: check, test-notify, then two once runs raising a LAGGING alert](docs/demo/demo.gif)

The demo runs against local fakes ([docs/demo](docs/demo/)). In Telegram,
the alerts look like this:

![Telegram: the node-tracker test message, then "orendil is lagging" with node height 974,079, network height 974,085 and a lag of 6 blocks](docs/demo/telegram-alert.png)

<details>
<summary>The same session as text, including the recovery</summary>

Real output, from the same local fakes: nothing here talked to a real node,
to mempool.space or to Telegram. The node is stuck 6 blocks behind. The
first part is what [docs/demo/record.sh](docs/demo/record.sh) records.

```console
$ node-tracker check                 # changes nothing; exit code 4: a target is behind
TARGET   STATE    NODE    TIP     LAG  TIP FROM               ERROR
orendil  LAGGING  974079  974085  6    esplora:mempool.space

config             ok
target orendil     node reachable (cookie) · references 1/1 · LAGGING by 6 is the node's current state, not a setup error
notifier telegram  token valid (@orendil_bot) · chat not tested → run 'node-tracker test-notify telegram'
$ node-tracker test-notify
time=2026-12-26T14:34:35.438Z level=INFO msg="message delivered" notifier=telegram subject="🔔 node-tracker test message"
$ node-tracker once                  # lagging, but alert.for is 2: no alert yet
$ node-tracker once                  # 2nd lagging check in a row: alert sent
time=2026-12-26T14:34:35.503Z level=INFO msg="state changed" target=orendil from="" to=LAGGING lag=6 node=974079 tip=974085 tip_from=esplora:mempool.space err=""
time=2026-12-26T14:34:35.503Z level=INFO msg="alert delivered" notifier=telegram target=orendil to=LAGGING
```

Then the node catches up. The recording stops before this; here the fake
was stopped and started again with `-node 974085`:

```console
$ node-tracker once                  # in sync, but only once so far
$ node-tracker once                  # 2nd in-sync check in a row: recovery sent
time=2026-12-26T14:34:36.591Z level=INFO msg="state changed" target=orendil from=LAGGING to=OK lag=0 node=974085 tip=974085 tip_from=bitcoind:127.0.0.1:8332 err=""
time=2026-12-26T14:34:36.591Z level=INFO msg="alert delivered" notifier=telegram target=orendil to=OK
$ node-tracker check                 # exit code 0
TARGET   STATE  NODE    TIP     LAG  TIP FROM                 ERROR
orendil  OK     974085  974085  0    bitcoind:127.0.0.1:8332

config             ok
target orendil     node reachable (cookie) · references 1/1 · OK is the node's current state
notifier telegram  token valid (@orendil_bot) · chat not tested → run 'node-tracker test-notify telegram'
```

The recovery message in Telegram:

```text
🟢 orendil is in sync

Node height: 974,085
Network height: 974,085 (bitcoind:127.0.0.1:8332)
Lag: 0 blocks
Was: lagging since 2026-12-26 14:34:35 UTC (0m)
At: 2026-12-26 14:34:36 UTC
```

</details>

## Features

- **Catches the silent failures:** an isolated node (against independent
  references) as well as one stuck validating (against its own headers).
- **Alerts on change, not on every check:** debounced, with a separate
  recovery threshold, so no flapping. Unreachable nodes and failing
  references are alerted too.
- **Keeps alerts that failed to send:** an alert that could not be sent
  (Telegram down, no network) waits in the state file and is tried again
  at a later check. It keeps up to 100 per notifier; past that, the oldest
  is dropped and an error is logged. An alert that Telegram rejects for
  good is not sent again: it is dropped, with an error in the log, once a
  later alert gets through ([design](docs/design.md)).
- **Watches what your wallet sees:** besides bitcoind's RPC, it can ask
  the Electrum server (electrs, Fulcrum) a wallet like Sparrow uses, over
  the same Tor path ([`kind: electrum`](docs/configuration.md#kind-electrum)).
- **Runs your way:** daemon, systemd timer, cron or by hand, all with the
  same behavior; optional hourly reports prove the alerting works. Several
  trackers can share a chat: `name:` puts each one's name in front of its
  alerts.
- **Secure by default:** secrets only from files or the environment, only
  the read-only `getblockchaininfo` RPC, plain http only to localhost or
  `.onion` through Tor.
- **One small static binary:** no runtime, no database.

## Install

| System | Command |
|---|---|
| Ubuntu 26.04 | `sudo add-apt-repository ppa:al-maisan/node-tracker && sudo apt install node-tracker` |
| Fedora | `sudo dnf copr enable al-maisan/node-tracker && sudo dnf install node-tracker` |
| Debian, Raspberry Pi OS | the `.deb` from the [releases](https://github.com/al-maisan/node-tracker/releases): `sudo apt install ./node-tracker_1.9.1-1_arm64.deb` |
| macOS, Linux | `brew install al-maisan/tap/node-tracker` |
| Container | `ghcr.io/al-maisan/node-tracker`, with [deploy/compose](deploy/compose) |
| Go 1.26+ | `go install github.com/al-maisan/node-tracker/cmd/node-tracker@latest` |

Release archives for any Linux or macOS, how to verify a download, and the
details of each way: [docs/install.md](docs/install.md).

## Quick start

1. **Install** node-tracker, see [Install](#install).
2. **Run the setup wizard:**

   ```sh
   node-tracker setup          # or: sudo node-tracker setup, for the system service
   ```

   Run it as the user bitcoind runs as; `sudo` only if bitcoind is a
   system service too, see
   [System or user service](docs/operations.md#system-or-user-service).

   It finds your local bitcoind or asks for your node (`.onion` included),
   takes the token of a new or existing Telegram bot (@BotFather), and finds
   your chat when you tap a link (or takes a channel or a chat id). Every
   answer is tested, including a test message; then it writes the config
   and offers to start the service.
3. **Done.** By default you get a message when the node is more than 3
   blocks behind for two checks in a row, and another when it is back.
   `node-tracker check` shows the current state at any time.

By hand or from a script: [docs/manual-setup.md](docs/manual-setup.md).

## Configuration

`node-tracker setup` writes the config for you. It is one YAML file,
`~/.config/node-tracker/config.yaml` (`$XDG_CONFIG_HOME/node-tracker/config.yaml`
if that variable is set) unless `-config` names another. For a bitcoind on the same machine, this is enough:

```yaml
targets:
  - name: my-node
notifiers:
  - name: telegram
    kind: telegram
    bot_token_file: ~/.config/node-tracker/telegram-token
    chat_id: "123456789"
```

What you leave out gets a default:

| Key | Default | Meaning |
|---|---|---|
| `interval` | `30s` | time between checks in `run` mode |
| `timeout` | `10s` | timeout of each call to a node, reference or notifier |
| `targets[].node` | the local bitcoind, detected | the node to watch: `kind: bitcoind` or `kind: electrum` |
| `targets[].references` | mainnet: `https://mempool.space/api` and `https://blockstream.info/api` | independent views of the chain tip: `kind: esplora` or `kind: bitcoind` |
| `targets[].alert.threshold` | `3` | `LAGGING` when the node is more than this many blocks behind |
| `targets[].alert.recover_threshold` | `1`; with a `threshold` of your own, the same as it | back to `OK` at this lag or less |
| `targets[].alert.for` | `2` | checks in a row a change must be seen |
| `targets[].alert.repeat` | off | repeat the alert this often while a problem lasts, e.g. `1h` |

Secrets (the bot token, an RPC password) are never written in the config:
each comes from a file (`bot_token_file`, `password_file`, bitcoind's
`cookie_file`) or an environment variable (`bot_token_env`,
`password_env`). An unknown key is an error, with a hint when it looks
like a typo of a known key.

Run `node-tracker check` after each change. The daemon (`run`) reads the
config only when it starts, so restart it afterwards:
`systemctl --user restart node-tracker`, `sudo systemctl restart
node-tracker` for the system service, or `brew services restart
node-tracker`. `once` (timer, cron) reads it on every run.

Every key (the tracker's `name`, `state_file`, `reference_outlier`,
`alert.down_for`, proxies, Tor, rpcauth users, Electrum servers) is in the
[configuration reference](docs/configuration.md); a commented example is
in [examples/config.yaml](examples/config.yaml).

## Commands

| Command | What it does |
|---|---|
| `setup` | interactive wizard: writes, tests and installs the config |
| `run` | daemon: one check every `interval` |
| `once` | one check, then exit (for cron or a systemd timer) |
| `check` | dry run: status table and a verdict on the setup; changes nothing |
| `report` | send a status report of every target |
| `test-notify [name]` | send a test message |
| `install-service -user\|-system` | write and start the systemd unit |
| `version` | print the version, commit, build time and Go version |
| `help` | print a short usage message |

`run`, `once`, `check`, `report` and `test-notify` take the same flags,
after the command:

| Flag | Default | Meaning |
|---|---|---|
| `-config <file>` | `$XDG_CONFIG_HOME/node-tracker/config.yaml`, else `~/.config/node-tracker/config.yaml` | the config file |
| `-state <file>` | `state_file` of the config, else `$XDG_STATE_HOME/node-tracker/state.json`, else `~/.local/state/node-tracker/state.json` | the state file (`run` and `once` only) |
| `-log-format <format>` | `text` | `text` or `json`; logs go to standard error |
| `-log-level <level>` | `info` | `debug`, `info`, `warn` or `error` |

```sh
node-tracker check -log-level debug      # why is the node NODE_DOWN?
node-tracker test-notify telegram        # test one notifier by name
node-tracker once -log-format json       # one check, JSON logs
```

Exit codes, for cron and scripts:

| Code | Meaning |
|---|---|
| 0 | success; every target is in sync |
| 1 | failure, e.g. the state file could not be read or written, an alert is still undelivered after `once`, or the run was interrupted |
| 2 | usage or configuration error |
| 3 | another node-tracker holds the lock on the state file (`run`, `once`); this run did nothing |
| 4 | a target was seen out of sync (`once`, `check`, `report`): the monitored state, not a failure |

The flags of `setup` and `install-service`, and more examples:
`man node-tracker` or `node-tracker <command> -h`.

## Running it

All of these do the same checks and share one state file format. Use only
one per state file: a second one finds it locked and exits with code 3.

| Way | How |
|---|---|
| systemd service, as you | `node-tracker install-service -user` (what `setup` offers) |
| systemd service, system-wide | `sudo node-tracker install-service -system`: its own `node-tracker` user, config in `/etc/node-tracker`. The binary and every directory above it must be owned by root and not group- or world-writable, and it must not be under `/home`, `/root` or `/run/user`: e.g. from a package or in `/usr/local/bin` |
| systemd timer instead of a daemon | add `-timer`: one check every 30 seconds |
| cron | see below, and [deploy/cron](deploy/cron/crontab.example) |
| Homebrew (launchd on macOS) | `brew services start node-tracker` |
| Container | the Compose files in [deploy/compose](deploy/compose) |
| In the foreground | `node-tracker run` |

The units that `install-service` writes run the binary by its full path.
cron needs the full path too: its `PATH` is short, and a bare
`node-tracker` would not be found there, without anyone noticing. Use the
output of `command -v node-tracker`. One check every minute, for a binary
in `~/.local/bin`:

```cron
* * * * *  $HOME/.local/bin/node-tracker once 2>&1 | logger -t node-tracker
```

Which one to pick, logs, upgrades, Tor and status reports:
[docs/operations.md](docs/operations.md).

## How it works

Each check reads the node and the references in parallel. The tip is the
*highest* height seen (references and the node's own headers), so a stale
reference can never hide a lagging node; the lag is the tip minus the
node's height. A state change (`OK`, `LAGGING`, `NODE_DOWN`,
`NO_REFERENCE`) must hold for a few checks before it is alerted;
`alert.repeat` can repeat the alert while a problem lasts. An alert that
failed to send (Telegram down, no network) stays in the state file and is
tried again at the next check; one that Telegram rejects for good is
dropped once a later alert gets through, see
[docs/design.md](docs/design.md).

```mermaid
flowchart LR
    N["Your node<br>(bitcoind RPC or Electrum)"] --> L
    R["References<br>(Esplora APIs, other nodes)"] --> L
    L["lag = highest tip seen<br>minus node height"] --> D["State must hold<br>for a few checks"]
    D -->|state changed| T["Telegram"]
    T -.->|not delivered| S[("State file:<br>kept for the next check")]
```

Details: [docs/design.md](docs/design.md).

## Security

- **No secrets in the config file.** The bot token and RPC password come
  from files or environment variables, so the config holds no passwords
  or tokens. It still shows the node's URL (maybe a private `.onion`
  address), the RPC username and the chat id: remove those before you
  post it. A secret file that others can read gets a warning.
- **Read-only.** From bitcoind it calls only the `getblockchaininfo` RPC;
  an RPC user limited to it with `rpcwhitelist` is enough. From an
  Electrum server it asks only for the server version and the tip header.
- **No unencrypted connection by accident.** For a node or a reference,
  plain `http://` (and an Electrum server's `tcp://`, which is always
  plain) works only for loopback hosts and for `.onion` hosts through a
  loopback proxy, such as a local Tor; anything else needs
  `allow_insecure: true` on that endpoint. A Telegram `api_url` may be
  plain http only on a loopback host; there is no switch for that.
- **Secrets stay out of logs and error messages:** the `user:pass@` part
  of a URL is shown as `REDACTED@`.
- **The system service is locked down:** its own `node-tracker` user and
  a sandboxed systemd unit
  ([deploy/systemd](deploy/systemd/system/node-tracker.service)).
- **Signed releases:** `SHA256SUMS` is signed with the release key, see
  [Verify a download](docs/install.md#verify-a-download).
- **Good to know:** the default references are public servers, asked over
  clearnet. For a Tor-only setup set `references` and a `proxy` yourself,
  see [Proxies and Tor](docs/configuration.md#proxies-and-tor).

Found a vulnerability? Please report it privately: [SECURITY.md](SECURITY.md).

## Troubleshooting

`node-tracker check` prints a hint next to each error, and
`node-tracker test-notify` says why a message did not arrive. The
[troubleshooting table](docs/operations.md#troubleshooting) lists the
common symptoms (`NODE_DOWN` right after setup, `NO_REFERENCE`, exit code
3, no Telegram message) with their fixes.

## Why not …?

- **Prometheus + Alertmanager + an exporter:** fine if you run that stack,
  but many parts for one node, and the exporter only knows what the node
  knows.
- **Uptime Kuma, port checks:** they tell you the RPC answers, not that the
  node is in sync.
- **A cron script:** usually alerts on every run while the node lags, loses
  alerts when Telegram is down, and keeps the bot token in the script.

## Documentation

- [Install](docs/install.md)
- [Setting up by hand, or from a script](docs/manual-setup.md)
- [Configuration reference](docs/configuration.md)
- [Telegram](docs/telegram.md)
- [Operations: services, containers, logs, state, Tor, troubleshooting](docs/operations.md)
- [Node boxes: Umbrel, StartOS, RaspiBlitz, myNode](docs/node-boxes.md)
- [Design](docs/design.md)

## Contributing

Issues and pull requests are welcome, see [CONTRIBUTING.md](CONTRIBUTING.md);
security problems privately, see [SECURITY.md](SECURITY.md). Planned:
Ethereum nodes, Slack and email notifiers.

## License

[GPL-3.0-only](LICENSE)
