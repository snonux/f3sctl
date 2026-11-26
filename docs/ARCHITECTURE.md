# f3sctl architecture

One binary, three modes, one engine. This document is the map; the reasoning
for any individual decision lives in the doc comment of the code that makes it,
which is where it can be kept honest.

- Writing a client: [`CLIENT.md`](CLIENT.md) (normative) and
  [`client-reference.js`](client-reference.js).
- What `power off` does, step by step: the README's "What `power off` actually
  does".

---

## 1. One binary, three modes

```mermaid
flowchart LR
    subgraph earth["earth / laptop"]
        CLI["f3sctl CLI"]
    end
    subgraph pis["pi0 + pi1 — NetBSD"]
        CGI["f3sctl CGI<br/><i>GATEWAY_INTERFACE set</i>"]
        JOB["detached job child<br/><i>f3sctl power all off</i>"]
    end
    subgraph fhosts["f0 – f3 — FreeBSD"]
        AGENT["f3sctl agent<br/><i>ForceCommand, 5 verbs</i>"]
    end

    CLI -->|"HTTPS + X-API-Key"| RELAYD["relayd on the<br/>OpenBSD frontends"]
    RELAYD --> CGI
    CGI -->|"spawns, 202 Accepted"| JOB
    JOB -->|"SSH, one bare verb"| AGENT
    CLI -.->|"local only: WoL, ICMP, Shelly"| SHELLY["Shelly plug<br/>rack fans"]
    JOB --> SHELLY

    style CLI fill:#e8f0fe,stroke:#4285f4
    style CGI fill:#e8f0fe,stroke:#4285f4
    style AGENT fill:#e8f0fe,stroke:#4285f4
```

| Mode | Selected by | Runs on | Does |
|---|---|---|---|
| CLI | default | earth, pi0, pi1 | Everything, routing shutdowns through the API |
| CGI | `GATEWAY_INTERFACE` is set | pi0, pi1 (bozohttpd) | Serves the Siren API; spawns jobs |
| agent | `f3sctl agent` | f0–f3 | Five allowlisted verbs, nothing else |

**Shutdowns always go through the API**, from anywhere — only pi0/pi1 hold the
restricted SSH key, so routing through the API is what makes the same command
work from a laptop. Waking, status and the fan plug stay local: a magic packet
is an unprivileged broadcast any host on the lab LAN (10.20.0.0/24) may send,
which also leaves a way to wake the rack when the API itself is down. It is not
routed, so the CLI checks the local interfaces first (`cli.routeOffLANWake`):
with none on the inventory broadcast's subnet (a laptop on the Wi-Fi,
10.30.0.0/24) the wake goes through the API when its URL and a key are
configured, and is refused otherwise. Under `--local` it is always refused off
the lab LAN (no packet is sent), since the API is not an option then. The Pis
are on 10.20.0.0/24 and wake locally as before, including the API's own job
child, which runs with `--local`.

The OpenBSD gateways deliberately run **no** f3sctl: they only ever needed to
set and clear the Gogios mute marker, which a standalone script does behind the
same forced-command arrangement.

---

## 2. Packages

```mermaid
flowchart TD
    MAIN["cmd/f3sctl<br/>mode selection"]

    MAIN --> CLI["internal/cli<br/>flags, routing, output"]
    MAIN --> API["internal/httpapi<br/>composition root"]
    MAIN --> AGENT["internal/agent<br/>verb allowlist, doas re-entry"]

    subgraph SURFACES["REST surfaces — the API, split by domain"]
        CONTRACT["internal/httpapi/contract<br/>Route · State · Request · Siren types"]
        GOGIOSAPI["internal/httpapi/gogiosapi<br/>/monitoring mute · /gogios report browse"]
        POWERAPI["internal/httpapi/powerapi<br/>status · job · fans · power on/off"]
    end

    API -->|"routes table, serve()"| CONTRACT
    GOGIOSAPI --> CONTRACT
    POWERAPI --> CONTRACT
    API -->|"assembles"| GOGIOSAPI
    API -->|"assembles"| POWERAPI

    CLI --> CLIENT["internal/client<br/>hypermedia client"]
    CLIENT -->|HTTPS| API
    API --> COORD["internal/coordination<br/>job lock, peer check, spawn"]
    CLI -->|"plug guard"| JOBCOORD["internal/jobcoord<br/>Manager + PeerSet from config"]
    API --> JOBCOORD
    JOBCOORD --> COORD
    COORD --> POWER
    CLI --> POWER["internal/power<br/><b>the engine</b>"]
    POWERAPI -->|"Engine · Jobs · Peers<br/>(slices of the real ones)"| POWER
    POWER --> INV["internal/inventory<br/>hosts, groups, order"]
    POWER --> CFG["internal/config"]
    POWER --> BACK["backends.go<br/>PowerBackend · ProbeBackend<br/>FansBackend · NFSChecker · ZusbChecker"]
    BACK --> SSH["ssh(1) → agent verbs"]
    BACK --> PING["ping(8)"]
    BACK --> HTTP["Shelly HTTP RPC"]
    GOGIOSAPI -->|"Monitor slice"| REPORT["internal/gogios<br/>alert report fetch + cache<br/>gateway mute (Monitor)"]
    POWER -->|"mute · un-mute · wait<br/>(gogiosMonitor slice)"| REPORT

    CLI --> PRES["internal/presenter<br/>shared status table"]
    CLIENT --> PRES
    PRES --> STATUS["internal/status<br/>HostStatus · FansState · ACState"]
    CLIENT --> STATUS
    POWER --> STATUS

    style POWER fill:#fce8e6,stroke:#ea4335,stroke-width:2px
    style BACK fill:#fef7e0,stroke:#fbbc04
    style SURFACES fill:#e6f4ea,stroke:#34a853
    style MAIN fill:#e8f0fe,stroke:#4285f4
```

Two shapes are worth noticing.

**`internal/power` is the single implementation of what "power off" means.**
Both the CLI and the API drive it, so the two cannot disagree — the API
literally runs `f3sctl power all off` as a detached child.

**`internal/presenter` is shared by the local and remote paths** so the status
table cannot drift between `--local` and `--remote`.

**`internal/status` is the vocabulary, not the engine.** The host, fan and AC
status values live in a leaf package that the engine produces and the
presenter and remote client consume, so neither of those depends on
`internal/power` (`TestConsumersDoNotImportTheEngine` pins it). The engine
keeps its own names for them as aliases (`power.HostStatus` and so on) and
keeps every decision made from them, such as the fan guards.

**The REST surface is split the same way the API's concerns are.**
`internal/httpapi` is only the composition root: CGI parsing, auth, Siren
rendering, the route table assembly and the two root resources. Everything a
client actually talks about lives in a per-domain surface package next to it,
each declaring its routes next to the handlers that serve them:
`internal/httpapi/powerapi` (status, job, fans, power on/off and the `/power`
section folder) and `internal/httpapi/gogiosapi` (the mute concern and the
alert-report browse, gathered behind the `/gogios` section folder). The
folders are the wire half of that split: the root is a folder index carrying
no actions, each surface offers its operations in one browsable place, and
both are rendered from the same section-stamped route table that tags the
OpenAPI document. The shared vocabulary both speak — `contract.Route`,
`State`, `Request`, the Siren entity types — lives in
`internal/httpapi/contract`, which depends on neither side. The surfaces
reach the engine only through narrow interfaces (`Engine`, `Jobs`, `Peers`,
`Monitor`), so a surface can be declared, tested and served without a real
engine behind it — the same seam discipline `backends.go` gives the engine
itself.

Everything the engine does to the outside world goes through the interfaces in
`backends.go`. That is what lets the whole shutdown sequence — ordering,
refusals, the fan guard — be tested against fakes, with no SSH key, no Shelly
plug and no packets on the wire.

---

## 3. A shutdown, end to end

```mermaid
sequenceDiagram
    autonumber
    participant U as CLI / watchapp
    participant C as CGI (pi0 or pi1)
    participant J as job child
    participant F as f-hosts
    participant G as k3s guests

    U->>C: POST /power/all/off
    C->>C: local flock + ask the peer node
    C-->>U: 202 Accepted { job id }
    C->>J: spawn detached

    J->>J: pre-flight — local NFS, zusb, Gogios mute
    Note over J: everything that can refuse has refused by here

    J->>F: carp-quiesce on f0 + f1
    Note over F: devd + cron stopped —<br/>no failover can start NFS mid-shutdown

    par batch, in parallel
        J->>F: poweroff f1
        J->>F: poweroff f2
        J->>F: poweroff f3
    end
    F->>G: SIGTERM guests, bounded wait, then SIGKILL
    Note over G: guests drain their NFS mounts<br/>(k3s-nfs-drain, conf.git)

    J->>F: poweroff f0 — storage master last
    Note over J,F: its NFS export served the<br/>other hosts' guests until now

    loop until silent or 2 min
        U->>C: GET /job (poll, match id)
        J->>F: ICMP + sshd — 3 consecutive misses of both = down
    end

    J->>J: rack idle? → fans off
    J-->>C: rc, error, timing summary → job.log
```

Two orderings carry the whole safety argument, and they are independent:

- **CARP is quiesced first.** A host that receives the storage VIP while
  shutting down runs `carpcontrol.sh`, which starts NFS on a machine seconds
  from powering off — that is what stranded f1 on 2026-08-08, powered on, off
  the network and not wakeable by Wake-on-LAN. Stopping `devd` and `cron` on
  the pair removes the hazard, which is what makes the batch safe to run in
  parallel. Both daemons come back by themselves at the next boot.
- **The storage master still goes last**, for a reason that has nothing to do
  with CARP: the other hosts' k3s guests mount their PVs from the VIP over NFS
  and are still writing while they stop. `PowerOff` returns only once a host's
  guests have stopped, which makes "the batch has finished" exactly the
  condition f0 waits for.

Which hosts are the pair is inventory data, not host names: the f-host with
`"storage": "master"` goes last, and it and the `"storage": "backup"` host are
the ones quiesced (f0 and f1 by default; see `inventory.Host.Storage`).

If the quiesce fails on either member, the run falls back to the old
one-at-a-time order rather than risking the wedge.

---

## 4. Two nodes, one rack

```mermaid
flowchart LR
    W["watchapp / CLI"] --> R["relayd"]
    R --> P0["pi0<br/>flock · job.json · job.log"]
    R --> P1["pi1<br/>flock · job.json · job.log"]
    P0 <-->|"peer check<br/>before starting a job"| P1
    P0 --> RACK["f0 – f3"]
    P1 --> RACK
```

relayd load-balances the two Pis, and this is the single most common source of
client confusion:

- **Host and fan state are authoritative from either node** — both probe the
  same network.
- **Job state is local to the node that ran the job.** A `POST` may land on pi0
  and the follow-up `GET /job` on pi1, which holds a *different* job, quite
  possibly an old failed one. Every response carries `X-F3sctl-Node`, and job
  entities carry an `id`: **match it, or you will report healthy shutdowns as
  failures.**

The job lock is a local flock, which serialises only what reaches one node — so
before starting, each node asks its peer whether it is mid-job. That is not a
distributed lock and cannot be (the only shared storage is NFS from the cluster
being switched off), but it turns the race window from seconds into one HTTP
round trip.

Within a node, `job.json` has one owner at a time. `Start` writes it under the
flock and passes the new job's ID to the detached child (`F3SCTL_JOB_ID`); the
child's progress and completion writes take the same flock (with a bounded
wait) and are dropped if `job.json` now records a different ID. That matters
once a hung child outlives the staleness ceiling: its job reads as failed, a
new job may start, and the old child must not overwrite it when it finally
returns.

The local `f3sctl fans off` and `ac off` stay out of a job's way with the
same pieces, built from config by `internal/jobcoord` exactly as the API and
the job child build theirs: they ask the API nodes (`PeerSet.RunningJob`),
then run the plug write inside `Manager.WhileIdle`, which refuses while
`job.json` records a running job and holds the flock across the write, so a
`Start` in that moment is refused rather than cycling the rack under a plug
being switched. Both fail closed where the API's own check fails open: a
node that answers without a job (a wrong key's 401) or a `job.json` that
cannot be read refuses; only an unreachable node counts as idle. `fans on`
and `ac on` are not gated: they are the recovery path for a job whose process
died.

---

## 5. Security boundary

The API host reaches the f-hosts with a key that can do exactly one thing:

```mermaid
flowchart LR
    K["restricted key<br/>on pi0/pi1"] -->|"from=pi0,pi1"| SSHD["sshd on f0-f3"]
    SSHD -->|"ForceCommand"| A["f3sctl agent"]
    A -->|"one bare word"| V{"allowlist"}
    V --> P1["probe"]
    V --> Z1["zusb-status"]
    V --> Z2["zusb-unload *"]
    V --> C1["carp-quiesce *"]
    V --> P2["poweroff *"]
    V --> VS["vm-start *"]
    V -.->|"anything else"| X["refused"]
    style X fill:#fce8e6,stroke:#ea4335
```

`*` needs root, and re-enters the binary through `doas` with an exact-argv
rule per verb — never a general grant. The account is unprivileged, its
`authorized_keys` lives in a root-owned path outside its home so it cannot
re-authorise itself, and `ForceCommand` in `sshd_config` overrides whatever the
key file says. A request must be exactly one word from the list: no arguments,
nothing interpolated, nothing reaching a shell.

On pi0/pi1 the CGI needs **no** privilege escalation at all — Wake-on-LAN is an
unprivileged broadcast, ICMP comes from the setuid `ping`, and the SSH calls
use an explicit identity.

---

## 6. Where time goes

Every run ends with a timing summary in the job log, because "why did that take
so long" was otherwise unanswerable — the log said what happened, never how
long any of it took. A real `all-off`, v0.5.1:

```
Timing (total 3m11s):
  pre-flight checks         4s
  shutdown f3               7s
  shutdown f2              47s
  shutdown f1              47s
  shutdown batch           47s
  shutdown f0              48s
  confirm power-down      1m4s   <- longest
  rack fans                26s
```

That summary is what identified the real bottleneck when the rack still took
ten minutes: not the tool, but two k3s guests burning the full 240 s
`vm_shutdown_timeout` and being SIGKILLed, because their NFS transport
(stunnel) was stopped one second into the guest's shutdown while sixty
containers were still writing to `hard` NFS mounts. The fix is guest-side
(`k3s-nfs-drain` in `conf.git`); the host-side parallelism above was worth
little until it landed.
