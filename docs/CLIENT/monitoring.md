# Monitoring and alert reports

[← API client guide](../CLIENT.md)

Part of [§4. State](state.md#4-state-what-to-show-the-user).

## Monitoring mute

Follow the root's `gogios` link, then that folder's `monitoring` link (the
root does not link `/monitoring` itself). It reports whether Gogios alerting
is suppressed, as a top-level `muted` plus one entity per gateway:

```json
{ "class": ["monitoring"],
  "properties": {"muted": true, "node": "pi0"},
  "entities": [
    {"class":["gateway"], "properties":{"name":"blowfish",   "muted":true}},
    {"class":["gateway"], "properties":{"name":"fishfinger", "muted":true}}
  ],
  "actions": [{"name":"monitoring-unmute", "method":"POST",
               "href":"/cgi-bin/f3sctl/monitoring/unmute"}] }
```

A gateway entity carrying `error` instead of `muted` is unreachable. As with
the fan plug, that is **not** the same as "alerting is fine" — show it as
unknown, because the failure mode being guarded against here is believing you
are monitored when you are not.

This resource is **not** folded into `/status`, and that is deliberate: reading
it costs the server an SSH round trip to each gateway, so a watchface polling
status every few seconds must not drag it along. Fetch it when the user asks,
or on a slow timer.

Treat `muted: true` while the fleet is up as a **warning worth surfacing**. It
means a shutdown muted alerting and the un-mute never completed — the fleet is
running with nobody watching it. The top-level `muted` is true when **any**
gateway is muted, so read the gateway entities for the detail.

The two actions are judged per gateway. `monitoring-unmute` is offered while
any gateway **answered** muted. `monitoring-mute` is offered unless every
gateway answered muted — an unreachable gateway is not known to be muted, so
it earns the mute (which is idempotent) but never the un-mute. A uniform,
readable state gets exactly one of them. A **partial** state gets **both**:
one gateway muted and the other alerting or unreachable. Either operation can
leave it partial, because each runs on every gateway and keeps going past one
it cannot reach — a mute that silenced only one, or an un-mute that restored
only one. So a client must not assume the two are mutually exclusive; offer
both by direction: mute to silence both, un-mute to restore both. With no
gateways at all, neither is offered.

A mute or un-mute that succeeds answers with the re-read monitoring resource.
One that fails on any gateway — typically an unreachable one — answers `502`
with only the error message naming the gateways it could not reach, and **no
gateway state**, even though the reachable gateway was changed. After a
`502`, re-GET `/monitoring` to learn the current state and which actions are
offered now.

## Gogios alerting

Follow the root's `gogios` link for the alert report overview: the subject
headline, `lastUpdated`, and a `summary` of the six counts Gogios itself
reports (`critical`/`warning`/`unknown`/`stale`/`suppressed`/`ok`).
This excerpt omits some links and actions.

```json
{ "class": ["gogios", "section"],
  "properties": {"subject": "GOGIOS Report [C:1 W:0 U:0 S:0 SU:0 OK:42]",
                 "lastUpdated": "2026-08-27T08:58:18+02:00", "node": "pi0",
                 "summary": {"critical":1,"warning":0,"unknown":0,"stale":0,"suppressed":0,"ok":42}},
  "links": [ {"rel":["critical"], "href":"/cgi-bin/f3sctl/gogios/critical"},
             {"rel":["warning"],  "href":"/cgi-bin/f3sctl/gogios/warning"},
             {"rel":["monitoring"], "href":"/cgi-bin/f3sctl/monitoring"} ],
  "actions": [{"name":"gogios-cache-clear", "method":"POST",
               "href":"/cgi-bin/f3sctl/gogios/cache/clear"}] }
```

Follow one of the six `rel`s to drill down into that category's checks. Note
`critical`/`warning`/`unknown`/`ok` group by a check's own severity, while
`stale`/`suppressed` group by lifecycle instead — a stale check keeps
whatever severity it already had, so it can legitimately appear under both
its severity link and `stale`. The four severity links list exactly the
checks behind the matching `summary` count (the report's Unhandled, Stale and
Ok sections), each once. A suppressed check is left out of the severity and
`stale` counts (it is counted only in `summary.suppressed`), so it appears
only under `suppressed` — never under its severity link — but its `self`
(detail) link still works. Each check entity carries its own
`self` link with `?name=` already filled in; **do not** build that query
string yourself or reuse the bare route — a check's name is mandatory and
the API does not advertise a root-level link for it (see the per-check `self`
link instead).

A `gogios` (or drill-down) entity carrying `error` instead of its usual
properties means the report itself is currently unreachable — same
"unknown, not off" rule as `/fans` and `/monitoring`: render it as unknown,
never as "no alerts". `gogios-cache-clear` is always offered; it clears the
server's on-disk cache and returns the fresh overview, for when an operator
knows Gogios itself just changed and does not want to wait out the cache TTL.

Each check entity — embedded in a drill-down collection or fetched standalone
via its own `self` link — always carries `name`, `status`, `output` and
`epoch`. `prevStatus`, `federatedFrom` and `lastCheckedAgeSeconds` appear only
when Gogios reported a non-empty/non-zero value for them; a check with no
prior status, no federation source, or no last-checked age simply omits that
property rather than sending an empty string or a `0`:

```json
{ "class": ["check"], "rel": ["item"],
  "properties": {"name": "Check Ping6 r1.wg0.wan.buetow.org", "status": "CRITICAL",
                 "output": "connect: no route to host", "epoch": 1787834698,
                 "prevStatus": "OK", "federatedFrom": "fishfinger",
                 "lastCheckedAgeSeconds": 187},
  "links": [ {"rel":["self"],
              "href":"/cgi-bin/f3sctl/gogios/check?name=Check+Ping6+r1.wg0.wan.buetow.org"} ] }
```

A check's `name` mirrors the monitored command, so it can contain spaces,
dots and slashes — the reason it travels as the `?name=` query parameter
(form-encoded, so a space becomes `+`) rather than a path segment. As already
noted above, fetch it from `self` rather than encoding it by hand.

The report is served from an on-disk cache for `GogiosCacheTTL` (60 seconds
by default, operator-configurable): a `/gogios*` read may return a report up
to that old rather than re-fetching, so clicking through overview →
drill-down → check detail in one browse session does not cost Gogios a
request per click. `gogios-cache-clear` bypasses this — it deletes the cache
and re-fetches before returning the fresh overview.

That cache TTL is not the only source of lag in `lastUpdated`: the report
itself is only regenerated by Gogios (a separate tool, on its own cron) —
every 5 minutes, 08:00–22:00 in this deployment. Outside that window, or
between runs, `lastUpdated` can be far older than `GogiosCacheTTL` alone
would suggest. Read `lastUpdated` to judge freshness; do not assume a recent
fetch implies a recent report.
