import { randomBytes } from 'node:crypto';
import { linkSync, lstatSync, renameSync, unlinkSync } from 'node:fs';
import { createServer } from 'node:net';
import { dirname, join } from 'node:path';
import { CHANNEL_ID, loadConfig, normalizeChannel, readTokens } from './lib/config.mjs';
import { Failure } from './lib/errors.mjs';
import { attachLines, messageQueue, tryConnect } from './lib/lines.mjs';
import { runMain } from './lib/main.mjs';
import { ensureHubDirectory, socketPath, WORKSPACE_NAME } from './lib/paths.mjs';
import { compareVersions, pluginVersion, scaled, sleep } from './lib/plugin.mjs';
import { callSlack } from './lib/slack-api.mjs';

const FIRST_RETRY_MS = 1000;
const LONGEST_RETRY_MS = 30000;
const PEER_ANSWER_MS = 2000;
const SOCKET_MODE_READY_MS = 15000;
const CLAIM_RETRY_MS = 100;

function timeout(promise, milliseconds, fallback) {
  return Promise.race([promise, sleep(milliseconds).then(() => fallback)]);
}

function inodeAt(path) {
  try {
    return lstatSync(path).ino;
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
}

function removeIfPresent(path) {
  try {
    unlinkSync(path);
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
}

function threadKey(channel, ts) {
  return `${channel} ${ts}`;
}

function isHumanReply(event) {
  return (
    event?.type === 'message' &&
    typeof event.channel === 'string' &&
    typeof event.thread_ts === 'string' &&
    typeof event.user === 'string' &&
    event.bot_id === undefined &&
    (event.subtype === undefined || event.subtype === 'thread_broadcast')
  );
}

/**
 * The hub's one Socket Mode connection. It reconnects after a `disconnect` envelope, a close or an error, waiting
 * 1 second before the first retry and doubling the wait after each failed attempt up to 30 seconds.
 */
class SocketMode {
  #appToken;
  #onEvent;
  #socket = null;
  #delay = FIRST_RETRY_MS;
  #started = false;
  #stopped = false;
  #timer = null;
  #markReady;

  /** Resolves once the first connection has received Slack's `hello`. */
  ready = new Promise((resolve) => {
    this.#markReady = resolve;
  });

  constructor(appToken, onEvent) {
    this.#appToken = appToken;
    this.#onEvent = onEvent;
  }

  start() {
    if (this.#started) return;
    this.#started = true;
    this.#open();
  }

  async #open() {
    const answer = await callSlack('apps.connections.open', this.#appToken);
    if (this.#stopped) return;
    if (!answer.ok) {
      this.#retry();
      return;
    }
    const socket = new WebSocket(answer.url);
    this.#socket = socket;
    let lost = false;
    const lose = () => {
      if (lost) return;
      lost = true;
      if (this.#socket === socket) this.#socket = null;
      this.#retry();
    };
    socket.addEventListener('message', (message) => this.#receive(socket, message.data));
    socket.addEventListener('close', lose);
    socket.addEventListener('error', lose);
  }

  #retry() {
    if (this.#stopped) return;
    const delay = this.#delay;
    this.#delay = Math.min(delay * 2, LONGEST_RETRY_MS);
    this.#timer = setTimeout(() => this.#open(), scaled(delay));
  }

  #receive(socket, data) {
    let envelope;
    try {
      envelope = JSON.parse(data);
    } catch {
      socket.close();
      return;
    }
    // Slack redelivers an envelope it has no acknowledgement for, so the acknowledgement goes first.
    if (envelope.envelope_id) socket.send(JSON.stringify({ envelope_id: envelope.envelope_id }));
    if (envelope.type === 'hello') {
      this.#delay = FIRST_RETRY_MS;
      this.#markReady();
    } else if (envelope.type === 'disconnect') {
      socket.close();
    } else if (envelope.type === 'events_api') {
      this.#onEvent(envelope.payload?.event);
    }
  }

  /** Closes the connection for good and resolves once it is closed. */
  stop() {
    this.#stopped = true;
    clearTimeout(this.#timer);
    const socket = this.#socket;
    if (!socket || socket.readyState === WebSocket.CLOSED) return Promise.resolve();
    const closed = new Promise((resolve) => socket.addEventListener('close', resolve));
    socket.close();
    return timeout(closed, PEER_ANSWER_MS);
  }
}

/**
 * The one process that talks to Slack for a workspace. It serves clients on the workspace's socket in
 * line-delimited JSON. Each request it answers carries an `id`, which the answer repeats:
 *
 * - `{ op: 'hello', role: 'client' | 'hub', version }` answers `{ ok, version, pid }`.
 * - `{ op: 'post', channel, text, thread_ts? }` answers `{ ok, channel, ts }` or `{ ok: false, error }`.
 * - `{ op: 'subscribe', channel, ts }` answers `{ ok, channel }`; each human reply in the thread then arrives as
 *   `{ op: 'reply', channel, thread_ts, ts, user, text }`.
 *
 * A newer hub takes over from it with `handover`, answered `accepted` or `refused`, and then `claimed` once the
 * newer hub holds the socket path. This hub then sends `state`, forwards each later human reply as `event`, closes
 * its clients and its Socket Mode connection, and exits.
 */
class Hub {
  constructor({ path, tokens, idleMinutes }) {
    this.path = path;
    this.botToken = tokens.botToken;
    this.idleMinutes = idleMinutes;
    this.version = pluginVersion();
    this.clients = new Set();
    this.subscribers = new Map();
    // Replies held for threads the previous hub's clients had subscribed to, until a client subscribes again.
    this.orphans = new Map();
    this.channels = new Map();
    // Replies that arrive during a takeover before the previous hub's state, which says which threads to keep.
    this.early = null;
    this.handingOver = null;
    this.successor = null;
    this.idleTimer = null;
    this.socketMode = new SocketMode(tokens.appToken, (event) => this.onEvent(event));
    this.server = createServer((socket) => this.accept(socket));
    this.finished = new Promise((resolve) => {
      this.finish = resolve;
    });
  }

  async start() {
    ensureHubDirectory();
    // A name no longer than the socket's own, which is at least `?.sock`, so it binds wherever that one does.
    const temporary = join(dirname(this.path), `.${randomBytes(3).toString('hex').slice(0, 5)}`);
    await new Promise((resolve, reject) => {
      this.server.once('error', reject);
      this.server.listen(temporary, resolve);
    });
    await this.claim(temporary);
  }

  // Puts this hub on the socket path: exits when a hub of this version or newer answers there, takes over from an
  // older one, and otherwise links its socket to the path, after removing a socket file nobody answers on.
  async claim(temporary) {
    for (;;) {
      const inode = inodeAt(this.path);
      const peer = await tryConnect(this.path);
      if (peer) {
        const queue = messageQueue(peer);
        queue.send({ id: 1, op: 'hello', role: 'hub', version: this.version });
        const hello = await timeout(queue.next(), PEER_ANSWER_MS, null);
        if (hello?.version) {
          if (compareVersions(this.version, hello.version) <= 0) {
            peer.destroy();
            removeIfPresent(temporary);
            this.finish();
            return;
          }
          if (await this.takeOver(peer, queue, temporary)) return;
          await sleep(CLAIM_RETRY_MS);
          continue;
        }
        peer.destroy();
      }
      if (inode !== null && inodeAt(this.path) === inode) removeIfPresent(this.path);
      try {
        linkSync(temporary, this.path);
      } catch (error) {
        if (error.code === 'EEXIST') continue;
        throw error;
      }
      removeIfPresent(temporary);
      this.socketMode.start();
      this.scheduleIdleExit();
      return;
    }
  }

  // The new hub's Socket Mode connection is open before it asks, so one is open at every moment of the handover.
  async takeOver(peer, queue, temporary) {
    this.early ??= [];
    this.socketMode.start();
    const ready = await timeout(
      this.socketMode.ready.then(() => true),
      SOCKET_MODE_READY_MS,
      false,
    );
    if (!ready) {
      throw new Failure(`the Socket Mode connection did not open within ${SOCKET_MODE_READY_MS / 1000} seconds`);
    }
    queue.send({ id: 2, op: 'handover' });
    const answer = await queue.next();
    if (answer?.op !== 'accepted') {
      peer.destroy();
      this.early = null;
      return false;
    }
    renameSync(temporary, this.path);
    this.scheduleIdleExit();
    queue.send({ op: 'claimed' });
    this.followPredecessor(queue);
    return true;
  }

  async followPredecessor(queue) {
    for (let message = await queue.next(); message; message = await queue.next()) {
      if (message.op === 'state') this.adopt(message);
      else if (message.op === 'event') this.onEvent(message.event);
    }
    this.early = null;
  }

  adopt({ channels, threads }) {
    for (const [name, id] of channels) this.channels.set(name, id);
    for (const key of threads) if (!this.subscribers.get(key)?.size) this.orphans.set(key, []);
    const early = this.early ?? [];
    this.early = null;
    for (const event of early) this.onEvent(event);
  }

  onEvent(event) {
    if (!isHumanReply(event)) return;
    if (this.successor) {
      this.successor({ op: 'event', event });
      return;
    }
    if (this.early) {
      this.early.push(event);
      return;
    }
    const key = threadKey(event.channel, event.thread_ts);
    const subscribers = this.subscribers.get(key);
    if (!subscribers?.size) {
      this.orphans.get(key)?.push(event);
      return;
    }
    for (const connection of subscribers) connection.send(this.replyMessage(event));
  }

  replyMessage({ channel, thread_ts, ts, user, text }) {
    return { op: 'reply', channel, thread_ts, ts, user, text };
  }

  accept(socket) {
    const connection = { socket, role: null, threads: new Set() };
    connection.send = attachLines(socket, (message) => this.receive(connection, message));
    socket.on('error', () => socket.destroy());
    socket.on('close', () => this.drop(connection));
  }

  async receive(connection, message) {
    const answer = (fields) => connection.send({ id: message.id, ...fields });
    try {
      switch (message.op) {
        case 'hello':
          connection.role = message.role === 'hub' ? 'hub' : 'client';
          if (connection.role === 'client') {
            this.clients.add(connection);
            clearTimeout(this.idleTimer);
          }
          answer({ ok: true, version: this.version, pid: process.pid });
          break;
        case 'post':
          answer(await this.post(message));
          break;
        case 'subscribe':
          answer(await this.subscribe(connection, message));
          break;
        case 'handover':
          if (this.handingOver) {
            answer({ op: 'refused' });
          } else {
            this.handingOver = connection;
            clearTimeout(this.idleTimer);
            answer({ op: 'accepted' });
          }
          break;
        case 'claimed':
          if (connection === this.handingOver) await this.handOff(connection);
          break;
        default:
          answer({ ok: false, error: 'unknown_op' });
      }
    } catch (error) {
      answer({ ok: false, error: error.message });
    }
  }

  drop(connection) {
    this.clients.delete(connection);
    for (const key of connection.threads) {
      const subscribers = this.subscribers.get(key);
      subscribers?.delete(connection);
      if (subscribers?.size === 0) this.subscribers.delete(key);
    }
    if (connection === this.handingOver && !this.successor) this.handingOver = null;
    if (connection.role === 'client') this.scheduleIdleExit();
  }

  scheduleIdleExit() {
    clearTimeout(this.idleTimer);
    if (this.idleMinutes > 0 && this.clients.size === 0 && !this.handingOver) {
      this.idleTimer = setTimeout(() => this.finish(), scaled(this.idleMinutes * 60000));
    }
  }

  async handOff(connection) {
    connection.send({ op: 'state', channels: [...this.channels], threads: [...this.subscribers.keys()] });
    this.successor = connection.send;
    for (const client of this.clients) client.socket.destroy();
    this.server.close();
    await this.socketMode.stop();
    connection.send({ op: 'done' });
    await new Promise((resolve) => connection.socket.end(resolve));
    this.finish();
  }

  // A name resolves through conversations.list, walking its pages until the name turns up; every name seen is kept
  // for as long as the hub runs.
  async resolveChannel(channel) {
    const name = normalizeChannel(channel);
    if (CHANNEL_ID.test(name)) return { id: name };
    if (!this.channels.has(name)) {
      let cursor = '';
      do {
        const params = { types: 'public_channel,private_channel', exclude_archived: 'true', limit: '1000' };
        if (cursor) params.cursor = cursor;
        const page = await callSlack('conversations.list', this.botToken, params);
        if (!page.ok) return { error: page.error };
        for (const found of page.channels ?? []) this.channels.set(found.name, found.id);
        cursor = page.response_metadata?.next_cursor ?? '';
      } while (cursor && !this.channels.has(name));
    }
    return this.channels.has(name) ? { id: this.channels.get(name) } : { error: 'channel_name_not_found' };
  }

  async post({ channel, text, thread_ts: threadTs }) {
    const resolved = await this.resolveChannel(channel);
    if (resolved.error) return { ok: false, error: resolved.error };
    const params = { channel: resolved.id, text };
    if (threadTs) params.thread_ts = threadTs;
    const result = await callSlack('chat.postMessage', this.botToken, params);
    if (!result.ok) return { ok: false, error: result.error };
    return { ok: true, channel: result.channel ?? resolved.id, ts: result.ts };
  }

  async subscribe(connection, { channel, ts }) {
    const resolved = await this.resolveChannel(channel);
    if (resolved.error) return { ok: false, error: resolved.error };
    const key = threadKey(resolved.id, ts);
    if (!this.subscribers.has(key)) this.subscribers.set(key, new Set());
    this.subscribers.get(key).add(connection);
    connection.threads.add(key);
    const held = this.orphans.get(key) ?? [];
    this.orphans.delete(key);
    for (const event of held) connection.send(this.replyMessage(event));
    return { ok: true, channel: resolved.id };
  }
}

/** Runs the hub for the workspace named in `args` until it hands over, finds a hub already running, or idles out. */
export function run(args) {
  return runMain(async () => {
    const [workspace] = args;
    if (args.length !== 1 || !WORKSPACE_NAME.test(workspace)) {
      throw new Failure('the hub takes one argument, a workspace name of lowercase letters, digits and hyphens');
    }
    const config = loadConfig();
    const entry = config.workspaces.get(workspace);
    if (!entry) throw new Failure(`workspace ${workspace} is not under workspaces in ${config.path}`);
    const hub = new Hub({
      path: socketPath(workspace),
      tokens: readTokens(entry.tokensPath),
      idleMinutes: config.hubIdleExit,
    });
    await hub.start();
    await hub.finished;
  });
}
