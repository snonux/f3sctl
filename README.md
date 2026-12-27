# f3sctl

Control tool for the [f3s homelab](https://f3s.buetow.org): powers the FreeBSD
bhyve hosts `f0`–`f3` on and off, reports their state, switches the rack fans,
and (separately) cuts or restores f-host mains AC — from a shell, or over an
API a watch app can drive.

It replaces the `wol-f3s` bash script.

```sh
f3sctl power status          # probe f0-f3 and the k3s nodes
f3sctl power on              # fans on, wake f0/f1/f3, start r0/r1/r2, un-mute Gogios
f3sctl power hosts on        # wake f0/f1/f3 only: k3s guests off, Gogios muted
f3sctl power vms on          # then start r0/r1/r2 and un-mute Gogios
f3sctl power off             # export zusb, mute Gogios, stop guests, power off
                             # fans off too, but only once f0/f1/f3 are silent
                             # — f2 is out of the rack (see below) and not cooled by
                             # this plug, so it plays no part in the guard
f3sctl power f1 on|off       # any single host: f0, f1, f2 or f3 (f0/f1: with its guest)
f3sctl power all cycle       # cold-cycle f0-f3: all off, AC off, AC on, all on
f3sctl fans status|on|off    # the rack-fan Shelly plug on its own
f3sctl ac status|on|off      # f-host mains AC (shelly2); independent of power on/off
```

`fans off` and `ac off` refuse while a host they serve may still be up, and
while a power job is running: in this host's own job state (`state_dir`) or
on any API node in `peer_nodes`, asked with the API key (`F3SCTL_KEY` or
`api_key_file`) the way the API asks its peer. The rack-wide jobs switch the
fan plug themselves and `power all cycle` cuts and restores AC, so a manual
switch mid-job would race them. The switch runs holding this host's job
lock, so no job can start on it meanwhile. An unreadable record, an unknown
job state or a running job without a valid start time blocks the switch.
The CLI also refuses if it lacks an API key to ask the nodes or a node
answers without reporting its job state (a 401 for a wrong key or a 404
for a wrong `peer_job_path`). An unreachable node still counts as idle,
so one dead Pi does not lock the plugs. `--force` skips all
of it. `fans on` and `ac on` are never gated: they are the way out when a
job's process died and its state still reads "running".

**Shutdowns always go through the API**, from anywhere including a Pi. Only
pi0/pi1 can actually perform one — the restricted SSH key is pinned to them —
so routing through the API is what makes the same command work on a laptop.
Waking, status and the fan/AC plugs stay local: a magic packet is an unprivileged
broadcast any host on the lab LAN (10.20.0.0/24) may send, which also leaves a
way to wake the rack when the API itself is unreachable. A magic packet is not
routed, so a wake from a host with no interface on the inventory broadcast's
subnet (a laptop on the Wi-Fi, 10.30.0.0/24, even with wg2 up) goes through the
API automatically when the API is configured (`api_url` or `F3SCTL_URL`, and a
key in `F3SCTL_KEY` or `api_key_file`), and is refused otherwise, saying to use `--remote` or run from
the lab LAN; it no longer sends a packet nobody receives and reports success.
Under `--local` such a wake is refused even when the API is configured, with no
packet sent (drop `--local` to use the API). The Pis are on the lab
LAN, so `--local` there, and the API's own job, wake as before.

The k3s guests are the exception: f0/f1 no longer autostart r0/r1, and
a wake starts them over SSH with the pinned key (see "What `power on` does").
So where no such key is readable (a laptop), every wake that starts guests
(`power on`, `power all on`, `power f0|f1 on`) goes through the API when it
is configured, and `power vms on` always does, like a shutdown. Under
`--local` without the key such a wake is refused before anything is switched.
`power hosts on` and `power f2|f3 on` start no guest and stay local as before,
which is still the way to wake the rack when the API is unreachable.
`--remote` forces the API for everything.

Add `--verbose` to trace every API call:

```
$ f3sctl -v power status
f3sctl: API base https://f3s.buetow.org/cgi-bin/f3sctl/
  → GET https://f3s.buetow.org/cgi-bin/f3sctl/
  ← 200 from pi0.lan.buetow.org (510ms)
  → GET https://f3s.buetow.org/cgi-bin/f3sctl/status
  ← 200 from pi1.lan.buetow.org (425ms)
```

That trace answers a question nothing else can: **which node served each
request**. relayd load-balances pi0 and pi1, so consecutive calls land on
different machines — which is exactly why a job started on one may be invisible
from the other. Every response carries an `X-F3sctl-Node` header, errors
included.

`f3sctl` never powers a Raspberry Pi. `pi0`/`pi1` are where it runs, and
powering them off would remove the only way to power anything back on.

## One binary, three modes

| Mode | Selected by | Runs on |
|---|---|---|
| CLI | default | earth, pi0, pi1 |
| CGI | `GATEWAY_INTERFACE` is set | pi0, pi1 (under bozohttpd) |
| agent | `f3sctl agent` | f0–f3 |

f3sctl is deliberately **not** installed on the OpenBSD gateways. They only
ever needed to set and clear the Gogios mute marker, and putting a whole
homelab power tool on the two internet-facing hosts to touch one file is more
surface than that deserves. They run the standalone `f3s-gogios-mute` script
(in the `conf` repo) behind the same forced-command arrangement, speaking the
same bare verbs.

Keeping them in one binary is deliberate: a subsystem added to the route
registry gains a CLI verb and an HTTP route at once, and the API can never
disagree with the CLI about what "power off" means — the API literally runs
`f3sctl power off` as a detached child.

## What `power off` actually does

Ordered so that everything which can refuse does so *before* anything
irreversible happens:

1. **Unmount local NFS** — abort if anything is stuck. The exports come from
   the CARP VIP on f0/f1; powering those off under a live mount hangs the
   client and loses writes in flight.
2. **Export `zusb` where it is imported** — the removable backup pool gets its
   snapshot, clean export and disk spin-down instead of having USB power cut
   from under it. Hosts that report `absent` skip the export. If inspection
   fails, a host returns an unknown status, or export fails, shutdown stops
   before any host powers off.
3. **Mute Gogios** — so a deliberate shutdown does not page.
4. **Stop the CARP failover daemons** — `devd` and `cron` on the storage
   pair (`f0` and `f1` by default; see `"storage"` under Configuration),
   so nothing reacts to a host receiving the storage VIP while it is shutting
   down, and f0's minutely auto-failback stops promoting. (Stopping the
   daemons, rather than `carp auto-failback disable`, because that command's
   block file lives on the NFS dataset and would outlive the reboot.) A host
   that takes the VIP runs `carpcontrol.sh`,
   which starts NFS on a machine that is seconds from powering off; that is
   what wedged f1 on 2026-08-08 — powered on, off the network, and unwakeable.
   The NFS daemons themselves are deliberately left running: the guests
   elsewhere are still writing to that export while they stop.
5. **Stop guests, then power off** — every host except the storage master
   **in parallel**, then the master on its own. Stopping those daemons is what makes
   the batch safe; the master still goes last for an unrelated reason, namely
   that the other hosts' guests mount their PVs from the VIP over NFS and are
   still using them while they stop. If those daemons could *not* be stopped, the run
   falls back to the old one-at-a-time order. Guests get two SIGTERMs and
   240 s, then SIGKILL. That bound must stay below the hosts'
   `rcshutdown_timeout` (300 s): if `rc.shutdown` overruns its watchdog, init
   drops the host to single-user *still powered on with no network*, and
   Wake-on-LAN cannot wake a NIC that never powered down. Recovering from that
   needs physical access.

   If a host fails to confirm that its guests stopped, the other hosts in
   the batch still finish shutdown. The storage master stays up to serve NFS,
   and the fans stay on. Check `devd` and `cron` on any CARP member left
   running and restart them if stopped. Both start automatically at boot.
6. **Confirm they actually went down** — accepting a shutdown is not the same
   as completing one. Any host still answering ICMP or SSH after two minutes is
   reported as a failure, because it is powered on, off the network, and
   Wake-on-LAN will not wake it.
7. **Fans off** — only once f0/f1/f3 are genuinely down. The plug does not
   cool f2, so a running f2 does not keep the fans on.

Every shutdown ends with a timing summary — each stage and each host, longest
called out — so "why did that take so long" is a question the log answers.

## What `power on` does

Fans on, one magic packet per host, then the k3s guests are started and a
wait (`unmute_timeout`) for r0/r1/r2 to answer (ping or SSH) before Gogios is
un-muted.

The k3s hosts f0/f1 **do not autostart their guest**: their rc.conf has an
empty `vm_list`, so a host boots with r0/r1 off, whoever powered it on.
f3sctl starts the guest itself, with the agent's `vm-start` verb, as soon as
each host's sshd answers (it retries until the host is up, and does nothing
when the guest is already running). `power fN on` does the same for one host.
f3 is the exception (`"guest_autostart": true`): vm-bhyve starts r2 there at boot
and f3sctl never sends f3 `vm-start`, because that verb starts the guest called
`rocky`, which on f3 is an unrelated VM (rocky.lan; to use it, stop r2 on f3 first,
the two do not fit into memory together). So `power hosts on` leaves r0 and r1 off
but not r2.

**f2 was removed from the cluster on 2026-12-25 due to a hardware defect.** Its
guest r2 moved to f3, which took its place. f2 stays in the inventory as a
`standalone` host, so `power f2 ...` and `power all ...` still reach it, but it
runs no guest and nothing depends on it.

Because `vm-start` runs over SSH with the key pinned to pi0/pi1, a wake that
starts guests is done where that key is. On earth, with no key, `power on`
goes through the API (like a shutdown), and `--local power on` is refused before
anything is switched. `power hosts on` needs no key.

To bring the cluster's hosts up **without Kubernetes**, `power hosts on`
switches the fans on, wakes f0/f1/f3 and waits until each answers SSH,
re-sending the packets meanwhile. It starts no guest and leaves Gogios muted,
since un-muting would page for r0/r1, which are down on purpose. Later,
`power vms on` starts r0 and r1 (it refuses unless all three hosts
answer SSH), waits for r0/r1/r2 and un-mutes Gogios. A manual reboot of a k3s
host also leaves its guest off; `power vms on` brings it back.

While the wake waits and any node is still down, the magic packets are re-sent every two minutes: a NIC can ignore the
first one (f1 did on 2026-09-25 and stayed off for seven hours). If the wait
runs out, Gogios is un-muted **anyway** and the wake fails naming the missing
nodes, so a host that never came back pages instead of hiding behind the mute.
A local run killed mid-wait leaves the mute in place; clear it with
`f3sctl monitoring unmute`.

## What `power all cycle` does

A cold restart of every f-host, for when a warm reboot is not enough (a wedged
NIC, a board that stopped honouring Wake-on-LAN). One job, four steps:

1. **`power all off`** — the whole sequence above, f2 included.
2. **Cut f-host AC** (shelly2) — only once every f-host is confirmed dark by
   the same strict probe the `ac off` guard uses. A shutdown that failed, or a
   host still answering, stops the run here with AC untouched.
3. **Restore AC** after 15 s, so the supplies genuinely drain. This happens
   even if the run is interrupted during the wait: a rack without mains is the
   one state nothing remote can recover from.
4. **`power all on`** after a further 30 s, so the NICs are back on standby
   power before the magic packets go out.

Like every shutdown it goes through the API, and it is offered as the
`all-cycle` action.

## The API

Self-describing hypermedia (Siren) served by bozohttpd on pi0/pi1, reachable at
`https://f3s.buetow.org/cgi-bin/f3sctl/`. A client hard-codes the base URL and
an API key; everything else it discovers.

Actions are advertised **only when they are currently possible** — no
`power-on` when everything is already up, nothing at all while a job is
running, and a confirmation field on `fans-off` only while a host is still
drawing power. A client renders what it is handed and never encodes a rule of
its own.

**How it fits together: [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md)** — the
three modes, the packages, a shutdown end to end, and the two-node story.

**Writing a client: [`docs/CLIENT.md`](docs/CLIENT.md)**, with a dependency-free
reference implementation in [`docs/client-reference.js`](docs/client-reference.js).

**Managing API keys: [`docs/API-KEYS.md`](docs/API-KEYS.md)** — generating,
adding, listing, removing and rotating the keys the server accepts.

Authentication is an `X-API-Key` header, compared in constant time. It is never
accepted in the query string — bozohttpd logs request URIs to syslog and relayd
logs connections, so a key in a URL would be written to two logs on three
machines.

The key file (`api_key_file`) may list **several accepted keys, one per line**.
Issuing a new client its own key is then a matter of appending a line on each
API node (pi0 *and* pi1 — the key file must match on both, since relayd
load-balances them); revoking one is deleting its line. Blank lines and
`#`-comment lines are ignored, so each key can be labelled with the client it
belongs to. The file is re-read on every request, so neither change needs a
restart. A single-line file behaves exactly as before.

## Security model

The API host reaches the f-hosts over SSH with a key that can do exactly one
thing. On every target:

- a dedicated unprivileged **`f3sctl` user**, whose `authorized_keys` lives in
  a root-owned path outside its home so the account cannot re-authorise itself;
- `from="…"` pinning the key to pi0/pi1, on both their LAN and WireGuard
  addresses;
- `ForceCommand /usr/local/bin/f3sctl agent` in `sshd_config`, which overrides
  whatever the key file says — the restriction is root-owned daemon config, not
  a key option;
- an allowlist of six single-word verbs, none of which takes an argument, so
  there is nothing a key holder can vary;
- `doas` rules keyed to exact argv for the five verbs that need root
  (`vm-start` is sent to f0/f1 only).

On pi0/pi1 the CGI needs **no** privilege escalation at all: Wake-on-LAN is an
unprivileged UDP broadcast, ICMP comes from the setuid `/sbin/ping`, and the
SSH calls use an explicit identity. Nothing runs as root.

## Building

Uses [mage](https://magefile.org).

```sh
mage build      # ./f3sctl for this platform
mage test       # unit tests
mage install    # -> ~/bin/f3sctl
mage cross      # netbsd/arm64 and freebsd/amd64 into ./dist
mage publish    # package and upload both to pkgrepo.f3s.buetow.org
```

`mage publish` drives `~/git/conf/packages/Makefile`, which is shared with
gogios and dtail and owns the repo layout and build hosts. Note that
`pkgrepo.f3s.buetow.org` is served *from the k3s cluster*, so installing or
updating f3sctl needs the cluster up — you cannot update the tool while the
thing it powers on is off.

Update pi0/pi1 while **no power job is running** on them (the API's `GET /job`
says so). A job child records its outcome only against the job ID the API
hands it in `F3SCTL_JOB_ID`, so a stale-but-alive child can never overwrite a
newer job. A child that an older CGI binary spawns mid-upgrade, or a `job-run`
started by hand, has no ID: it still performs the action but records nothing,
and the API keeps reporting the job as `running` until the staleness ceiling
(`staleAfterSeconds`) marks it failed.

## Configuration

Compiled-in defaults, overlaid by `/usr/local/etc/f3sctl.json` if present, so
the tool works with no configuration at all. Path settings are lists and the
first readable entry wins, which lets one shipped config serve both the
`_httpd` CGI and a human running the CLI on the same Pi.

```json
{
  "ssh_identity":         ["/var/db/f3sctl/id_ed25519", "~/.ssh/id_ed25519"],
  "shelly_password_file": ["/var/db/f3sctl/shelly_plug", "~/.shelly_plug"],
  "api_key_file":         "/var/db/f3sctl/apikey",
  "state_dir":            "/var/db/f3sctl",
  "peer_nodes":           ["10.20.0.125", "10.20.0.126"]
}
```

Host inventory (IPs, MACs, the broadcast address, the Shelly plug) lives in
`internal/inventory` and can be overridden by the same file. An
`inventory.hosts` list replaces the compiled-in one wholesale, and every
`"role": "f"` host in it must say `"standalone": true` or `false` explicitly:
the f-host that is not part of the k3s cluster (f2 by default) is standalone,
which keeps it out of a bare `power on|off` and the fan guard while
`power all` still includes it. A missing key is an error rather than a
default, so an older config cannot quietly pull f2 into `power off`. The list
must also be non-empty, give every host a unique name that is a simple
lower-case token (`[a-z0-9][a-z0-9_.-]*`, and none of the reserved words
`all`, `on`, `off`, `status`, `cycle`, `power`, `fans`, `ac`, which are
already command, route or action words), use only the roles `f`, `cluster` and `gateway`, and keep at
least one f-host with `"standalone": false` (otherwise the power group would
be empty). Only
f-hosts may set `"standalone": true`; elsewhere the key may be `false` or
absent.
`"hosts": null` (or `"inventory": null`) keeps the compiled-in hosts;
`"hosts": []` is rejected.

The CARP storage pair is data too: an f-host may say `"storage": "master"`
(the host that normally holds the storage VIP, powered off last) or
`"storage": "backup"` (the other half of the pair). Those two hosts are the
ones whose failover daemons a shutdown stops first. A configured list needs
exactly one master and at most one backup, and only f-hosts may carry the
key. A list that names no storage role at all inherits the compiled-in pair
by name (f0 master, f1 backup), so a config written before the key existed
keeps working -- but a renamed rack without the key is rejected rather than
shut down with its storage master in the middle of the batch.

`peer_nodes` are the API's own other CGI nodes (pi0 and pi1) that
`internal/coordination.PeerSet` asks "are you mid-job?" before starting one,
so that relayd load-balancing two clicks apart can't start two conflicting
jobs. Readdressing a Pi, adding a third API node, or moving the API elsewhere
is therefore a config edit here, not a rebuild.

The URL path used for that check (`peer_job_path`) is left out of the example
above on purpose: by default it is derived from this node's own SCRIPT_NAME
plus its own `/job` route, on the assumption that both peers are mounted the
same way -- so remounting the CGI script (changing SCRIPT_NAME) keeps every
href *and* the peer check in sync automatically. Set `peer_job_path`
explicitly only if the two peers are genuinely mounted differently.

### Shelly HTTPS

The Shelly plugs (firmware 2.0.0+) serve native HTTPS on port 443 once a
server certificate is installed; f3s issues those from a private CA. HTTPS is
opt-in:

```json
{
  "shelly_https":         true,
  "shelly_ca_file":       ["/usr/local/etc/f3sctl/shelly-ca.pem", "~/.config/f3sctl/shelly-ca.pem"],
  "shelly_http_fallback": true
}
```

- The CA file (public certificate, no key) is the **only** trust anchor: the
  system roots are not used, the certificate's IP SAN must match the plug's
  address, and verification is never skipped. A missing or empty CA file is
  an error.
- Digest auth is unchanged and still required over HTTPS.
- `shelly_http_fallback` retries over plain HTTP **only** when port 443 could
  not be dialled at all (refused, filtered, unreachable). A certificate, TLS or
  auth failure never falls back, and nothing reached the plug before a
  fallback, so a `Switch.Set` is never sent twice. It is a migration aid;
  turn it off once every path to the plugs allows 443.
