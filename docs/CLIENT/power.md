# Power groups and recovery

[← API client guide](../CLIENT.md)

Part of [§4. State](state.md#4-state-what-to-show-the-user).

## Two power groups

In the [default inventory](../FLEET.md#power-targets), `power-on` and
`power-off` act on **f0, f1, f3**. Those hosts have `powerGroup: true`.
f2 is a standalone host.

`all-on` / `all-off` act on **every f-host, f2 included**. Same sequence
otherwise: same pre-flight, same Gogios mute, same storage-master-last
ordering, same fans-off guard (which only ever looks at f0/f1/f3 — see below).

### The fans may be left running

The fan plug cools **f0, f1 and f3 only** — f2 is racked separately and is not
on this circuit — so a shutdown switches it off once **every power-group host
is confirmed silent**, including hosts the run never touched. f2's
state is irrelevant to this: both `power-off` and `all-off` normally finish
with the fans **off**, whether or not f2 is running.

The fans are left running when a power-group host does not actually go
silent — a stuck shutdown, or a probe that could not be carried out at all —
which is the case worth watching for, not the ordinary run.

Leaving the fans on can still mean success (`rc` is `0` and `state` is `done`).
The job's last `step` says which happened — it starts with `rack fans left ON`
when the plug was deliberately not switched, and names the hosts responsible.
A client that wants to show "rack is cold" must read that, not assume
`power-off` or `all-off` implies it. The same phrase appears in a failed job's
`error`, where hosts did not complete their shutdown and the fans were kept on
for the same reason.

A client should not assume one implies the other. With f0/f1/f3 up and only f2
down, `power-on` is absent (the cluster is already up) while `all-on` is
offered. Render whichever the server gives you.

### Waking hosts and starting guests separately

In the default inventory, f3 autostarts r2 at boot. f0 and f1 need explicit
starts for r0 and r1. The power folder offers two steps for a split wake.

- `hosts-on` (`POST /power/hosts/on`, CLI `power hosts on`) turns on the fans,
  wakes f0/f1/f3 and waits until each answers SSH. It skips explicit guest
  starts and leaves Gogios monitoring unchanged. Running guests stay up and
  autostart still applies. Offered whenever `power-on` is.
- `vms-on` (`POST /power/vms/on`, CLI `power vms on`) starts r0 and r1,
  waits for r0/r1/r2 and un-mutes Gogios. Offered only while every
  power-group host answers SSH and a k3s node is down. Its title lists only
  the hosts that need explicit guest starts.

Both return a job like every other power action.

### Power cycle

`all-cycle` (`POST /power/all/cycle`, CLI `power all cycle`) is a cold restart
of every f-host through mains AC, as one job: the full `all-off` sequence,
then — only once every f-host is confirmed dark — cut the f-host AC plug,
wait, restore it, and run the full `all-on` sequence. It is offered whenever no
job is running and the AC plug can be read, whatever the hosts are doing.

A shutdown half that fails ends the job with AC untouched (`error` contains
`before touching AC`). If restoring AC fails, the job stops before wake.
The error reports whether the plug still reads OFF, reports ON or could
not be read. Show the message and direct the operator to the
[recovery steps](../FLEET.md#cold-restart). Because a cycle runs shutdown
and wake back to back, use the [poll deadline](jobs.md#poll-deadline)
derived from `staleAfterSeconds`.

The AC plug is not offered while the cycle runs, not even during the AC-off
dwell: `ac-on` there would race the cycle's own restore, and `ac-off` in the
standby wait (hosts silent, so no `force` asked) would cut mains under the
wake half.

### Stuck job: recovering the plugs

If the process running a job dies (the Pi reboots mid-cycle, say), its
`job.json` keeps saying `running` until `staleAfterSeconds` has passed, and
until then the API withholds both plug switches along with every power
action.

If the job process has died and the plugs need immediate attention, an
operator on the LAN can run `f3sctl ac on` or `f3sctl fans on` locally.
These **on** commands skip the job check. They need no API or SSH key,
but do require a readable Shelly digest password file
(`shelly_password_file`). On the Pis, reading `/var/db/f3sctl/shelly_plug`
requires `doas`, for example `doas f3sctl ac on`. Omit `-r`/`--remote`
and `-v`/`--verbose`. Both route the request back through the API.

Local **off** commands also check for jobs on this node and the API nodes,
so they can require a peer API key. See the [local plug checks](../FLEET.md#fans-and-ac)
for the effect of `--force`. An API client can explain the recovery steps,
but cannot perform a local override.
