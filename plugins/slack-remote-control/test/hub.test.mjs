import assert from 'node:assert/strict';
import { linkSync, mkdirSync, readFileSync, statSync, unlinkSync, writeFileSync } from 'node:fs';
import { connect, createServer } from 'node:net';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, test } from 'node:test';
import { pathToFileURL } from 'node:url';
import { tryOwnSocket } from '../src/lib/claim-lock.mjs';
import { messageQueue, tryConnect } from '../src/lib/lines.mjs';
import { startMockSlack } from './helpers/mock-slack.mjs';
import {
  alive,
  APP_TOKEN,
  askHub,
  BOT_TOKEN,
  copyPlugin,
  createSandbox,
  destroySandbox,
  PLUGIN_ROOT,
  start,
  tokensText,
  waitFor,
  writeConfig,
  writeTokensFile,
} from './helpers/sandbox.mjs';

const CHANNEL = 'C0ZZZZZZZ';
const THREAD = '1700000001.000100';
const ENV_KEYS = ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'SLACK_REMOTE_CONTROL_API_URL', 'SLACK_REMOTE_CONTROL_TIME_SCALE'];

function config(extra = '') {
  return `schema-version: 1
${extra}workspaces:
  fablegate:
    tokens: workspaces/fablegate.yml
`;
}

function humanReply(fields = {}) {
  return { type: 'message', channel: CHANNEL, thread_ts: THREAD, ts: '1800000000.000300', user: 'U0HUMAN01', text: 'hi', ...fields };
}

/**
 * Listens on `path` as a hub of version 0.1.0 with no Socket Mode connection, and resolves once listening. It
 * answers a handover `accepted` when `accept()` is true and `refused` otherwise. Once claimed it waits for
 * `release`, then sends `state` naming `threads`, then `done`. Its hello answer carries no PID, so no test kills it
 * as a hub. `handovers` counts the handovers asked of it, and `close` stops it and closes its connections.
 */
async function fakeHub(path, { accept, release = Promise.resolve(), threads = [] }) {
  const sockets = new Set();
  const fake = { handovers: 0 };
  const server = createServer((socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
    const queue = messageQueue(socket);
    (async () => {
      for (let message = await queue.next(); message; message = await queue.next()) {
        if (message.op === 'hello') {
          queue.send({ id: message.id, ok: true, version: '0.1.0' });
        } else if (message.op === 'handover') {
          fake.handovers += 1;
          queue.send({ id: message.id, op: accept() ? 'accepted' : 'refused' });
        } else if (message.op === 'claimed') {
          await release;
          queue.send({ op: 'state', channels: [], threads, held: [] });
          queue.send({ op: 'done' });
          socket.end();
        }
      }
    })();
  });
  await new Promise((resolve) => server.listen(path, resolve));
  fake.close = () => {
    for (const socket of sockets) socket.destroy();
    server.close();
  };
  return fake;
}

describe('the hub', () => {
  let mock;
  let sandbox;
  let clients;
  let fakes;
  let savedEnv;

  // Uses the sandbox for this process, which the hubs its clients start inherit.
  async function setUp({ configExtra = '', timeScale } = {}) {
    mock = await startMockSlack({
      botToken: BOT_TOKEN,
      appToken: APP_TOKEN,
      channels: [{ id: CHANNEL, name: 'infra', member: true }],
    });
    sandbox = createSandbox({ SLACK_REMOTE_CONTROL_API_URL: mock.url });
    if (timeScale) sandbox.env.SLACK_REMOTE_CONTROL_TIME_SCALE = timeScale;
    else delete sandbox.env.SLACK_REMOTE_CONTROL_TIME_SCALE;
    for (const key of ENV_KEYS) {
      if (sandbox.env[key] === undefined) delete process.env[key];
      else process.env[key] = sandbox.env[key];
    }
    writeConfig(sandbox, config(configExtra));
    writeTokensFile(sandbox, 'fablegate', tokensText());
  }

  async function open(root = PLUGIN_ROOT) {
    const { HubClient } = await import(pathToFileURL(join(root, 'src', 'lib', 'hub-client.mjs')));
    const client = await HubClient.open('fablegate');
    clients.push(client);
    sandbox.hubPids.add(client.hub.pid);
    return client;
  }

  function nextReply(client) {
    return new Promise((resolve) => client.once('reply', resolve));
  }

  // Resolves to `received`, or rejects when it has not resolved within 5 seconds.
  function unlessLost(received) {
    const lost = new Promise((resolve, reject) => {
      setTimeout(() => reject(new Error('the reply was lost')), 5000).unref();
    });
    return Promise.race([received, lost]);
  }

  beforeEach(() => {
    clients = [];
    fakes = [];
    savedEnv = Object.fromEntries(ENV_KEYS.map((key) => [key, process.env[key]]));
  });
  afterEach(async () => {
    for (const client of clients) client.close();
    for (const fake of fakes) fake.close();
    await destroySandbox(sandbox, ['fablegate']);
    await mock.close();
    for (const [key, value] of Object.entries(savedEnv)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
  });

  test('a client that finds no hub starts one and reaches it within 5 seconds', async () => {
    await setUp();
    const started = Date.now();
    const client = await open();
    assert.ok(Date.now() - started < 5000);
    assert.equal(client.hub.version, '0.1.0');
    assert.equal((await askHub(sandbox, 'fablegate')).pid, client.hub.pid);
    assert.equal(statSync(sandbox.stateDir).mode & 0o777, 0o700);
    assert.equal(statSync(join(sandbox.stateDir, 'hub')).mode & 0o777, 0o700);
  });

  test('two clients starting at once share one hub process', async () => {
    await setUp();
    const [first, second] = await Promise.all([open(), open()]);
    assert.equal(first.hub.pid, second.hub.pid);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'one Socket Mode connection');
    await new Promise((resolve) => setTimeout(resolve, 300));
    assert.equal(mock.sockets.length, 1);
  });

  test('a socket file left by a dead hub is replaced', async () => {
    await setUp();
    const hubDirectory = join(sandbox.stateDir, 'hub');
    mkdirSync(hubDirectory, { recursive: true });
    const stale = createServer();
    const bound = join(hubDirectory, '.stale');
    await new Promise((resolve) => stale.listen(bound, resolve));
    linkSync(bound, join(hubDirectory, 'fablegate.sock'));
    unlinkSync(bound);
    await new Promise((resolve) => stale.close(resolve));
    const client = await open();
    assert.equal((await askHub(sandbox, 'fablegate')).pid, client.hub.pid);
  });

  test('hubs started at once on a socket file left by a dead hub end as one hub', async () => {
    await setUp();
    const hubDirectory = join(sandbox.stateDir, 'hub');
    mkdirSync(hubDirectory, { recursive: true });
    const stale = createServer();
    const bound = join(hubDirectory, '.stale');
    await new Promise((resolve) => stale.listen(bound, resolve));
    linkSync(bound, join(hubDirectory, 'fablegate.sock'));
    unlinkSync(bound);
    await new Promise((resolve) => stale.close(resolve));
    const runs = Array.from({ length: 6 }, () =>
      start(join(PLUGIN_ROOT, 'src', 'hub.mjs'), ['fablegate'], { env: sandbox.env, cwd: sandbox.root }),
    );
    for (const { child } of runs) sandbox.hubPids.add(child.pid);
    await waitFor(() => runs.filter(({ child }) => child.exitCode === null).length === 1, 5000, 'one hub left');
    const survivor = runs.find(({ child }) => child.exitCode === null);
    for (const { child } of runs) if (child !== survivor.child) assert.equal(child.exitCode, 0);
    assert.equal((await askHub(sandbox, 'fablegate')).pid, survivor.child.pid);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'a Socket Mode connection');
    assert.equal(mock.sockets.length, 1);
  });

  test('a live hub that answers slowly is left on the socket and the starting hub exits 0', async () => {
    await setUp();
    const hubDirectory = join(sandbox.stateDir, 'hub');
    mkdirSync(hubDirectory, { recursive: true, mode: 0o700 });
    const path = join(hubDirectory, 'fablegate.sock');
    const slow = createServer((socket) => {
      const queue = messageQueue(socket);
      queue.next().then((hello) => {
        setTimeout(() => queue.send({ id: hello.id, ok: true, version: '0.1.0', pid: 1 }), 3000);
      });
    });
    await new Promise((resolve) => slow.listen(path, resolve));
    const inode = statSync(path).ino;
    const result = await start(join(PLUGIN_ROOT, 'src', 'hub.mjs'), ['fablegate'], { env: sandbox.env, cwd: sandbox.root }).done;
    assert.equal(result.status, 0);
    assert.equal(statSync(path).ino, inode);
    assert.equal(mock.calls('apps.connections.open').length, 0);
    await new Promise((resolve) => slow.close(resolve));
  });

  for (const [label, pausedMs] of [
    ['just stopped', 0],
    ['stopped for over 30 seconds', 31000],
  ]) {
    test(`a live hub ${label} whose connection queue is full keeps the socket, and a starting hub exits 0`, async () => {
      await setUp();
      const hub = startHub(PLUGIN_ROOT);
      await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === hub.child.pid, 5000, 'the hub');
      await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
      const path = socketFile();
      const inode = statSync(path).ino;
      // A stopped hub accepts no connection, so connections fill its queue until the next one fails as on a dead socket.
      hub.child.kill('SIGSTOP');
      const queued = [];
      try {
        for (let socket = await tryConnect(path); socket; socket = await tryConnect(path)) {
          queued.push(socket);
          if (queued.length > 5000) throw new Error('the connection queue never filled');
        }
        await new Promise((resolve) => setTimeout(resolve, pausedMs));
        const second = startHub(PLUGIN_ROOT);
        await waitFor(() => second.child.exitCode !== null, 5000, 'the starting hub to exit');
        assert.equal(second.child.exitCode, 0);
        assert.equal(statSync(path).ino, inode);
        assert.equal(mock.calls('apps.connections.open').length, 1);
      } finally {
        for (const socket of queued) socket.destroy();
        hub.child.kill('SIGCONT');
      }
      // The resumed hub still has the queued connections to accept before a new one fits in its queue.
      await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === hub.child.pid, 5000, 'the resumed hub');
    });
  }

  test('hubs started at once after the running hub is killed end as one hub', async () => {
    await setUp();
    const killed = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === killed.child.pid, 5000, 'the first hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    killed.child.kill('SIGKILL');
    const runs = Array.from({ length: 8 }, () => startHub(PLUGIN_ROOT));
    await waitFor(() => runs.filter(({ child }) => child.exitCode === null).length === 1, 10000, 'one hub left');
    const survivor = runs.find(({ child }) => child.exitCode === null);
    for (const { child } of runs) if (child !== survivor.child) assert.equal(child.exitCode, 0);
    assert.equal((await askHub(sandbox, 'fablegate')).pid, survivor.child.pid);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'one Socket Mode connection');
    assert.equal(mock.sockets.length, 2);
  });

  test('a hub whose socket file is removed exits, and the hub a client starts replaces it', async () => {
    await setUp();
    const first = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === first.child.pid, 5000, 'the first hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    unlinkSync(socketFile());
    const client = await open();
    assert.notEqual(client.hub.pid, first.child.pid);
    await waitFor(() => first.child.exitCode !== null, 5000, 'the first hub to exit');
    assert.equal(first.child.exitCode, 0);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'one Socket Mode connection');
    assert.equal(mock.sockets.length, 2);
  });

  test('opens Socket Mode once per connection and acknowledges every envelope', async () => {
    await setUp();
    await open();
    await waitFor(() => mock.openSockets().length === 1, 2000, 'a Socket Mode connection');
    assert.equal(mock.calls('apps.connections.open').length, 1);
    const ids = [await mock.sendEvent(humanReply()), await mock.sendEvent({ type: 'reaction_added' })];
    await mock.send({ envelope_id: 'envelope-slash', type: 'slash_commands', payload: {} });
    await waitFor(() => [...ids, 'envelope-slash'].every((id) => mock.acks.includes(id)), 2000, 'acknowledgements');
  });

  test('after a disconnect envelope or a closed socket it connects again, backing off from 1 second to 30', async () => {
    // At this scale 1 second is 20 ms and 30 seconds 600 ms.
    await setUp({ timeScale: '0.02' });
    await open();
    await waitFor(() => mock.openSockets().length === 1, 2000, 'a Socket Mode connection');
    await mock.send({ type: 'disconnect', reason: 'refresh_requested' });
    await waitFor(() => mock.calls('apps.connections.open').length === 2, 2000, 'a reconnection');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the second connection');

    mock.connectionsOpenFailures = 7;
    const closedAt = Date.now();
    mock.openSockets()[0].socket.destroy();
    await waitFor(() => mock.calls('apps.connections.open').length === 10, 10000, 'eight more attempts');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the third connection');
    const attempts = mock.calls('apps.connections.open').slice(2).map(({ at }) => at);
    const waits = [attempts[0] - closedAt, ...attempts.slice(1).map((at, index) => at - attempts[index])];
    const expected = [20, 40, 80, 160, 320, 600, 600, 600];
    waits.forEach((wait, index) => {
      assert.ok(wait >= expected[index] - 5, `wait ${index} was ${wait} ms, expected ${expected[index]}`);
      assert.ok(wait < expected[index] * 1.5 + 50, `wait ${index} was ${wait} ms, expected ${expected[index]}`);
    });
  });

  test('an apps.connections.open answer that is not JSON, or a url WebSocket refuses, is retried like a failure', async () => {
    await setUp({ timeScale: '0.02' });
    mock.connectionsOpenBodies.push('<html>proxy</html>', JSON.stringify({ ok: true, url: 'not a url' }), 'null');
    const client = await open();
    await waitFor(() => mock.calls('apps.connections.open').length === 4, 5000, 'three retries');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'a Socket Mode connection');
    assert.ok(alive(client.hub.pid));
  });

  test('exits once hub-idle-exit minutes pass with no client', async () => {
    // At this scale a minute is 600 ms.
    await setUp({ configExtra: 'hub-idle-exit: 1\n', timeScale: '0.01' });
    const client = await open();
    const { pid } = client.hub;
    await new Promise((resolve) => setTimeout(resolve, 900));
    assert.ok(alive(pid), 'the hub exited while a client was connected');
    client.close();
    await waitFor(() => !alive(pid), 3000, 'the idle hub to exit');
  });

  for (const [label, configExtra] of [
    ['without hub-idle-exit', ''],
    ['with hub-idle-exit: 0', 'hub-idle-exit: 0\n'],
  ]) {
    test(`never exits for being idle ${label}`, async () => {
      await setUp({ configExtra, timeScale: '0.01' });
      const client = await open();
      client.close();
      await new Promise((resolve) => setTimeout(resolve, 1500));
      assert.ok(alive(client.hub.pid));
    });
  }

  test('exits 1 naming the cause when the tokens file fails a check, and a client relays it', async () => {
    await setUp();
    const tokensPath = writeTokensFile(sandbox, 'fablegate', tokensText(), 0o644);
    const expected = `${tokensPath} is readable by group or others; run chmod 600 on it`;
    const direct = await start(join(PLUGIN_ROOT, 'src', 'hub.mjs'), ['fablegate'], { env: sandbox.env, cwd: sandbox.root }).done;
    assert.equal(direct.status, 1);
    assert.equal(direct.stderr, `slack-remote-control: ${expected}\n`);
    await assert.rejects(open(), { message: expected });
  });

  test('a client relays only what the hub it started wrote, never a line an earlier hub left in the log', async () => {
    await setUp();
    const broken = copyPlugin(sandbox, 'broken');
    writeFileSync(join(broken, 'src', 'hub.mjs'), 'process.exit(2);\n');
    const hubDirectory = join(sandbox.stateDir, 'hub');
    mkdirSync(hubDirectory, { recursive: true, mode: 0o700 });
    writeFileSync(join(hubDirectory, 'fablegate.log'), 'slack-remote-control: a cause from an earlier hub\n');
    await assert.rejects(open(broken), { message: 'the hub for workspace fablegate exited with status 2' });
  });

  test('a socket path over 103 bytes is refused naming the path and the limit', async () => {
    await setUp();
    const env = { ...sandbox.env, XDG_STATE_HOME: join(sandbox.root, 'x'.repeat(100)) };
    const path = join(env.XDG_STATE_HOME, 'slack-remote-control', 'hub', 'fablegate.sock');
    const result = await start(join(PLUGIN_ROOT, 'src', 'hub.mjs'), ['fablegate'], { env, cwd: sandbox.root }).done;
    assert.equal(result.status, 1);
    assert.equal(result.stderr, `slack-remote-control: the hub socket path ${path} is longer than 103 bytes\n`);
  });

  test('a client of a higher version replaces the hub without a moment lacking a Socket Mode connection', async () => {
    await setUp();
    const older = copyPlugin(sandbox, 'v1');
    const newer = copyPlugin(sandbox, 'v2');
    const manifest = join(newer, '.claude-plugin', 'plugin.json');
    writeFileSync(manifest, readFileSync(manifest, 'utf8').replace('"version": "0.1.0"', '"version": "0.2.0"'));

    const oldClient = await open(older);
    await oldClient.subscribe(CHANNEL, THREAD);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the old hub connection');
    const oldPid = oldClient.hub.pid;

    const newClient = await open(newer);
    assert.equal(newClient.hub.version, '0.2.0');
    assert.notEqual(newClient.hub.pid, oldPid);
    await waitFor(() => !alive(oldPid), 5000, 'the old hub to exit');
    assert.deepEqual(await askHub(sandbox, 'fablegate'), { id: 1, ok: true, version: '0.2.0', pid: newClient.hub.pid });
    assert.equal(mock.gaps, 0);
    assert.equal(mock.openSockets().length, 1);

    const received = nextReply(oldClient);
    await mock.sendEvent(humanReply());
    assert.equal((await received).user, 'U0HUMAN01');

    const sameClient = await open(newer);
    const lowerClient = await open(older);
    assert.equal(sameClient.hub.pid, newClient.hub.pid);
    assert.equal(lowerClient.hub.pid, newClient.hub.pid);
    assert.equal(mock.calls('apps.connections.open').length, 2);
  });

  test('carries the channel names the old hub had resolved across the replacement', async () => {
    await setUp();
    const older = copyPlugin(sandbox, 'v1');
    const newer = copyPlugin(sandbox, 'v2');
    const manifest = join(newer, '.claude-plugin', 'plugin.json');
    writeFileSync(manifest, readFileSync(manifest, 'utf8').replace('"version": "0.1.0"', '"version": "0.2.0"'));
    const oldClient = await open(older);
    assert.equal((await oldClient.request({ op: 'post', channel: '#infra', text: 'one' })).channel, CHANNEL);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the old hub connection');
    const newClient = await open(newer);
    assert.equal((await newClient.request({ op: 'post', channel: 'infra', text: 'two' })).channel, CHANNEL);
    assert.equal(mock.calls('conversations.list').length, 1);
  });

  test('a client reading slowly across a replacement receives a reply the old hub had written to it', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const older = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === older.child.pid, 5000, 'the older hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    const raw = await tryConnect(socketFile());
    const queue = messageQueue(raw);
    queue.send({ id: 1, op: 'hello', role: 'client', version: '0.1.0' });
    await queue.next();
    queue.send({ id: 2, op: 'subscribe', channel: CHANNEL, ts: THREAD });
    assert.equal((await queue.next()).ok, true);

    // Replies more than the socket buffers hold leave the last one waiting in the old hub's write buffer.
    raw.pause();
    const bulk = 'x'.repeat(65536);
    const ids = [];
    for (let index = 0; index < 40; index += 1) ids.push(await mock.sendEvent(humanReply({ text: bulk })));
    ids.push(await mock.sendEvent(humanReply({ text: 'last' })));
    await waitFor(() => ids.every((id) => mock.acks.includes(id)), 5000, 'the old hub to handle every reply');

    await open(newer);
    await new Promise((resolve) => setTimeout(resolve, 300));
    raw.resume();
    const received = (async () => {
      for (let message = await queue.next(); message; message = await queue.next()) {
        if (message.text === 'last') return message;
      }
      throw new Error('the connection closed without the last reply');
    })();
    assert.equal((await unlessLost(received)).user, 'U0HUMAN01');
  });

  test('a reply that reaches the old hub after it sent its state is redelivered to the new hub and received once', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const older = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === older.child.pid, 5000, 'the older hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    const [oldConnection] = mock.openSockets();
    const client = await open();
    assert.equal(client.hub.pid, older.child.pid);
    const replies = [];
    client.on('reply', ({ text }) => replies.push(text));
    await client.subscribe(CHANNEL, THREAD);
    // The old hub ends its clients' connections only after it has sent its state, so this one's end shows that it has.
    const raw = await tryConnect(socketFile());
    const ended = new Promise((resolve) => raw.once('end', resolve));
    const queue = messageQueue(raw);
    queue.send({ id: 1, op: 'hello', role: 'client', version: '0.1.0' });
    assert.equal((await queue.next()).ok, true);

    let release;
    mock.closeHold = new Promise((resolve) => {
      release = resolve;
    });
    startHub(newer);
    await ended;
    const envelope = { envelope_id: 'envelope-window', type: 'events_api', payload: { event: humanReply({ text: 'window' }) } };
    await mock.send(envelope, oldConnection);
    mock.ping(oldConnection);
    await waitFor(() => oldConnection.pongs === 1, 2000, 'the old hub to read the reply');
    assert.equal(oldConnection.closedAt, null);
    release();
    await waitFor(() => oldConnection.closedAt !== null, 5000, 'the old hub connection to close');
    assert.ok(!mock.acks.includes('envelope-window'), 'the old hub acknowledged the reply');

    const [newConnection] = mock.openSockets();
    await mock.send(envelope, newConnection);
    await waitFor(() => mock.acks.includes('envelope-window'), 2000, 'the new hub to acknowledge the reply');
    // A second copy of the first reply would arrive before this one.
    await mock.sendEvent(humanReply({ ts: '1800000000.000400', text: 'after' }), newConnection);
    await waitFor(() => replies.includes('after'), 5000, 'the later reply');
    assert.deepEqual(replies, ['window', 'after']);
    assert.equal((await older.done).status, 0);
  });

  test('a client whose request is in flight at a replacement receives its answer', async () => {
    await setUp();
    const older = copyPlugin(sandbox, 'v1');
    const newer = pluginAt('0.2.0');
    const oldClient = await open(older);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the old hub connection');
    let release;
    mock.holds.set(
      'chat.postMessage',
      new Promise((resolve) => {
        release = resolve;
      }),
    );
    const posted = oldClient.request({ op: 'post', channel: CHANNEL, text: 'in flight' });
    await waitFor(() => mock.calls('chat.postMessage').length === 1, 5000, 'the post to reach Slack');

    await open(newer);
    await new Promise((resolve) => setTimeout(resolve, 300));
    release();
    const answer = await posted;
    assert.equal(answer.ok, true);
    assert.equal(answer.ts, mock.posts[0].ts);
  });

  test('a post sent after the old hub ended the connection at a replacement never reaches Slack', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const older = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === older.child.pid, 5000, 'the older hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    // Half-open, so the old hub's end leaves this side able to send, as a client that has not seen that end yet is.
    const raw = connect({ path: socketFile(), allowHalfOpen: true });
    raw.on('error', () => raw.destroy());
    const ended = new Promise((resolve) => raw.once('end', resolve));
    const queue = messageQueue(raw);
    queue.send({ id: 1, op: 'hello', role: 'client', version: '0.1.0' });
    assert.equal((await queue.next()).ok, true);

    startHub(newer);
    await ended;
    assert.equal(older.child.exitCode, null);
    queue.send({ id: 2, op: 'post', channel: CHANNEL, text: 'late' });
    await older.done;
    assert.equal(mock.calls('chat.postMessage').length, 0);
    raw.destroy();
  });

  test('a connection that has not sent its hello at a replacement is closed, and what it sends then is not handled', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const older = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === older.child.pid, 5000, 'the older hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    // A client that never closes its side keeps the old hub running for 2 seconds after it ended the connections.
    const lingering = connect({ path: socketFile(), allowHalfOpen: true });
    lingering.on('error', () => lingering.destroy());
    const ended = new Promise((resolve) => lingering.once('end', resolve));
    const greeted = messageQueue(lingering);
    greeted.send({ id: 1, op: 'hello', role: 'client', version: '0.1.0' });
    assert.equal((await greeted.next()).ok, true);
    const raw = connect({ path: socketFile(), allowHalfOpen: true });
    raw.on('error', () => raw.destroy());
    const queue = messageQueue(raw);
    await new Promise((resolve) => raw.once('connect', resolve));

    startHub(newer);
    await ended;
    assert.equal(older.child.exitCode, null);
    queue.send({ id: 1, op: 'hello', role: 'client', version: '0.1.0' });
    queue.send({ id: 2, op: 'post', channel: CHANNEL, text: 'late' });
    await older.done;
    assert.equal(mock.calls('chat.postMessage').length, 0);
    // Half-open, this side closes only when told to; by now every answer the old hub sent has arrived.
    raw.destroy();
    lingering.destroy();
    assert.equal(await queue.next(), null);
  });

  test('a hub whose successor is killed before it claims the path owns the socket again and can be replaced', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const older = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === older.child.pid, 5000, 'the older hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    // Failed attempts keep the taking-over hub from claiming the path until it is killed.
    mock.connectionsOpenFailures = 10;
    const killed = startHub(newer);
    await waitFor(() => mock.calls('apps.connections.open').length === 2, 5000, 'the takeover to open Socket Mode');
    killed.child.kill('SIGKILL');
    await killed.done;
    mock.connectionsOpenFailures = 0;
    await waitFor(
      () => {
        const release = tryOwnSocket(socketFile());
        release?.();
        return release === null;
      },
      2000,
      'the older hub to own the socket',
    );
    assert.equal((await askHub(sandbox, 'fablegate')).pid, older.child.pid);

    const client = await open(newer);
    assert.equal(client.hub.version, '0.2.0');
    assert.equal((await older.done).status, 0);
    assert.equal(mock.gaps, 0);
    assert.equal(mock.openSockets().length, 1);
  });

  test('a reply held for a thread with no subscriber survives two replacements', async () => {
    await setUp();
    const versions = ['0.1.0', '0.2.0', '0.3.0'].map((version) => {
      const root = copyPlugin(sandbox, `v${version}`);
      const manifest = join(root, '.claude-plugin', 'plugin.json');
      writeFileSync(manifest, readFileSync(manifest, 'utf8').replace('"version": "0.1.0"', `"version": "${version}"`));
      return root;
    });

    // A client's `hub` follows it to the hub it reconnects to, so each hub's PID is kept as it opens.
    const firstPid = (await open(versions[0])).hub.pid;
    // A subscriber that never reconnects, so the thread has none on the hub that takes over.
    const raw = await tryConnect(join(sandbox.stateDir, 'hub', 'fablegate.sock'));
    const queue = messageQueue(raw);
    queue.send({ id: 1, op: 'hello', role: 'client', version: '0.1.0' });
    await queue.next();
    queue.send({ id: 2, op: 'subscribe', channel: CHANNEL, ts: THREAD });
    assert.equal((await queue.next()).ok, true);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the first hub connection');

    const secondPid = (await open(versions[1])).hub.pid;
    await waitFor(() => !alive(firstPid), 5000, 'the first hub to exit');
    await mock.sendEvent(humanReply());
    await new Promise((resolve) => setTimeout(resolve, 200));

    const third = await open(versions[2]);
    await waitFor(() => !alive(secondPid), 5000, 'the second hub to exit');
    const received = nextReply(third);
    await third.subscribe(CHANNEL, THREAD);
    const lost = new Promise((resolve, reject) => {
      setTimeout(() => reject(new Error('the held reply was lost')), 2000).unref();
    });
    assert.equal((await Promise.race([received, lost])).user, 'U0HUMAN01');
  });

  // A copy of the plugin at `version`.
  function pluginAt(version) {
    const root = copyPlugin(sandbox, `v${version}`);
    const manifest = join(root, '.claude-plugin', 'plugin.json');
    writeFileSync(manifest, readFileSync(manifest, 'utf8').replace('"version": "0.1.0"', `"version": "${version}"`));
    return root;
  }

  // The workspace's socket path, with its directory made.
  function socketFile() {
    const hubDirectory = join(sandbox.stateDir, 'hub');
    mkdirSync(hubDirectory, { recursive: true, mode: 0o700 });
    return join(hubDirectory, 'fablegate.sock');
  }

  // Starts the workspace's hub from the plugin copy at `root`, registered for the sandbox's teardown to kill.
  function startHub(root) {
    const run = start(join(root, 'src', 'hub.mjs'), ['fablegate'], { env: sandbox.env, cwd: sandbox.root });
    sandbox.hubPids.add(run.child.pid);
    return run;
  }

  test('a hub whose handover is refused holds no Socket Mode connection, and takes over once accepted', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    let accepting = false;
    const fake = await fakeHub(socketFile(), { accept: () => accepting });
    fakes.push(fake);
    const hub = startHub(newer);
    await waitFor(() => fake.handovers >= 3, 5000, 'three refused handovers');
    assert.equal(mock.calls('apps.connections.open').length, 0);

    accepting = true;
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === hub.child.pid, 5000, 'the new hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    const client = await open(newer);
    await client.subscribe(CHANNEL, THREAD);
    const received = nextReply(client);
    await mock.sendEvent(humanReply());
    assert.equal((await received).user, 'U0HUMAN01');
    assert.equal(mock.sockets.length, 1);
  });

  test('a hub started while a takeover waits for Socket Mode, from a hub that died, leaves one hub and one connection', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const older = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === older.child.pid, 5000, 'the older hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the older hub connection');

    // Two failed attempts hold the taking-over hub's Socket Mode connection back for 3 seconds.
    mock.connectionsOpenFailures = 2;
    const second = startHub(newer);
    await waitFor(() => mock.calls('apps.connections.open').length === 2, 5000, 'the takeover to open Socket Mode');
    older.child.kill('SIGKILL');
    await older.done;
    const third = startHub(newer);

    await waitFor(() => third.child.exitCode !== null, 10000, 'the third hub to exit');
    assert.equal(third.child.exitCode, 0);
    assert.equal((await askHub(sandbox, 'fablegate'))?.pid, second.child.pid);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'one Socket Mode connection');
    await new Promise((resolve) => setTimeout(resolve, 300));
    assert.equal(mock.openSockets().length, 1);
    assert.equal(mock.calls('apps.connections.open').length, 4);

    const client = await open(newer);
    assert.equal(client.hub.pid, second.child.pid);
    await client.subscribe(CHANNEL, THREAD);
    const received = nextReply(client);
    await mock.sendEvent(humanReply());
    assert.equal((await received).user, 'U0HUMAN01');
  });

  test('a handover overlapping another keeps a reply in a thread only the oldest hub knew of', async () => {
    await setUp();
    const middle = pluginAt('0.2.0');
    const newest = pluginAt('0.3.0');
    let release;
    const released = new Promise((resolve) => {
      release = resolve;
    });
    fakes.push(await fakeHub(socketFile(), { accept: () => true, release: released, threads: [`${CHANNEL} ${THREAD}`] }));

    const second = startHub(middle);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.version === '0.2.0', 5000, 'the middle hub');
    // The newest hub asks the middle one to hand over while the middle one still waits for the oldest one's state.
    const third = startHub(newest);
    await new Promise((resolve) => setTimeout(resolve, 500));
    release();

    await waitFor(() => second.child.exitCode !== null, 5000, 'the middle hub to exit');
    assert.equal(second.child.exitCode, 0);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === third.child.pid, 5000, 'the newest hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'one Socket Mode connection');
    await mock.sendEvent(humanReply());
    await new Promise((resolve) => setTimeout(resolve, 200));

    const client = await open(newest);
    const received = nextReply(client);
    await client.subscribe(CHANNEL, THREAD);
    const lost = new Promise((resolve, reject) => {
      setTimeout(() => reject(new Error('the held reply was lost')), 2000).unref();
    });
    assert.equal((await Promise.race([received, lost])).user, 'U0HUMAN01');
  });

  test('a client whose hub is killed starts a hub, subscribes again and receives a later reply', async () => {
    await setUp();
    const client = await open();
    await client.subscribe(CHANNEL, THREAD);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'a Socket Mode connection');
    const killedAt = Date.now();
    // Kept before the kill: the client's `hub` names the new hub once it has reconnected.
    const killedPid = client.hub.pid;
    process.kill(killedPid, 'SIGKILL');
    const replacement = await waitFor(async () => {
      const answer = await askHub(sandbox, 'fablegate');
      return answer && answer.pid !== killedPid ? answer : null;
    }, 5000, 'a new hub');
    assert.ok(alive(replacement.pid));
    await waitFor(
      () => mock.openSockets().length === 1 && mock.openSockets()[0].openedAt >= killedAt,
      5000,
      () =>
        `the new hub connection (sockets ${JSON.stringify(mock.sockets.map(({ openedAt, closedAt }) => [openedAt, closedAt]))}, killed at ${killedAt})`,
    );
    // The new hub holds the reply until the client has subscribed again.
    const received = nextReply(client);
    await mock.sendEvent(humanReply());
    assert.equal((await unlessLost(received)).thread_ts, THREAD);
  });

  test('a client whose hub is killed while a takeover waits over 5 seconds for Socket Mode reaches the new hub', async () => {
    await setUp();
    const newer = pluginAt('0.2.0');
    const client = await open();
    const errors = [];
    client.on('error', (error) => errors.push(error));
    await client.subscribe(CHANNEL, THREAD);
    await waitFor(() => mock.openSockets().length === 1, 2000, 'the older hub connection');

    // Three failed attempts hold the taking-over hub's Socket Mode connection back for 7 seconds.
    mock.connectionsOpenFailures = 3;
    const second = startHub(newer);
    await waitFor(() => mock.calls('apps.connections.open').length === 2, 5000, 'the takeover to open Socket Mode');
    process.kill(client.hub.pid, 'SIGKILL');

    await waitFor(() => client.hub.pid === second.child.pid || errors.length > 0, 20000, 'the client to reconnect');
    assert.deepEqual(errors, []);
    const received = nextReply(client);
    await mock.sendEvent(humanReply());
    assert.equal((await unlessLost(received)).thread_ts, THREAD);
    assert.equal(mock.openSockets().length, 1);
  });

  test('a reply in a thread with no subscriber, soon after a hub claims the path, reaches a client that subscribes', async () => {
    await setUp();
    const hub = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === hub.child.pid, 5000, 'the hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    await mock.sendEvent(humanReply());
    await new Promise((resolve) => setTimeout(resolve, 200));

    const client = await open();
    const received = nextReply(client);
    await client.subscribe(CHANNEL, THREAD);
    assert.equal((await unlessLost(received)).user, 'U0HUMAN01');
  });

  test('a reply in a thread with no subscriber is dropped once 30 seconds pass after the hub claims the path', async () => {
    // At this scale 30 seconds is 300 ms.
    await setUp({ timeScale: '0.01' });
    const hub = startHub(PLUGIN_ROOT);
    await waitFor(async () => (await askHub(sandbox, 'fablegate'))?.pid === hub.child.pid, 5000, 'the hub');
    await waitFor(() => mock.openSockets().length === 1, 2000, 'its Socket Mode connection');
    await mock.sendEvent(humanReply());
    await new Promise((resolve) => setTimeout(resolve, 600));

    const client = await open();
    const replies = [];
    client.on('reply', (reply) => replies.push(reply));
    await client.subscribe(CHANNEL, THREAD);
    await new Promise((resolve) => setTimeout(resolve, 500));
    assert.deepEqual(replies, []);
  });

  test('a client whose connection closes while it subscribes again connects again and emits no error', async () => {
    await setUp();
    const sockets = new Set();
    let subscribes = 0;
    const server = createServer((socket) => {
      sockets.add(socket);
      socket.on('close', () => sockets.delete(socket));
      const queue = messageQueue(socket);
      (async () => {
        for (let message = await queue.next(); message; message = await queue.next()) {
          if (message.op === 'hello') {
            queue.send({ id: message.id, ok: true, version: '0.1.0' });
          } else if (message.op === 'subscribe') {
            subscribes += 1;
            // The second subscribe is the first one sent again after a reconnect; the hub goes away under it.
            if (subscribes === 2) socket.destroy();
            else queue.send({ id: message.id, ok: true, channel: message.channel });
          }
        }
      })();
    });
    await new Promise((resolve) => server.listen(socketFile(), resolve));
    fakes.push({ close: () => server.close() });

    const { HubClient } = await import(pathToFileURL(join(PLUGIN_ROOT, 'src', 'lib', 'hub-client.mjs')));
    const client = await HubClient.open('fablegate');
    clients.push(client);
    const errors = [];
    client.on('error', (error) => errors.push(error));
    await client.subscribe(CHANNEL, THREAD);
    for (const socket of sockets) socket.destroy();

    await waitFor(() => subscribes === 3, 5000, 'a third subscribe');
    await new Promise((resolve) => setTimeout(resolve, 200));
    assert.deepEqual(errors, []);
    for (const socket of sockets) socket.destroy();
  });

  test('a client whose reconnect is destroyed before it subscribes again connects again and emits no error', async () => {
    await setUp();
    const sockets = new Set();
    let hellos = 0;
    let subscribes = 0;
    const server = createServer((socket) => {
      sockets.add(socket);
      socket.on('close', () => sockets.delete(socket));
      const queue = messageQueue(socket);
      (async () => {
        for (let message = await queue.next(); message; message = await queue.next()) {
          if (message.op === 'hello') {
            hellos += 1;
            const answer = JSON.stringify({ id: message.id, ok: true, version: '0.1.0' });
            // The second hello is the reconnect's. A line that is not JSON, in the same write as its answer, has the
            // client destroy the connection while handling that write, before adopting it and before its `close` runs.
            if (hellos === 2) socket.write(`${answer}\nnot json\n`);
            else socket.write(`${answer}\n`);
          } else if (message.op === 'subscribe') {
            subscribes += 1;
            queue.send({ id: message.id, ok: true, channel: message.channel });
          }
        }
      })();
    });
    await new Promise((resolve) => server.listen(socketFile(), resolve));
    fakes.push({ close: () => server.close() });

    const { HubClient } = await import(pathToFileURL(join(PLUGIN_ROOT, 'src', 'lib', 'hub-client.mjs')));
    const client = await HubClient.open('fablegate');
    clients.push(client);
    const errors = [];
    client.on('error', (error) => errors.push(error));
    await client.subscribe(CHANNEL, THREAD);
    for (const socket of sockets) socket.destroy();

    await waitFor(() => subscribes === 2, 5000, 'a subscribe after the second reconnect');
    await new Promise((resolve) => setTimeout(resolve, 200));
    assert.deepEqual(errors, []);
    assert.equal(hellos, 3);
    for (const socket of sockets) socket.destroy();
  });

  test('a client closed while it connects again stops connecting and emits no error', async () => {
    await setUp();
    const sockets = new Set();
    const server = createServer((socket) => {
      sockets.add(socket);
      socket.on('close', () => sockets.delete(socket));
      const queue = messageQueue(socket);
      (async () => {
        for (let message = await queue.next(); message; message = await queue.next()) {
          if (message.op === 'hello') queue.send({ id: message.id, ok: true, version: '0.1.0' });
          else if (message.op === 'subscribe') queue.send({ id: message.id, ok: true, channel: message.channel });
        }
      })();
    });
    await new Promise((resolve) => server.listen(socketFile(), resolve));

    const { HubClient } = await import(pathToFileURL(join(PLUGIN_ROOT, 'src', 'lib', 'hub-client.mjs')));
    const client = await HubClient.open('fablegate');
    clients.push(client);
    const errors = [];
    client.on('error', (error) => errors.push(error));
    await client.subscribe(CHANNEL, THREAD);
    // The hub the client starts when it connects again fails, which a client still open would emit as `error`.
    writeTokensFile(sandbox, 'fablegate', tokensText(), 0o644);
    const stopped = new Promise((resolve) => server.close(resolve));
    for (const socket of sockets) socket.destroy();
    await stopped;
    await new Promise((resolve) => setTimeout(resolve, 50));
    client.close();

    await new Promise((resolve) => setTimeout(resolve, 2000));
    assert.deepEqual(errors, []);
  });
});
