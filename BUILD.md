# Building pctx

## Requirements
Go 1.21+ on your build machine (not needed on Proxmox).

## Build for Proxmox (Linux x86_64)

```bash
cd pctx/
go mod tidy
GOOS=linux GOARCH=amd64 go build -o pctx .
```

## Deploy to Proxmox

```bash
scp pctx root@your-proxmox-node:/usr/local/bin/pctx
ssh root@your-proxmox-node "chmod +x /usr/local/bin/pctx"
```

## Config file (optional)

Create `/etc/pctx.conf` on the Proxmox node:

```toml
exclude = [100, 999]   # VMIDs to always skip
no_start = false       # set true to never auto-start stopped containers
```

CLI flags always override the config file.

## Usage

```
pctx --update                          # update all containers (OS-aware, no cache)
pctx --group alpine --update           # update only alpine containers
pctx --exclude 101,105 --update        # skip specific containers
pctx --no-start --update               # skip stopped containers
pctx "systemctl restart nginx"         # custom command on all containers
pctx --group debian "apt list --upgradable"
```

## On failure

When a container fails you'll see an interactive prompt:

  [s] skip      continue, mark as failed  
  [r] retry     re-run the command on this container  
  [a] abort     cancel all remaining containers  

Only one failure prompt appears at a time; other containers keep running.
