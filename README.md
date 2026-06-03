# pctx

Run commands across all LXC containers on a Proxmox node — in parallel, with a live terminal dashboard.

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
- **Interactive failure handling** — skip, retry, or abort all when a container fails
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

### Update all containers

```bash
pctx --update
```

Runs the appropriate no-cache update command for each container's OS:

| OS | Command |
|----|---------|
| Alpine | `apk update && apk upgrade && rm -rf /var/cache/apk/*` |
| Debian / Ubuntu | `apt-get update && apt-get upgrade -y && apt-get clean && rm -rf /var/lib/apt/lists/*` |
| Fedora / CentOS / Rocky | `dnf upgrade -y && dnf clean all` |
| Arch | `pacman -Syu --noconfirm && pacman -Sc --noconfirm` |

### Custom command

```bash
pctx "systemctl restart nginx"
pctx "echo hello from $(hostname)"
```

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

- Proxmox VE (runs directly on the node)
- `pct` in PATH (standard on any Proxmox node)
- No other dependencies on the node itself

## License

MIT
