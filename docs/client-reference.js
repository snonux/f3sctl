#!/usr/bin/env node
//
// Reference f3sctl API client.
//
// It knows two things: the base URL and the API key. Every path it fetches
// came out of a response -- grep this file for a literal path such as
// "/status" and you will not find one. That is the property that makes a
// client survive server changes, and it is what docs/CLIENT.md asks for.
//
// Dependency-free and small enough to adapt for PebbleKit JS, where fetch()
// becomes XMLHttpRequest and the CLI wrapper at the bottom is replaced by
// AppMessage handlers.
//
//   F3SCTL_URL=https://f3s.buetow.org/cgi-bin/f3sctl/ F3SCTL_KEY=... \
//     node docs/client-reference.js status|on|off|fans-on|fans-off|ac-on|ac-off
//
// It also serves as the executable check that the shipped API matches the
// documented one: `selftest` asserts the discovery rules hold.

'use strict';

const BASE = process.env.F3SCTL_URL;
const KEY = process.env.F3SCTL_KEY;

// The one apiVersion this client understands. Per CLIENT.md section 2, a
// client must stop rather than guess when the server speaks a newer one.
// v1 has served since the API's first release; the per-domain package
// restructure moved no wire shape, so the version never bumped.
const SUPPORTED_API_VERSION = 1;

// resolve turns an href from a response into an absolute URL.
//
// The server returns root-relative hrefs ("/cgi-bin/f3sctl/status") because it
// sits behind relayd and cannot know the public scheme and hostname the client
// used. Resolving them against the base is the client's job, per RFC 3986 and
// section 3 of CLIENT.md -- and note this is still not "building a path": the
// path came from the server, only the origin is ours.
function resolve(href) {
  return new URL(href, BASE).toString();
}

async function request(href, method = 'GET', fields = null) {
  const url = resolve(href);
  const opts = { method, headers: { 'X-API-Key': KEY } };
  if (fields) {
    opts.headers['Content-Type'] = 'application/x-www-form-urlencoded';
    opts.body = new URLSearchParams(fields).toString();
  }

  const res = await fetch(url, opts);
  const body = await res.json().catch(() => null);

  if (res.status === 401) throw new Error('API key rejected');
  // A 409 means we acted on stale state. Re-fetching is the whole remedy;
  // retrying the same request is not (CLIENT.md section 8).
  if (res.status === 409) throw new Error(`stale state: ${body?.properties?.message ?? res.status}`);
  if (!res.ok && res.status !== 202) {
    throw new Error(body?.properties?.message ?? `HTTP ${res.status}`);
  }
  return body;
}

// root fetches the entry point and refuses to continue on an apiVersion this
// client was not written against.
async function root() {
  const entity = await request(BASE);
  const version = entity.properties?.apiVersion;
  if (version !== SUPPORTED_API_VERSION) {
    throw new Error(
      `server speaks apiVersion ${version}, this client understands ${SUPPORTED_API_VERSION}`);
  }
  return entity;
}

// follow resolves a link by its rel. Never by path.
function follow(entity, rel) {
  const link = (entity.links ?? []).find((l) => l.rel.includes(rel));
  if (!link) throw new Error(`no link with rel "${rel}"`);
  return link.href;
}

// action finds an offered action by name. Absent means "not available now" --
// not an error to work around (CLIENT.md section 3).
function action(entity, name) {
  return (entity.actions ?? []).find((a) => a.name === name) ?? null;
}

// perform invokes an action, filling its fields generically. Nothing here
// knows what any particular field means; `confirm` decides whether a required
// checkbox is ticked, and the field's own title explains the risk.
async function perform(act, confirm = false) {
  const fields = {};
  for (const f of act.fields ?? []) {
    fields[f.name] = f.type === 'checkbox' ? String(confirm) : String(f.value ?? '');
    if (f.required && f.type === 'checkbox') {
      console.error(f.title);
      if (!confirm) throw new Error(`To proceed, repeat "${act.name}" with --confirm.`);
    }
  }
  return request(act.href, act.method, Object.keys(fields).length ? fields : null);
}

function entities(entity, cls) {
  return (entity.entities ?? []).filter((e) => (e.class ?? []).includes(cls));
}

// describe maps the two probe signals onto what a user should be told. The
// third case is deliberately hedged: an off host and one hung in single-user
// are indistinguishable from here (CLIENT.md section 4).
function describe(p) {
  // sshd answering means up even when ICMP is filtered on the way.
  if (p.ssh) return 'up';
  if (p.ping) return 'starting…';
  // pingKnown === false means the probe never ran, which is not evidence of
  // anything. An older server omits the field; absent means the probe ran.
  if (p.pingKnown === false) return 'unknown';
  return 'off';
}

async function showStatus() {
  const status = await request(follow(await root(), 'status'));

  for (const h of entities(status, 'host')) {
    const p = h.properties;
    console.log(`${p.name.padEnd(4)} ${describe(p).padEnd(10)} ${p.ping ? p.ms.toFixed(1) + 'ms' : ''}`);
  }

  for (const f of entities(status, 'fans')) {
    // An unreachable plug is "unknown", never "off".
    console.log(`fans ${f.properties.error ? 'unknown' : (f.properties.on ? 'on' : 'off')}`);
  }
  for (const a of entities(status, 'ac')) {
    console.log(`ac ${a.properties.error ? 'unknown' : (a.properties.on ? 'on' : 'off')}`);
  }
  return status;
}

// jobWaitBufferMs is slack added on top of the server-advertised
// staleAfterSeconds, for this client's own poll interval and the round trip
// to fetch it.
const jobWaitBufferMs = 60 * 1000;

// fallbackTimeoutMs is used whenever a poll's response carries no
// staleAfterSeconds to derive a budget from -- not only a server old enough
// to predate it (pre-kz0), but also, on an entirely current server, any poll
// that lands on a node reporting state "none" (no job entity yet, so no
// staleAfterSeconds on that shape -- see waitForJob's doc comment). It is the
// same guess this file shipped with before lz0 -- UnmuteTimeout's shipped
// default (20 min) plus 5 minutes of slack -- kept only as a last resort, not
// as the primary mechanism anymore. Since it is more generous than a modern
// server's real staleAfterSeconds-derived budget is ever likely to be, this
// can only make the client wait longer on a "none" poll, never give up too
// early.
const fallbackTimeoutMs = 25 * 60 * 1000;

// waitForJob polls until the job accepted by the POST stops running.
//
// relayd balances requests between pi0 and pi1, so a poll can return an
// older job or no job at all (CLIENT.md sections 5 and 9). Treat either as
// no news and keep checking the fallback timeout.
//
// The poll budget is derived from each matching job's "staleAfterSeconds"
// property -- the answering node's coordination.Manager.StaleCeiling(),
// itself derived from that node's configured UnmuteTimeout server-side (see
// kz0) -- recomputed every poll rather than fixed once, so it self-corrects
// if an early poll lands on a node with no job yet (state "none", no
// staleAfterSeconds) before a later one reaches the node that actually holds
// it. This closes lz0: before it, this file hardcoded its own 25-minute
// guess, with nothing to derive from, because the API never exposed
// UnmuteTimeout (or any server timeout) to a remote caller at all -- an
// operator who raised UnmuteTimeout server-side had to remember to also bump
// timeoutMs here by hand, the exact manual-sync-required pattern that caused
// the original 2026-08-09 client-side bug this file's comment used to warn
// about (see CLIENT.md's job-polling section, and internal/client/run.go's
// jobWaitTimeout for the Go client's equivalent). An explicit timeoutMs still
// overrides this outright; fallbackTimeoutMs is the last resort against a
// server too old to advertise staleAfterSeconds.
async function waitForJob(entry, id, timeoutMs = null) {
  const href = follow(entry, 'job');
  const start = Date.now();

  for (;;) {
    await new Promise((r) => setTimeout(r, 10000));
    const job = await request(href);

    const matches = id && job?.properties?.id === id;
    const staleAfterSeconds = matches ? job.properties.staleAfterSeconds : null;
    const budgetMs = timeoutMs ??
      (staleAfterSeconds != null ? staleAfterSeconds * 1000 + jobWaitBufferMs : fallbackTimeoutMs);
    if (Date.now() - start > budgetMs) {
      throw new Error('gave up waiting for the job');
    }
    if (!matches) continue;

    const s = job.properties.state;
    if (s === 'none') continue;
    if (s !== 'running') {
      console.log(`job ${s}${job.properties.error ? ': ' + job.properties.error : ''}`);
      return job;
    }
    console.log('…still running');
  }
}

// holderRel is a single root-level rel, or a slash-separated chain through
// section folders (e.g. "ac-control/fans", "gogios/monitoring"). Host power
// lives on /power; Shelly plugs on /ac-control (fans + f-host AC); the
// monitoring pair on /monitoring via Gogios.
async function run(name, confirm, holderRel) {
  const entry = await root();
  let holder = entry;
  if (holderRel) {
    for (const rel of holderRel.split('/')) {
      holder = await request(follow(holder, rel));
    }
  }

  const act = action(holder, name);
  if (!act) {
    // Not an error to route around: the server is saying this cannot be done
    // right now, and the reason is visible in the status.
    console.log(`"${name}" is not available right now.`);
    return showStatus();
  }

  const result = await perform(act, confirm);
  console.log(`${name}: ${result.properties?.state ?? 'ok'}`);

  if (result.properties?.state === 'running') return waitForJob(entry, result.properties.id);
  return result;
}

// selftest asserts the contract this client depends on, so a server change
// that would break real clients fails here first.
async function selftest() {
  const entry = await root();
  // Read before anything else: a running power job withholds every power
  // action and both plug switches, so the availability checks below expect
  // nothing offered while one is in flight.
  const jobRunning = (await request(follow(entry, 'job'))).properties?.state === 'running';
  const status = await request(follow(entry, 'status'));
  const check = (ok, msg) => console.log(`${ok ? 'ok  ' : 'FAIL'} ${msg}`);

  check(typeof entry.properties.apiVersion === 'number', 'root carries apiVersion');
  check(['status', 'job', 'describedby', 'power', 'ac-control', 'gogios'].every((r) => {
    try { follow(entry, r); return true; } catch { return false; }
  }), 'root links to the section folders and read-only resources');
  check((() => { try { follow(entry, 'fans'); return false; } catch { return true; } })(),
    'fans is not a root section (reached through AC control)');
  check((() => { try { follow(entry, 'ac'); return false; } catch { return true; } })(),
    'ac is not a root section (reached through AC control)');
  check((() => { try { follow(entry, 'monitoring'); return false; } catch { return true; } })(),
    'monitoring is not a root section (reached through Gogios)');

  // Which hosts each action covers is the server's knowledge, not a naming
  // convention: `powerGroup` marks the hosts power-on/power-off act on, and a
  // host's second class is its role ("f" for every f-host, standalone ones
  // included).
  const hosts = entities(status, 'host').map((h) => ({ ...h.properties, fHost: (h.class ?? []).includes('f') }));
  check(hosts.length > 0, 'status embeds host entities');
  check(hosts.every((h) => 'ping' in h && 'ssh' in h), 'hosts report ping and ssh separately');
  check(hosts.every((h) => typeof h.powerGroup === 'boolean'), 'hosts say whether they are in the power group');

  // Host power actions live on the power folder; Shelly plugs on AC control.
  const power = await request(follow(entry, 'power'));
  const acControl = await request(follow(entry, 'ac-control'));
  check((() => { try { follow(acControl, 'fans'); return true; } catch { return false; } })(),
    'AC control links to the rack fan plug');
  check((() => { try { follow(acControl, 'ac'); return true; } catch { return false; } })(),
    'AC control links to the f-host AC plug');

  // The heart of the design: offered actions must match observed state. A
  // running job (jobRunning, above) withholds all of them.
  // A host is up when it answers either probe: ICMP may be filtered while
  // sshd answers.
  const allUp = hosts.filter((h) => h.powerGroup).every((h) => h.ping || h.ssh);
  check(!!action(power, 'power-on') === (!jobRunning && !allUp),
    'power-on is offered exactly when something is down and no job is running');
  check(!!action(power, 'power-off') === (!jobRunning && hosts.some((h) => h.powerGroup && h.ssh)),
    'power-off is offered exactly when something answers SSH and no job is running');

  // "all" covers f3 as well, so it is judged against a different host set than
  // power-on -- with only f3 down, power-on is correctly absent and all-on is
  // not.
  const everyFUp = hosts.filter((h) => h.fHost).every((h) => h.ping || h.ssh);
  check(!!action(power, 'all-on') === (!jobRunning && !everyFUp),
    'all-on is offered exactly when any f-host is down and no job is running');
  check(!!action(power, 'all-off') === (!jobRunning && hosts.some((h) => h.fHost && h.ssh)),
    'all-off is offered exactly when an f-host answers SSH and no job is running');

  const fans = entities(status, 'fans')[0]?.properties ?? {};
  check(!!action(acControl, 'fans-off') === (!jobRunning && fans.on === true && !fans.error),
    'fans-off is offered only when the plug is on and no job is running');

  const ac = entities(status, 'ac')[0]?.properties ?? {};
  check(!!action(acControl, 'ac-off') === (!jobRunning && ac.on === true && !ac.error),
    'ac-off is offered only when the AC plug is on and no job is running');

  // A host that could not be probed counts as running: the fan plug cools the
  // rack, and an unmeasured host is not a host known to be off. That is the
  // server's rule, so it is the one to check against. Fan guard excludes f3;
  // AC guard includes it.
  const off = action(acControl, 'fans-off');
  const mayBeUpFans = hosts.some((h) => h.powerGroup && (h.ping || h.ssh || h.pingKnown === false));
  if (off) {
    check((off.fields?.length > 0) === mayBeUpFans,
      'fans-off carries a confirmation field exactly while an f0-f2 host may be running');
  }
  const acOff = action(acControl, 'ac-off');
  const mayBeUpAC = hosts.some((h) => h.fHost && (h.ping || h.ssh || h.pingKnown === false));
  if (acOff) {
    check((acOff.fields?.length > 0) === mayBeUpAC,
      'ac-off carries a confirmation field exactly while any f-host may be running');
  }

  // The mute is reachable through the Gogios folder, independent of any power
  // action -- the property that stops a stranded mute from being unclearable
  // once the fleet is up and power-on has been withheld.
  const gogios = await request(follow(entry, 'gogios'));
  const mon = await request(follow(gogios, 'monitoring'));
  //
  // The pair is judged per gateway, and is not mutually exclusive: after a
  // partial mute both are offered. A gateway carrying `error` is unknown -- it
  // never earns the un-mute (no mute was seen), and it does earn the mute
  // (silence was not seen either; muting is idempotent).
  const muted = mon.properties.muted;
  check(typeof muted === 'boolean', 'monitoring reports a mute state');
  const gateways = entities(mon, 'gateway').map((g) => g.properties ?? {});
  check(gateways.every((g) => g.error || typeof g.muted === 'boolean'),
    'every readable gateway reports a boolean mute state');
  const someMuted = gateways.some((g) => !g.error && g.muted === true);
  const notAllMuted = gateways.some((g) => g.error || g.muted !== true);
  check(muted === someMuted, 'monitoring is muted exactly while some readable gateway is');
  check(!!action(mon, 'monitoring-unmute') === someMuted,
    'unmute is offered exactly while some readable gateway is muted');
  check(!!action(mon, 'monitoring-mute') === notAllMuted,
    'mute is offered unless every gateway is known muted');
}

function plugOff(plug) {
  const args = process.argv.slice(3);
  const confirm = args.length === 1 && args[0] === '--confirm';
  if (args.length && !confirm) {
    console.error(`usage: client-reference.js ${plug}-off [--confirm]`);
    return process.exit(2);
  }
  return run(`${plug}-off`, confirm, `ac-control/${plug}`);
}

const commands = {
  status: showStatus,
  on: () => run('power-on', undefined, 'power'),
  off: () => run('power-off', undefined, 'power'),
  'all-on': () => run('all-on', undefined, 'power'),
  'all-off': () => run('all-off', undefined, 'power'),
  'all-cycle': () => run('all-cycle', undefined, 'power'),
  'f3-on': () => run('f3-on', undefined, 'power'),
  'f3-off': () => run('f3-off', undefined, 'power'),
  'monitoring-mute': () => run('monitoring-mute', undefined, 'gogios/monitoring'),
  'monitoring-unmute': () => run('monitoring-unmute', undefined, 'gogios/monitoring'),
  'fans-on': () => run('fans-on', undefined, 'ac-control/fans'),
  'fans-off': () => plugOff('fans'),
  'ac-on': () => run('ac-on', undefined, 'ac-control/ac'),
  'ac-off': () => plugOff('ac'),
  selftest,
};

async function main() {
  if (!BASE || !KEY) {
    console.error('set F3SCTL_URL and F3SCTL_KEY');
    process.exit(2);
  }
  const cmd = commands[process.argv[2] ?? 'status'];
  if (!cmd) {
    console.error(`usage: client-reference.js [${Object.keys(commands).join('|')}]`);
    process.exit(2);
  }
  await cmd();
}

main().catch((err) => {
  console.error(String(err.message ?? err));
  process.exit(1);
});
