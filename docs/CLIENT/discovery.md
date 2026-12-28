# Discovering resources and actions

[← API client guide](../CLIENT.md)

## 1. The two constants

A client embeds exactly two things:

| Constant | Example |
|---|---|
| Base URL | `https://f3s.buetow.org/cgi-bin/f3sctl/` |
| API key | a long random string |

Everything else — which resources exist, which actions are possible, what they
are called, what fields they take — is discovered at runtime.

The key goes in the **`X-API-Key` request header**. It MUST NOT be put in the
query string: bozohttpd logs request URIs to syslog on the Pi and relayd logs
connections on the gateway, so a key in a URL ends up written to two logs on
three machines. The server does not read it from anywhere but the header.

Store the key wherever your platform keeps secrets. On PebbleKit JS that is the
configuration page's `localStorage`; it is not high-grade storage, which is
part of why the key is scoped to one API and is easy to rotate.

There is no login, no session and no token refresh. Every request carries the
key.

See [API key management](../API-KEYS.md) for issuance and rotation.

## 2. The discovery loop

1. `GET {base}` with the API key.
2. Read `properties.apiVersion`.
3. Follow `links` by their `rel` to reach resources.
4. Render one control per entry in `actions`.

Normatively:

- A client **MUST** send `X-API-Key` on every request.
- A client **MUST** read `properties.apiVersion` before using a response, and
  **MUST** stop with a clear message if it is a version the client does not
  understand. Guessing is worse than refusing.
- A client **MUST** locate resources by `rel` and actions by `name`.
- A client **MUST** use the `href` and `method` exactly as given.
- Hrefs are **root-relative** (`/cgi-bin/f3sctl/status`), because the server
  sits behind relayd and cannot know the public scheme and hostname you
  reached it by. A client **MUST** resolve them against the base URL — RFC
  3986, or one line of `new URL(href, base)`. That is not the same as building
  a path: the path came from the server, only the origin is yours.
- A client **SHOULD** re-fetch after performing an action, because the set of
  available actions will usually have changed.
- A client **MAY** cache the root document for the lifetime of a screen, but
  **MUST NOT** cache it across an action.
- A client **MUST NOT** treat an unknown `class`, `rel`, `name` or field
  `type` as an error. Ignore what you do not understand, or render it
  generically; new ones will be added.

## 3. The golden rule

**A client MUST NOT construct a path.**

Not `base + "/power/off"`. Not a switch statement mapping action names to
paths. Read `href` from the action you were handed.

The corollary matters just as much:

**If an action is not in the response, it is not available. Do not attempt it,
and do not encode why.**

The server already knows every rule about when something is possible — whether
a job is running, whether the hosts are already up, whether the plug can be
read. It expresses those rules by including or omitting the action. A client
that keeps its own copy of those rules will be wrong the moment one changes,
and will show a button that only ever produces an error.

If the server returns `409`, check the [conflict guidance](actions.md#plug-conflicts)
before retrying. An unavailable action and a host activity warning need
different responses.

See the [complete cycle](example.md) for a worked example.
