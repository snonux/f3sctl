# Operating the f3s fleet

Run `f3sctl power status` to check hosts, guests and plugs. Use
`f3sctl help` for all command spellings. The examples below use the
[compiled inventory](../internal/inventory/inventory.go).

## Power targets

| Target | Default hosts | k3s guests |
|---|---|---|
| `power on`, `power off` and the fan guard | f0, f1, f3 | f0 runs r0, f1 runs r1, f3 runs r2 |
| `power all on`, `power all off`, `power all cycle` and the AC guard | Every f-host, including f2 | Same guests |
| `power f1 on` or `power f1 off` | One named f-host | Its own guests only |

A hardware fault took f2 out of the cluster on 2026-12-25. It remains a
standalone host outside the rack, beyond the reach of the rack fans. Its
guest r2 moved to f3. Neither power group includes the API nodes pi0 and pi1.

**Single-host commands leave the fans and Gogios alone.** Check cooling
before waking a rack host by name. For example, `f3sctl power f1 on` wakes
f1 and starts r1. `f3sctl power f1 off` still runs the NFS and backup pool
checks.

## Where commands run

- Shutdowns, cold restarts, `power vms on`, `monitoring` and `gogios` use the
  API by default. Only pi0 and pi1 can use the restricted SSH key.
- Wakes require an interface on the inventory broadcast subnet (lab LAN
  `10.20.0.0/24`). Wi-Fi (`10.30.0.0/24`) with WireGuard cannot deliver the
  broadcast. Off the LAN the CLI uses the [configured API](#configuration)
  or refuses the wake.
- Even on the LAN, a wake that starts guests over SSH needs a readable
  identity. Without one the CLI uses the API or refuses before switching
  anything. If the API is down, `power hosts on` can still wake the cluster
  hosts from the LAN. Waking f2 or f3 alone also needs no SSH key.
- `power status`, `fans` and `ac` run locally by default. See the
  [plug checks](#fans-and-ac) for peer queries.

Use `--remote` to go through the API or `--local` to act directly.
`--local` still enforces the wake subnet and SSH identity checks. Stopping a
remote client with Ctrl-C stops polling. The detached job continues on its Pi.

`--verbose` (`-v`) implies `--remote` and traces requests to stderr.
The `X-F3sctl-Node` header identifies each responding Pi, even on errors.
Because relayd balances requests, [job state](ARCHITECTURE.md#4-two-nodes-one-rack)
can differ between consecutive responses.

```
$ f3sctl -v power status
f3sctl: API base https://f3s.buetow.org/cgi-bin/f3sctl/
  → GET https://f3s.buetow.org/cgi-bin/f3sctl/
  ← 200 from pi0.lan.buetow.org (510ms)
  → GET https://f3s.buetow.org/cgi-bin/f3sctl/status
  ← 200 from pi1.lan.buetow.org (425ms)
```

## Wake hosts and guests

`f3sctl power on` first turns on the fans. If that fails, the wake stops.
Otherwise it sends a magic packet per target and starts guests over SSH as
their hosts come up, retrying `vm-start` as needed. Running guests stay up.
During the wait for all k3s nodes to answer ping or SSH, f3sctl resends
wake packets every two minutes. Once all nodes answer, it unmutes Gogios.

To separate the steps, run these in order.

1. `f3sctl power hosts on` switches on the fans, wakes the power group and
   waits for SSH, retrying silent hosts. It skips explicit guest starts and
   leaves Gogios unchanged. **r2 still autostarts when f3 boots.**
2. `f3sctl power vms on` requires SSH on every power-group host. It starts
   r0 and r1, waits for r0/r1/r2 and unmutes Gogios. This also brings back
   r0 or r1 after a host reboot. A guest start failure here leaves the
   mute in place.

If the node readiness wait expires (`unmute_timeout`, default 20 minutes),
f3sctl attempts to unmute anyway so Gogios can alert on missing nodes.
The wake fails and names those nodes. After an interrupted local run,
check `f3sctl monitoring status` and
clear a remaining mute with `f3sctl monitoring unmute` once the nodes are up.

## Shutdown

`f3sctl power off` and `f3sctl power all off` use the same sequence with
[different targets](#power-targets).

1. Skip targets already down. Unmount NFS on the machine running the job
   (normally a Pi). A stuck mount or failed inspection stops the shutdown.
   Check other clients separately before taking down their NFS server.
2. Inspect the removable `zusb` backup pool on the remaining targets.
   Skip `absent` pools. Where imported, snapshot, export and spin down the
   disk. A failed inspection, unknown status or failed export aborts before
   any host powers off.
3. Mute Gogios. If this fails, shutdown continues and alerts may fire.
4. Stop `devd` and `cron` on the targeted [CARP members](#inventory) to
   prevent failover during shutdown. Keep NFS running for the guests.
   If quiescing fails, shut hosts down one at a time.
5. Stop guests and shut down the non-master hosts in parallel when possible.
   Only after they confirm guest shutdown can the storage master follow.
   **If one cannot confirm, the rest of the batch finishes, the master
   keeps serving NFS and the fans stay on.** Check `devd` and `cron` on
   any CARP member left running and restart them if stopped. Both start
   automatically at boot.
6. Confirm shutdown on hosts that accepted it. A host still answering ICMP
   or SSH after two minutes fails the run. Network silence alone cannot
   rule out a host stuck without networking.
7. Recheck the fan guard. If a power-group host may still be up, a
   successful shutdown can end with `rack fans left ON` and name the hosts
   responsible. See the [timing summary](ARCHITECTURE.md#6-where-time-goes)
   in the job log for slow stages.

The agent sends two SIGTERMs and waits up to `vm_shutdown_timeout` (default
240 s) before SIGKILL. Check etcd on the next boot after a forced stop.
Keep this wait below the host's `rcshutdown_timeout` (300 s). Overrunning
the watchdog can leave a powered-on host in single-user mode without
networking, requiring physical access.

## Cold restart

`f3sctl power all cycle` (API action `all-cycle`) is one job for every f-host.

1. Run the full [shutdown](#shutdown) with `power all off`.
2. Recheck every f-host with the AC guard and cut mains only if all are
   silent. A failed shutdown or inconclusive probe leaves AC untouched.
3. Wait 15 seconds for the supplies to drain, then restore AC. Cancelling
   the job during this wait shortens it and still triggers a restore attempt.
4. Wait another 30 seconds for standby power at the NICs before
   `power all on`.

A failed restore stops the cycle before wake. The error reports the plug's
rechecked state or says it is unknown. Check `f3sctl ac status`, restore
mains with `f3sctl ac on` if needed and run `f3sctl power all on` once AC
is back.

## Fans and AC

| Plug | Read | Switch on | Switch off |
|---|---|---|---|
| Rack fans (shelly1) | `f3sctl fans status` | `f3sctl fans on` | `f3sctl fans off` |
| F-host and JetKVM mains (shelly2) | `f3sctl ac status` | `f3sctl ac on` | `f3sctl ac off` |

Ordinary wakes and shutdowns leave mains alone. Manual `off` commands
check [the hosts served by that plug](#power-targets). Unknown liveness
counts as running. Local commands also check for a power job on this host
and the configured peers, holding the local job lock during the switch.

The local CLI refuses the switch for an unreadable job record, unknown
state, running job without a valid start time, missing key for peer queries
or peer response without valid job state. Check credentials on a 401 and
`peer_job_path` on a 404. An unreachable peer counts as idle.
**Local `--force` bypasses both the host and job checks.**

If a job process has died and the API still reports it running, local
`fans on` and `ac on` remain available with a readable Shelly password.
Omit `--remote` and `--verbose` for this recovery.

## Configuration

The first file found, `~/.config/f3sctl.json` or
`/usr/local/etc/f3sctl.json`, overlays the
[compiled defaults](../internal/config/config.go). The files are never
merged. Without either file, defaults apply. Credentials are still needed
for remote operations, SSH and plug control.

For API access, set `api_url` to `https://f3s.buetow.org/cgi-bin/f3sctl/`
and set `api_key_file` to the client's key file. `F3SCTL_URL` and
`F3SCTL_KEY` override these values. See [API keys](API-KEYS.md) for key
format, installation on both Pis and rotation. Clients send the key in
`X-API-Key`. A key in a URL would appear in request logs.

On a Pi the CGI and CLI can share one file. For each of `ssh_identity`,
`shelly_password_file` and `shelly_ca_file`, the first readable path wins.

```json
{
  "ssh_identity":         ["/var/db/f3sctl/id_ed25519", "~/.ssh/id_ed25519"],
  "shelly_password_file": ["/var/db/f3sctl/shelly_plug", "~/.shelly_plug"],
  "api_key_file":         "/var/db/f3sctl/apikey",
  "state_dir":            "/var/db/f3sctl",
  "peer_nodes":           ["10.20.0.125", "10.20.0.126"]
}
```

`state_dir` holds the local lock, job record and log. Keep `peer_nodes` in
sync with the API nodes so each can check for conflicting jobs. The CGI
derives the peer job path from its own `SCRIPT_NAME` plus `/job`. The
local CLI defaults to `/cgi-bin/f3sctl/job`. Override `peer_job_path`
when the peer's mount differs.

## Inventory

The `inventory` object can override `broadcast`, `shelly_ip` (fans),
`shelly_ac_ip` (mains) and the hosts. See the
[inventory definitions and validation](../internal/inventory/inventory.go)
for addresses and fields.

**An `inventory.hosts` list replaces the entire default list.** Include
addresses, wake MACs and SSH settings as needed for each entry. Omitting
`inventory` or `hosts` or setting either to `null` keeps the defaults.
An empty list is rejected.

- Every `name` must be unique and match `[a-z0-9][a-z0-9_.-]*`. Reserved
  names are `all`, `on`, `off`, `status`, `cycle`, `power`, `fans`, `ac`,
  `hosts` and `vms`.
- Use `role` values `f` (bhyve host), `cluster` (k3s node) or `gateway`
  (Gogios mute). Every f-host must set `standalone` explicitly. At least
  one must set it to `false` so the power group has a member. Only f-hosts
  may set `standalone` or `guest_autostart` to `true`.
- Set `"guest_autostart": true` where vm-bhyve starts the k3s guest at boot.
  **Keep this on f3 when replacing the host list.** The agent's `vm-start`
  targets `rocky`, which on f3 is a different VM that cannot fit in memory
  alongside r2. Stop r2 before using that VM. On f0 and f1 an empty
  `vm_list` leaves guest startup to f3sctl.
- Only f-hosts may hold a CARP `storage` role. Specify exactly one
  `"storage": "master"` (the normal storage VIP holder, shut down last)
  and at most one `"storage": "backup"`. If no roles are assigned, matching
  f-hosts inherit them by name (f0 master and f1 backup). A renamed
  inventory without a master fails validation.

## Shelly HTTPS

Shelly firmware 2.0.0+ supports HTTPS on port 443 once the plug has a server
certificate. The lab uses a private CA. To opt in during migration, add
these settings to the active configuration.

```json
{
  "shelly_https":         true,
  "shelly_ca_file":       ["/usr/local/etc/f3sctl/shelly-ca.pem", "~/.config/f3sctl/shelly-ca.pem"],
  "shelly_http_fallback": true
}
```

The CA file contains the public certificate and is the only trust anchor.
An empty or missing file fails. The plug's IP must match the certificate's
IP SAN. Digest authentication remains required.

`shelly_http_fallback` allows plain HTTP only if the initial connection to
port 443 fails. Certificate, TLS and authentication failures never trigger
fallback. No `Switch.Set` is sent twice by this retry. Disable fallback
when all paths to the plugs allow port 443.

## Building and upgrading

```sh
mage build      # ./f3sctl for this platform
mage test       # unit tests
mage install    # -> ~/bin/f3sctl
mage cross      # netbsd/arm64 and freebsd/amd64 into ./dist
mage publish    # package and upload both to pkgrepo.f3s.buetow.org
```

`mage publish` drives `~/git/conf/packages/Makefile`, which owns the repo
layout and build hosts. The package repository runs on k3s, so keep the
cluster up for updates.

Before updating pi0 and pi1, check `GET /job` on **both** nodes and wait
for active jobs to finish. A child started by an older CGI during an
upgrade, or a manual `job-run`, may lack `F3SCTL_JOB_ID`. Such a child can
perform the action without recording its outcome, leaving the job marked
running until `staleAfterSeconds` expires.
