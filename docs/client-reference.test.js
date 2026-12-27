'use strict';

const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

const client = readFileSync(require.resolve('./client-reference.js'), 'utf8');
const title = 'f1 could not be probed, so assumed running';
const guard = [{ name: 'force', type: 'checkbox', required: true, value: false, title }];

// Run the CLI from discovery through submission, with no network or real key.
async function invoke(plug, fields, ...args) {
  const name = `${plug}-off`;
  const pages = {
    '/': { properties: { apiVersion: 1 }, links: [{ rel: ['ac-control'], href: '/folder' }] },
    '/folder': { links: [{ rel: [plug], href: '/switch' }] },
    '/switch': { actions: [{ name, method: 'POST', href: '/cut', fields }] },
    '/cut': { properties: { state: 'off' } },
  };
  return invokeCLI([name, ...args], pages);
}

async function invokeCLI(args, pages, polls = []) {
  const result = { posts: [], logs: [], errors: [], code: 0 };
  let now = 0;
  const context = {
    URL, URLSearchParams,
    Date: { now: () => now },
    setTimeout(callback, ms) { now += ms; callback(); },
    process: {
      argv: ['node', 'client-reference.js', ...args],
      env: { F3SCTL_URL: 'https://test.invalid/', F3SCTL_KEY: 'fake' },
      exit(code) { result.code = code; },
    },
    console: {
      log(message) { result.logs.push(message); },
      error(message) { result.errors.push(message); },
    },
    async fetch(url, { method, body }) {
      const path = new URL(url).pathname;
      if (method === 'POST') result.posts.push({ path, body });
      if (path === '/poll') {
        assert.ok(polls.length, 'unexpected extra poll');
        return { ok: true, status: 200, json: async () => ({ properties: polls.shift() }) };
      }
      return { ok: true, status: path === '/start' ? 202 : 200, json: async () => pages[path] };
    },
  };
  await runInNewContext(client, context);
  return { ...result, waitForJob: context.waitForJob };
}

function powerOn(polls, staleAfterSeconds) {
  return invokeCLI(['on'], {
    '/': { properties: { apiVersion: 1 }, links: [
      { rel: ['power'], href: '/folder' }, { rel: ['job'], href: '/poll' },
    ] },
    '/folder': { actions: [{ name: 'power-on', method: 'POST', href: '/start' }] },
    '/start': { properties: { id: 'mine', state: 'running', staleAfterSeconds } },
  }, polls);
}

test('power-on reports only the job accepted by the POST', async () => {
  const result = await powerOn([
    { id: 'old', state: 'failed', error: 'other job' },
    ...Array(6).fill({ state: 'none' }),
    // At 80 seconds this other job's deadline has already passed.
    { id: 'old', state: 'running', staleAfterSeconds: 10 },
    { state: 'failed', error: 'missing ID' },
    { id: 'mine', state: 'done' },
  ]);
  assert.deepEqual(result.logs, ['power-on: running', 'job done']);
  assert.equal(result.code, 0);
});

test('power-on reports a matching failure', async () => {
  const result = await powerOn([{ id: 'mine', state: 'failed', error: 'wake failed' }]);
  assert.deepEqual(result.logs, ['power-on: running', 'job failed: wake failed']);
});

test('an unrelated job cannot extend the 25-minute fallback timeout', async () => {
  const result = await powerOn(Array(151).fill({
    id: 'old', state: 'running', staleAfterSeconds: 3600,
  }));
  assert.deepEqual(result.errors, ['gave up waiting for the job']);
  assert.deepEqual(result.logs, ['power-on: running']);
  assert.equal(result.code, 1);
});

test('power-on retains the advertised deadline across an empty peer poll after 25 minutes', async () => {
  const result = await powerOn([
    ...Array(150).fill({ id: 'mine', state: 'running', staleAfterSeconds: 2880 }),
    { state: 'none' },
    { id: 'mine', state: 'done' },
  ], 2880);
  assert.deepEqual(result.errors, []);
  assert.equal(result.logs.at(-1), 'job done');
});

test('the 202 deadline expires even if the peer never sees the job', async () => {
  // 48 minutes plus one minute of slack, then the first poll past the deadline.
  const polls = Array(295).fill({ state: 'none' });
  const result = await powerOn(polls, 2880);
  assert.deepEqual(result.errors, ['gave up waiting for the job']);
  assert.equal(polls.length, 0);
  assert.equal(result.code, 1);
});

test('a matching poll can supply a missing deadline that survives unrelated responses', async () => {
  const result = await powerOn([
    { id: 'mine', state: 'running', staleAfterSeconds: 2880 },
    ...Array(150).fill({ id: 'old', state: 'running', staleAfterSeconds: 10 }),
    { id: 'mine', state: 'done' },
  ]);
  assert.deepEqual(result.errors, []);
  assert.equal(result.logs.at(-1), 'job done');
});

// The CLI has no timeout flag. Load it with a command that leaves all polls
// untouched, then call waitForJob directly with the same fake clock and fetch.
async function pollWithTimeout(polls, timeoutMs, staleAfterSeconds) {
  const { waitForJob } = await plugStatus([], polls);
  const entry = { links: [{ rel: ['job'], href: '/poll' }] };
  return waitForJob(entry, { id: 'mine', staleAfterSeconds }, timeoutMs);
}

test('an explicit timeout overrides the fallback deadline', async () => {
  const polls = [{ state: 'none' }, { id: 'mine', state: 'done' }];
  await assert.rejects(pollWithTimeout(polls, 10000), /gave up waiting for the job/);
  assert.equal(polls.length, 0);
});

test('an explicit timeout can extend the advertised deadline', async () => {
  // The advertised 10 seconds plus one minute of slack expires before poll eight.
  const polls = [...Array(7).fill({ state: 'none' }), { id: 'mine', state: 'done' }];
  const job = await pollWithTimeout(polls, 80000, 10);
  assert.equal(job.properties.state, 'done');
});

test('invalid ceilings leave the fallback and accepted deadlines intact', async () => {
  for (const invalid of ['3600', 'bad', 0, -1, NaN, Infinity, Number.MAX_VALUE]) {
    const polls = Array(151).fill({ state: 'none' });
    const fallback = await powerOn(polls, invalid);
    assert.deepEqual(fallback.errors, ['gave up waiting for the job']);
    assert.equal(polls.length, 0);

    const matching = Array(8).fill({ id: 'mine', state: 'running', staleAfterSeconds: invalid });
    const accepted = await powerOn(matching, 10);
    assert.deepEqual(accepted.errors, ['gave up waiting for the job']);
    assert.equal(matching.length, 0);
  }
});

for (const plug of ['ac', 'fans']) {
  test(`${plug}-off shows the warning and makes no POST without confirmation`, async () => {
    const result = await invoke(plug, guard);
    assert.deepEqual(result.posts, []);
    assert.equal(result.code, 1);
    assert.ok(result.errors.join('\n').includes(title));
    assert.match(result.errors.join('\n'), /--confirm/);
  });

  test(`${plug}-off --confirm explicitly accepts the required checkbox`, async () => {
    const result = await invoke(plug, guard, '--confirm');
    assert.equal(result.code, 0);
    assert.ok(result.errors.join('\n').includes(title));
    assert.deepEqual(result.posts, [{ path: '/cut', body: 'force=true' }]);
  });

  test(`${plug}-off on a cold rack submits without force`, async () => {
    const result = await invoke(plug);
    assert.equal(result.code, 0);
    assert.deepEqual(result.posts, [{ path: '/cut', body: undefined }]);
  });

  test(`${plug}-off rejects ambiguous confirmation`, async () => {
    const result = await invoke(plug, guard, '--confirm', 'false');
    assert.deepEqual(result.posts, []);
    assert.equal(result.code, 2);
  });
}

// Mirror TestRunStatusShowsAnUnreportedPlugAsUnknown in internal/client.
function plugStatus(entities, polls) {
  return invokeCLI(['status'], {
    '/': { properties: { apiVersion: 1 }, links: [{ rel: ['status'], href: '/readings' }] },
    '/readings': { entities },
  }, polls);
}

for (const [name, fans, ac, wantFans, wantAC] of [
  ['no plugs', undefined, undefined, 'unknown', 'unknown'],
  ['IP only', { ip: '192.0.2.1' }, { ip: '192.0.2.2' }, 'unknown', 'unknown'],
  ['missing and string on', {}, { on: 'false' }, 'unknown', 'unknown'],
  ['null and numeric on', { on: null }, { on: 1 }, 'unknown', 'unknown'],
  ['errors', { on: false, error: 'timeout' }, { error: 'timeout' }, 'unknown', 'unknown'],
  ['only fans', { on: false }, undefined, 'off', 'unknown'],
  ['only AC', undefined, { on: false }, 'unknown', 'off'],
  ['fans on', { on: true }, { on: false }, 'on', 'off'],
  ['AC on', { on: false }, { on: true }, 'off', 'on'],
]) {
  test(`plug status with ${name}`, async () => {
    const entities = [];
    if (fans) entities.push({ class: ['fans'], properties: fans });
    if (ac) entities.push({ class: ['ac'], properties: ac });
    const result = await plugStatus(entities);
    assert.deepEqual(result.logs, [`fans ${wantFans}`, `ac ${wantAC}`]);
    assert.equal(result.code, 0);
  });
}
