# Polling jobs across two API nodes

[← API client guide](../CLIENT.md)

## 5. Actions that take time

`power-on` and `power-off` return **`202 Accepted`** with a `job` entity. The operation
continues in a detached process. During [shutdown](../FLEET.md#shutdown),
non-master hosts can stop guests in parallel after CARP quiesces.
Otherwise they proceed one at a time. The storage master goes last and
stays up if another host cannot confirm guest shutdown.

```
POST {action.href}          -> 202, {"class":["job"], "properties":{"state":"running", ...}}
GET  {job link}             -> poll
```

- Poll the `job` link every **5–15 seconds**. Faster buys nothing: the
  underlying operation moves on a scale of minutes.
- **Check `properties.id` matches the job you started.** Either node may
  answer and [peer checks](#9-two-nodes-serve-this-api) can fail. Ignore a
  different ID or `state: "none"` and keep the original [deadline](#poll-deadline).
- Stop when the matching job reaches `"done"` or `"failed"`.
- Read `properties.rc` (the exit code) and `properties.error` for the reason.

### Watching an operation advance

A running job carries progress, so a client can show what is happening rather
than a spinner:

```json
{ "class": ["job"],
  "properties": {
    "id": "c8fe5f2131c26ed3", "action": "off", "state": "running",
    "step": "shutting down f1, f3 together",
    "updated": "2026-08-08T19:12:41Z",
    "hosts": {
      "f1": {"phase": "confirming", "detail": "accepted; waiting for it to go silent"},
      "f3": {"phase": "confirming", "detail": "accepted; waiting for it to go silent"},
      "f0": {"phase": "pending"}
    } } }
```

- `step` is the stage in prose — safe to display verbatim, not safe to parse.
- `hosts[name].phase` is one of `pending`, `working`, `confirming`, `done`,
  `failed`. `confirming` means the host accepted the shutdown and the server is
  waiting for it to actually stop answering — accepting is not completing.
- `detail` explains the phase when there is something worth saying, most
  usefully on `failed`.
- `updated` is when progress last changed. A job whose `updated` has not moved
  in several minutes is worth surfacing, even while `state` is still
  `"running"` — a host stuck in `confirming` is the signature of one that hung
  and will not wake.

**Show `detail` for a failed host.** Two examples from shutdown confirmation
illustrate why the distinction matters.

- `still answering after 2m0s; likely hung and not wakeable` — the host took
  the shutdown and kept replying. It is heading for "powered on with no
  network", where Wake-on-LAN cannot reach it. This one needs a console or the
  physical button.
- `never answered again, but could not be probed either; power-down
  unconfirmed` — the server could not run its liveness probe. The hosts went
  quiet and very probably powered off exactly as asked; what failed is the
  probe, on the machine serving this API. Nothing about the rack follows from
  it — including the `ping` flags in `/status`, which are the same probe.

Both cases fail the job because the server could not confirm power-down.

All of these are optional and may be absent (an operation that has only just
started, or an older server). Render what is there; do not require any of it.

### Poll deadline

- `staleAfterSeconds` (present whenever a job entity is, i.e. not on the
  `"state":"none"` shape) is **this node's own ceiling**: how long it lets a
  job claim to be running before deciding the process behind it is gone (the
  node rebooted mid-shutdown, say) and marking it `failed` on your behalf,
  with a fabricated `"the process that owned this job is gone (node
  restarted?)"` error. A power cycle runs shutdown and wake in sequence.
  The ceiling therefore adds the worst-case shutdown time (all f-hosts times
  `VMShutdownTimeout` plus one power-down confirmation wait), the wake
  path's `UnmuteTimeout` and a 10-minute buffer. With the defaults that is
  (4 × 4 + 2) + 20 + 10 = **48 minutes** (2,880 seconds).
- Start the poll timer when the POST returns `202`. Use its
  `staleAfterSeconds` plus a minute for polling and network delays, giving
  **49 minutes** by default. A poll for the same job ID can supply a missing
  ceiling or raise it. Keep measuring from the original start time. A peer
  reporting `"state":"none"`, a different job ID or no ceiling leaves the
  deadline unchanged.
- The reference client's `waitForJob` uses a **25-minute** fallback only
  until the accepted job advertises a ceiling. This estimate for older
  servers covers the default 20-minute wake wait plus five minutes of slack
  and can be too short for a full cycle. An explicit `timeoutMs` overrides
  both the advertised ceiling and the fallback.

### Synchronous plug requests

`fans-on` and `fans-off` are **synchronous**: they return `200` with the plug's
state read back from the device. No job, no polling. Same for `ac-on` /
`ac-off`.

`fans-off` and `ac-off` are the slow requests in this API. Before either cuts
the plug it re-probes the hosts on its circuit, and proving that a silent
host really is powered off takes several pings spaced ten seconds apart — so
a request that is about to succeed can take the better part of a minute.
Allow **60 s** for both. (`fans-off` / `ac-off` with `force=true`, and every
other route, answers in the usual few seconds.)

## 9. Two nodes serve this API

relayd load-balances the two Raspberry Pis, pi0 and pi1. Consecutive requests
may land on different nodes. Every response says which one answered, in the
**`X-F3sctl-Node` header** — present on every reply including errors, which
have no entity properties to carry it. Entity bodies also carry
`properties.node`.

Logging that header per request is the single most useful thing a client can do
for its own debuggability; `f3sctl --verbose` exists for exactly this.

What this means:

- **Both nodes probe the same network.** Each returns its own observations
  of the hosts and plugs. Readings can change between requests.
- **Job state is asked for from both nodes and merged.** A `POST` may land on
  pi0; the follow-up `GET /job` on pi1 asks pi0 for its job before answering,
  so it reports the same job pi0 would -- a running job always wins over a
  merely finished one, and otherwise whichever job started more recently
  does. This costs one extra, short (3s-bounded) request behind the scenes;
  it is not visible on the wire as anything but `GET /job` taking slightly
  longer when it has to happen.

That merge is best-effort, not a guarantee: **when a node cannot reach its
peer at all** — the peer is down, or the LAN path between the two Pis is cut,
as opposed to relayd merely routing a request to one or the other — `GET
/job` falls back to answering from local state alone, which may be
`state: "none"` or an older job than the one you started. Follow [§5](#5-actions-that-take-time)
and wait for a terminal state with the accepted job ID. Use the
[host readings](state.md) to check the physical outcome separately.
A host can stop answering without actually powering off.
