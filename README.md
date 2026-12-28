# f3sctl

Control the [f3s homelab](https://f3s.buetow.org) from a shell or the Siren
API. `f3sctl` replaces `wol-f3s`. It powers the FreeBSD bhyve hosts, reports
host and guest status, and switches the rack fans and mains AC independently.
The Raspberry Pis that run the API always stay outside the power targets.

## Quick start

Build with [Mage](https://magefile.org) and check the fleet from the lab LAN.

```sh
mage build
./f3sctl help
./f3sctl power status
```

Use `mage install` for `~/bin/f3sctl`. From a laptop, configure the
[API URL and key](docs/FLEET.md#configuration) and run
`f3sctl --remote power status`.

- `f3sctl power on` wakes the cluster and starts its guests.
- `f3sctl power off` shuts down the cluster through the API by default.
- Add `all` before `on` or `off` to include standalone hosts. Check the
  [fleet table](docs/FLEET.md#power-targets) first.

## Guides

- **Operators** — [Wake hosts and guests](docs/FLEET.md#wake-hosts-and-guests),
  [shut down](docs/FLEET.md#shutdown), [cycle mains](docs/FLEET.md#cold-restart)
  or [control the plugs](docs/FLEET.md#fans-and-ac).
- **Administrators** — [Configure the inventory](docs/FLEET.md#inventory),
  [enable Shelly HTTPS](docs/FLEET.md#shelly-https),
  [manage API keys](docs/API-KEYS.md) and [upgrade the fleet](docs/FLEET.md#building-and-upgrading).
- **Client authors** — Start with the [API guide](docs/CLIENT.md),
  [walk through a shutdown](docs/CLIENT/example.md) or try the
  [reference client](docs/client-reference.js).
- **Contributors** — See the [architecture](docs/ARCHITECTURE.md) and
  [agent security boundary](docs/ARCHITECTURE.md#5-security-boundary).
