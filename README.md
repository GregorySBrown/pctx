# pctx

Run commands across all LXC containers on a Proxmox node (or cluster) — in parallel, with a live terminal dashboard.

```
pctx --update
```

```
pctx — 6 containers   ✓ 2   ✗ 1   ● 3
╭──────────────────────────────────────────────────────────────────────────╮
│ VMID    Name                OS          Status          Output           │
│ ──────────────────────────────────────────────────────────────────────── │
│ 100     nginx               debian      ✓ done          completed        │
│ 101     redis               debian      ✓ done          completed        │
│ 102     app                 alpine      ● running       Upgrading...     │
│ 103     db                  ubuntu      ● running       Reading lists... │
│ 104     monitor             alpine      ● running       fetch http://... │
│ 105     proxy               debian      ✗ failed        E: Could not... │
╰──────────────────────────────────────────────────────────────────────────╯

  ✗  105 (proxy) — failed

╭──────────────────────────────────────────────────────────────────────────╮
│ E: Could not get lock /var/lib/dpkg/lock-frontend                        │
│ E: Unable to acquire the dpkg frontend lock, is another process using it?│
╰──────────────────────────────────────────────────────────────────────────╯

  [s] skip   [r] retry   [a] abort all
```

## Features

- **Parallel execution** — all containers run at the same time
- **Live dashboard** — color-coded status table updates in real-time as output streams in
- **Smart `--update`** — detects each container's OS and runs the right no-cache update command automatically
- **Auto start/stop** — boots stopped containers to run the command, then shuts them back down
- **Interactive watcher** — multi-select containers, scroll their logs, start/stop them, open shells, and run ad-hoc commands without ever leaving the TUI
- **Cluster-aware** — automatically detects Proxmox cluster nodes and reaches every container via SSH, no extra flag
- **Filter by OS** — target only alpine, debian, ubuntu, etc. with `--group`
- **Exclude containers** — skip specific VMIDs with `--exclude`
- **Config file** — set persistent defaults in `/etc/pctx.conf`
- **Single binary** — no runtime dependencies on your Proxmox node

## Installation

You need Go installed on a build machine (not on Proxmox itself).

```bash
git clone https://github.com/gregorysbrown/pctx
cd pctx
go mod tidy
GOOS=linux GOARCH=amd64 go build -o pctx .
scp pctx root@your-proxmox-node:/usr/local/bin/pctx
```

The binary is statically compiled. Copy it once, run it anywhere.

## Usage

```
pctx [flags] [command]
```

### Interactive watcher

Run `pctx` with no arguments to open the interactive watcher. Logs from every
running container stream live into the table, and you can act on any of them
without leaving:

```
pctx — 4 containers   3 streaming   ✓ 2
╭─────────────────────────────────────────────────────────────────────╮
│    VMID    Name              OS        Status      Output           │
│  ────────────────────────────────────────────────────────────────── │
│▶ ✓ 100     nginx             debian    ● running   "GET / 200 OK"   │
│  ✓ 101     redis             debian    ● running   ready to accept… │
│    102     app               alpine    ⟳ starting                   │
│    103     db                ubuntu    ○ stopped                    │
╰─────────────────────────────────────────────────────────────────────╯
  ↑↓/jk navigate   enter shell   space mark   a mark all   c run on marked
  l logs   t start/stop   r refresh   q quit
```

Key bindings:

| Key | Action |
|-----|--------|
| `↑` `↓` / `j` `k` | Move cursor |
| `g` / `G` | Jump to top / bottom |
| `Enter` / `s` | Open a shell into the selected container |
| `Space` | Mark / unmark the selected container |
| `a` | Mark all (or clear all if everything is already marked) |
| `c` | Run an ad-hoc command on every marked container |
| `l` | Open the full scrollable log view for the selected container |
| `t` | Start a stopped container, or stop a running one (async) |
| `r` | Re-run discovery (pick up newly created/deleted containers) |
| `q` / `Esc` | Quit |

In the **log view** (`l`), use `↑↓` / `j k` to scroll one line, `PgUp` / `PgDn`
for a page, `G` to follow the tail, `g` to jump to the oldest buffered line, and
`Esc` to return to the table.

When you exit a shell you're brought back to the watcher — no need to re-run
pctx. Stopped containers you started for a shell are automatically shut back
down when the shell exits.

### Cluster support

`pctx` calls `pvesh get /cluster/resources` to discover containers across every
node in the cluster. Local containers run via `pct exec` / `pct enter`; remote
ones go through `ssh <node> pct …`, which works out of the box on Proxmox
clusters because nodes already have passwordless SSH between each other. If
containers span more than one node, a **Node** column appears in the table.

On a standalone (non-clustered) node it falls back to `pct list` and behaves
exactly as before. No flag, no config.

### Update all containers

```bash
pctx --update
```

Runs the appropriate no-cache update command for each container's OS:

| OS | Command |
|----|---------|
| Alpine | `apk update && apk upgrade && rm -rf /var/cache/apk/*` |
| Debian / Ubuntu | `DEBIAN_FRONTEND=noninteractive apt-get update && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y && apt-get clean && rm -rf /var/lib/apt/lists/*` |
| Fedora / CentOS / Rocky | `dnf upgrade -y --assumeyes --setopt=strict=0 && dnf clean all` |
| Arch | `pacman -Syu --noconfirm && pacman -Sc --noconfirm` |

### Custom command

```bash
pctx "systemctl restart nginx"
pctx "echo hello from $(hostname)"
```

### Run on a marked subset (interactive)

Open the watcher, press `Space` to mark the containers you want, then `c` and
type the command. The dashboard runs against only those containers, with the
same failure prompts and live output you get from `--update`.

### Filter and exclude

```bash
# Only alpine containers
pctx --group alpine --update

# Skip specific containers
pctx --exclude 101,105 --update

# Skip stopped containers instead of booting them
pctx --no-start --update
```

### Limit concurrency

```bash
# Run on at most 3 containers at a time
pctx --concurrency 3 --update
```

By default all containers run simultaneously. Use `--concurrency` if you want to throttle
how many are active at once — useful on nodes with many containers or limited I/O.

### Combine flags

```bash
pctx --group debian --exclude 100 --concurrency 5 --update
```

## Failure handling

When a container fails, the dashboard pauses and shows the last output with an interactive prompt. Other containers keep running in the background.

```
  [s] skip      mark as failed, continue
  [r] retry     re-run the command on this container
  [a] abort     cancel all remaining containers
```

Only one failure is shown at a time. If multiple containers fail simultaneously, they queue up.

## Config file

Create `/etc/pctx.conf` on the Proxmox node to set persistent defaults:

```toml
exclude     = [100, 999]   # VMIDs to always skip
no_start    = false        # never auto-start stopped containers
concurrency = 5            # max containers at once (0 = unlimited)
```

CLI flags always override the config file.

## Requirements

- Proxmox VE (runs directly on a node)
- `pct` in PATH (standard on any Proxmox node)
- For cluster mode: `pvesh` in PATH and SSH between cluster members (Proxmox sets this up automatically)
- No other dependencies on the node itself

## License

MIT
