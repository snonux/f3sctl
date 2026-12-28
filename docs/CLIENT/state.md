# Reading host and plug status

[← API client guide](../CLIENT.md)

## 4. State: what to show the user

Each host entity in `/status` carries two independent booleans:

| `ping` | `ssh` | State | Suggested display |
|---|---|---|---|
| `true` | `true` | up | "up" |
| `true` | `false` | in transition | "starting…" / "stopping…" |
| `false` | `false` | off, **or hung** | "off" |
| `false` | `true` | up, ICMP filtered | "up" |

The last row is real, not an anomaly: ICMP can be filtered between the prober
and a host while TCP is admitted (the r-nodes' firewall drops echo requests
from the laptop's WireGuard source by design). An accepted connection to sshd
proves the host is powered on and serving, so **a host with `ssh: true` is up,
whatever `ping` and `pingKnown` say**, and the server treats it that way too:
it keeps the fans and AC on, is not offered a wake, and is not confirmed
powered down. The fields are unchanged; only this reading of them is.

If both signals are false, check a third boolean, `pingKnown`.
When it is `false`, the server could not run the ICMP probe — no usable
`ping(8)` where it runs, a probe that could not be started — so `ping: false`
there means "not measured". Show **"unknown"**, never "off". The
server treats it the same way: an unmeasured host keeps the rack fans on. A
server too old to send the field omits it; absent means "the probe ran".

The second row is genuinely directionless: a host answering ICMP with no sshd
is either coming up or going down, and one observation cannot tell which. If a
job is running, `job.properties.action` says which way — use that to pick the
wording. With no job, "in transition" is the honest label.

The third row is genuinely ambiguous and a client should not pretend otherwise.
A host that failed to shut down cleanly ends up in single-user mode: powered
on, no network, and **not wakeable by Wake-on-LAN**, because WoL only wakes a
powered-off NIC. It looks identical to "off" from here.

Each host entity also says which power actions cover it. Its `class` is
`["host", "<role>"]`, where the role is `f` for every f-host (f0–f3, the set
`all-on` / `all-off` act on) and `cluster` for the k3s VMs. The boolean
`powerGroup` is `true` exactly for the hosts `power-on` / `power-off` act on
(f0/f1/f3 by default — see [Two power groups](power.md#two-power-groups)). Both come from the server's
configured inventory: use them rather than matching host names, which will be
wrong the moment the inventory changes.

A `power-on` job re-sends its magic packets every two minutes while k3s
nodes are still down. If they never answer within the unmute budget, the
job fails with `wake incomplete` and names the missing nodes. The server
attempts to unmute Gogios on timeout so the missing nodes can trigger
alerts. Check the [monitoring state](monitoring.md#monitoring-mute).

The job's host map lists f-hosts. A host marked "done" after a magic packet
was sent may still be down. In the default fleet, r0/r1/r2 run on f0/f1/f3,
so a missing r1 points to f1. If the wake fails this way, or a host still
has neither `ping` nor `ssh` minutes after the job completes, tell the user
it may need a physical power cycle.

Overall rack state is best derived as:

- **all off** — every f-host was probed and none has `ping` or `ssh`
- **partially up** — some do
- **up** — every f-host and every cluster host has `ssh` (and `ping`, unless
  ICMP is filtered on the way)

### Plug readings

Show "unknown" if the `fans` entity is missing, carries an error or lacks a
boolean `on` reading. Only an explicit `false` without an error means "off".

The `ac` entity is the same shape for the f-host mains AC plug (shelly2). It
is **independent of power on/off**: a graceful shutdown never cuts AC, and a
wake never restores it. Cutting AC while hosts may still be up is guarded the
same way as `fans-off` (a `force` checkbox while any of f0–f3 may be drawing
power — f2 included, because this plug powers all of them). Treat a hard cut
as last-resort or post-shutdown only. See [confirmation and conflicts](actions.md#6-rendering-fields).

While **any** power job runs, on either node, both plug switches (`fans-on`,
`fans-off`, `ac-on`, `ac-off`) are withheld, like every power action. The
rack-wide jobs switch the fan plug themselves, and `all-cycle` also cuts and
restores AC. A host-only group wake also turns on the fans.
See [Stuck job: recovering the plugs](power.md#stuck-job-recovering-the-plugs) and [peer checks](jobs.md#9-two-nodes-serve-this-api).

### Related readings

- [Two power groups](power.md#two-power-groups) and [split wake](power.md#waking-hosts-and-starting-guests-separately)
- [Monitoring mute](monitoring.md#monitoring-mute) and [Gogios alerting](monitoring.md#gogios-alerting)
- [Job progress](jobs.md#watching-an-operation-advance) and [poll deadlines](jobs.md#poll-deadline)
