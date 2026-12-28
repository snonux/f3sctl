# Submitting actions and handling conflicts

[← API client guide](../CLIENT.md)

## 6. Rendering fields

An action may carry `fields`. Render them generically:

| `type` | Render as |
|---|---|
| `checkbox` | a toggle or confirmation |
| anything else | a text input |

Use the field's **`title` as the label**. Do not write your own wording for a
field you think you recognise — the title explains the *current* reason the
field is there, and that reason is not always the same.

Send fields as `application/x-www-form-urlencoded` using the action's `type`. The
server also accepts a field as a query parameter of the same name, but the
form body is the documented way; a new client should use it.

**Always send a `Content-Length` on POST, even when the action takes no fields.**
bozohttpd rejects a POST with no `Content-Length` header at all with a **400**,
before the CGI ever runs — so the error looks like the API refusing the action
when in fact the API never saw it. Most HTTP libraries send `Content-Length: 0`
automatically (`fetch`, PebbleKit JS, Go's net/http all do); `curl -X POST`
with no `--data` does not, which is the usual way to trip over this.

### Confirming a plug cut

Read the [conflict rules](#plug-conflicts) before retrying a refused cut.
Here is the `fans-off` action while a host is running.

```json
{ "name": "fans-off", "title": "Switch the rack fans off",
  "method": "POST", "href": "/cgi-bin/f3sctl/fans/off",
  "type": "application/x-www-form-urlencoded",
  "fields": [{ "name": "force", "type": "checkbox", "value": false,
               "required": true,
               "title": "Hosts may still be running (f1 still running): the rack fans keep them cool, so switching the plug off now risks overheating. Confirm to proceed." }] }
```

A correct client shows a confirmation with that sentence as its text, and sends
`force=true` only if the user agrees. When the rack is cold the same action
arrives with no `fields` at all, and the client shows a plain button — with no
code that knows the word "force". Note that this guard only ever names f0, f1
or f3: f2 is racked separately and the plug does not cool it, so f2's state
never appears here, even while `power off` (which never touches f2) leaves it
running.

The parenthesis is the reason, and it varies. `f1 still running` is the rack
working as intended. `f1 could not be probed, so assumed running` means the
server could not establish anything about that host and is refusing to guess —
in that state the `ping` flags in `/status` are not evidence of an idle rack
either, so do not present it as one. This is why §6 says to render the title as
given instead of writing your own.

In the [reference client](../client-reference.js), run `fans-off` or `ac-off` without flags first.
If the server requires confirmation, the client prints the field title and
exits without sending a POST. Read the warning and repeat the command with
`--confirm` only if you accept the risk. When the server offers no fields,
the plain command proceeds without sending `force`.

### Plug conflicts

**`fans-off` (and likewise `ac-off`) is judged twice, on two different
budgets, and they can disagree.** The `force` field's presence is decided by a
cheap single-probe snapshot taken once for the whole response; the plug switch
itself is guarded by a slower, stricter, multi-probe confirmation run only when
the request actually tries to flip it. When the snapshot reads the circuit as
cold, the field is omitted — but the confirming probe can still find a host up,
and a request sent **without** `force` then comes back `409` even though nothing
in the response ever offered the field to withhold.

`fans-off` only ever names f0/f1/f3 (the plug does not cool f2). `ac-off` names
every f-host including f2 (shelly2 cuts mains to all of them).

Use the message to distinguish two kinds of `409`.

- **Host activity warning.** The server says `the rack may still be drawing
  power (…)` or `hosts may still be drawing power (…)`. A new snapshot may
  still omit the checkbox. Only if the user explicitly confirmed this cut
  may a client retry it with `force=true`, even if the field is now absent.
  Otherwise show the warning and stop. Never invent confirmation.
- **Unavailable action.** The server says `"fans-off" is not available right
  now; re-fetch the resource and read its actions` or names another action.
  Follow [§8](#8-races-between-clients). Never respond with `force=true`.
  It bypasses the host probe and cannot override a running job.

All four plug switches can encounter a job that starts during the snapshot
or the confirming probe. Even with `force=true`, the server asks the peer
again and checks the local job just before switching. It holds the local
job lock through the switch and read-back. The [peer check](jobs.md#9-two-nodes-serve-this-api)
is best effort. An unreachable peer counts as idle and a peer can start a
job after replying.

## 7. Errors

| Status | Meaning | What a client should do |
|---|---|---|
| `401` | Missing or wrong API key | Say the key is wrong. Do not retry; it will not start working. Missing and wrong are deliberately indistinguishable. |
| `404` | No such resource | You built a URL. See [§3](discovery.md#3-the-golden-rule). |
| `405` | Wrong method | You did not use the action's `method`. |
| `409` | Action unavailable or plug warning | [Refresh stale state](#8-races-between-clients) or follow the [plug conflict rules](#plug-conflicts). Never retry blindly. |
| `502` | The plug or a host could not be reached | Show the message; it is about the homelab, not the request. |
| `500` | The API is misconfigured | Show the message; it needs an operator. |
| network failure | pi0/pi1, the gateway, or the uplink is down | **Not** the same as "the cluster is down" — see below. |

Errors use the same envelope as everything else, so one parser suffices:

```json
{ "class": ["error"], "properties": { "status": 409, "message": "..." } }
```

The last row deserves care. If the request itself fails, you have learned
nothing about the f-hosts — only that you could not ask. Show "unreachable",
not "off". Reporting the cluster as down because the phone lost signal is the
most likely wrong thing a client will do.

## 8. Races between clients

Two watches, two phones and a laptop shell can all act at once. Each API
node serialises local power operations with a lock. It checks the
[other node](jobs.md#9-two-nodes-serve-this-api) on a best-effort basis.
A competing request that encounters a running job gets `409` and is
never queued.

For an unavailable action, **re-fetch the resource and re-render**. While
the server sees a running job it withholds power actions and plug switches.
A [plug conflict](#plug-conflicts) can also indicate a host activity warning.
Check the message before acting.

Fan actions are idempotent in effect — switching an already-on plug on changes
nothing — but they are not offered when they would be no-ops, so a client
following [§3](discovery.md#3-the-golden-rule) will not send them.
