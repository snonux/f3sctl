# The API contract

[← API client guide](../CLIENT.md)

## 11. Versioning

`properties.apiVersion` is an integer. It changes only on a breaking change.
The current version is **1** and has been since the API's first release: the
server's reorganisation into per-domain surface packages (power, Gogios)
moved only Go code, no response or action shape, so the version never moved
with it. A brief bump to 2 for that same no-op restructure was reverted —
there was nothing on the wire for old clients to trip over. Third-party REST
clients written against v1 keep working unchanged. A client MUST still treat
an `apiVersion` it does not recognise as a stop signal ([§2](discovery.md#2-the-discovery-loop)): the refusal is
there for the day a shape actually changes, so please keep honouring it. If
you pin client and server versions together — the deployment model this
project assumes — you will never see the refusal anyway.

**Stable — a client may rely on these:**

- `rel` names: `self`, `status`, `job`, `describedby`, `up` — plus the
  three section folders `power`, `ac-control` and `gogios` on the root: every
  operation is reachable from what those offer, and a client that renders only
  the root's folders and the read-only resources is rendering the whole API.
  Nested under those folders (not on the root): `fans` and `ac` under AC
  control, `monitoring` and the Gogios drill-downs under Gogios
- action `name`s: `power-on`, `power-off`, `hosts-on`, `vms-on`, `f2-on`, `f2-off`, `fans-on`,
  `fans-off`, `ac-on`, `ac-off`, `monitoring-mute`, `monitoring-unmute`,
  `gogios-cache-clear` — advertised where their section folder puts them
  (host power on `/power`; Shelly plug switches on `/ac-control`; the mute
  pair on `/monitoring` and on the `/gogios` folder; `gogios-cache-clear` on
  the `/gogios` folder), never on the root. `/status` carries the Power and
  AC actions only — the two folders' together — and never the Gogios ones:
  it does not read the gateway mute they are judged on
- `properties` keys on hosts (`name`, `ip`, `ping`, `pingKnown`, `ssh`, `ms`,
  `powerGroup`) and their role class (`f`, `cluster`), fans and ac (`on`,
  `ip`, `error`) and jobs (`action`, `state`, `started`, `finished`, `rc`,
  `node`, `error`)
- job `state` values: `running`, `done`, `failed`
- the `X-API-Key` header and the error envelope

**Not stable — a client must not depend on these:**

- any path or `href` (this is the whole point)
- the order of `links`, `actions`, `entities` or `fields`
- which actions appear (that is state, by design)
- `title` text
- **new** actions, links, entity classes and properties appearing at any time

A machine-readable description of the surface is at the `describedby` link
(`/openapi.json`), generated from the same registry that serves requests. It
groups the operations into sections by tag — **Power** (host wake/shutdown,
status, jobs), **AC** (rack-fan and f-host mains Shelly plugs), and **Gogios**
(alerting: the mute pair and the alert-report browse), with **API** covering
the entry point itself — so a generated reader shows the domains separately.
Each operation's responses say how it completes — `200` with the updated
resource for a synchronous action (the plugs, the mute pair, the cache clear),
`202` with the job entity for a power operation — which error statuses it can
answer with, and any query parameters it reads (`gogios-check`'s required
`name`), all generated from the same route declarations.
It describes what exists in general; the Siren responses describe what is
possible now. When they seem to disagree, the Siren response is the one to
act on.
