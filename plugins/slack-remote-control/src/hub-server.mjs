import { randomBytes } from 'node:crypto';
import { linkSync, lstatSync, renameSync } from 'node:fs';
import { createServer } from 'node:net';
import { dirname, join } from 'node:path';
import { recordOwner, removeIfPresent, socketOwnerRunning, withClaimLock } from './lib/claim-lock.mjs';
import { CHANNEL_ID, loadConfig, normalizeChannel, readTokens } from './lib/config.mjs';
import { Failure } from './lib/errors.mjs';
import { attachLines, messageQueue, tryConnect } from './lib/lines.mjs';
import { runMain } from './lib/main.mjs';
import { ensureHubDirectory, socketPath, WORKSPACE_NAME } from './lib/paths.mjs';
import { compareVersions, pluginVersion, scaled, sleep } from './lib/plugin.mjs';
import { callSlack } from './lib/slack-api.mjs';

const FIRST_RETRY_MS = 1000;
const LONGEST_RETRY_MS = 30000;
const SOCKET_CLOSE_MS = 2000;
const CLIENT_CLOSE_MS = 2000;
const SOCKET_MODE_READY_MS = 15000;
const CLAIM_RETRY_MS = 100;
// Longer than a client that is retrying when this hub claims the path takes to reach it and subscribe again.
const RECONNECT_GRACE_MS = 30000;

function timeout(promise, milliseconds, fallback) {
  return Promise.race([promise, sleep(milliseconds).then(() => fallback)]);
}

// The file at `path`, as a string that changes when another file is put there, or null when there is none. The change
// time is part of it because an inode number can be reused once its file is removed.
function fileAt(path) {
  try {
    const { dev, ino, ctimeMs } = lstatSync(path);
    return `${dev} ${ino} ${ctimeMs}`;
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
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
    let socket;
    try {
      socket = new WebSocket(answer.url);
    } catch {
      // A url WebSocket refuses, such as one that is missing or not a URL, is a failed attempt like any other.
      this.#retry();
      return;
    }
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
    // Once stopped, an envelope goes unacknowledged, so Slack redelivers it to the connection that replaces this one.
    if (this.#stopped) return;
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
    return timeout(closed, SOCKET_CLOSE_MS);
  }
}

/**
 * The one process that talks to Slack for a workspace. It serves clients on the workspace's socket in
 * line-delimited JSON. Each request it answers carries an `id`, which the answer repeats:
 *
 * - `{ op: 'hello', role: 'client' | 'hub', version }` answers `{ ok, version, pid }`.
 * - `{ op: 'post', channel, text, thread_ts? }` answers `{ ok, channel, ts }` or `{ ok: false, error }`.
 * - `{ op: 'subscribe', channel, ts }` answers `{ ok, channel }` or `{ ok: false, error }`; each human reply in the
 *   thread then arrives as `{ op: 'reply', channel, thread_ts, ts, user, text }`.
 *
 * Any other op answers `{ ok: false, error: 'unknown_op' }`.
 *
 * A newer hub takes over from it with `handover`, answered `accepted`, or `refused` while this hub is handing over
 * to another or still taking over from its own predecessor, and then `claimed` once the newer hub holds the socket
 * path. This hub then sends `state`, forwards each later human reply as `event`, closes its clients and its Socket
 * Mode connection, sends `done`, and exits.
 */
class Hub {
  constructor({ path, tokens, idleMinutes }) {
    this.path = path;
    this.botToken = tokens.botToken;
    this.idleMinutes = idleMinutes;
    this.version = pluginVersion();
    this.clients = new Set();
    this.subscribers = new Map();
    // Replies held until a client subscribes again, for threads the previous hub's clients had subscribed to or it held
    // replies for, and for those in `graceThreads`; a handover passes them on.
    this.orphans = new Map();
    // While set, the threads held in `orphans` only because a reply arrived in them in the 30 seconds after this hub
    // claimed the path, when its clients may not have subscribed again yet; they are dropped once that time is up.
    this.graceThreads = null;
    this.channels = new Map();
    // Replies that arrive during a takeover before the previous hub's state, which says which threads to keep.
    this.early = null;
    // True from an accepted handover until the previous hub's connection closes, after its `done`.
    this.predecessor = false;
    this.handingOver = null;
    this.successor = null;
    // Stops refreshing this hub's owner record; set once this hub has recorded itself as the socket's owner.
    this.releaseOwner = null;
    this.idleTimer = null;
    this.socketMode = new SocketMode(tokens.appToken, (event) => this.onEvent(event));
    this.server = createServer((socket) => this.accept(socket));
    this.finished = new Promise((resolve) => {
      this.finish = resolve;
    });
  }

  // Listens on a temporary socket beside the socket path, then claims the path for it. Rejects when the listen fails
  // or the claim throws.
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
  // older one, fails when something other than a hub answers there, and otherwise links its socket to the path,
  // after removing a socket file nobody answers on. A peer that accepts the connection is live however long it takes
  // to answer; only a connection that fails makes the socket file one nobody answers on, and that is checked again
  // under the claim lock before the file is replaced. A hub whose connection queue is full fails a connection too, so
  // while the hub recorded as owning the socket file still runs, this hub leaves the file and exits as it does when a
  // hub answers. Every change to the socket path and its owner record is made under that lock.
  async claim(temporary) {
    for (;;) {
      // Read before connecting, so a file put there after the peer accepted never passes for the peer's.
      const peerFile = fileAt(this.path);
      const peer = await tryConnect(this.path);
      if (peer) {
        const queue = messageQueue(peer);
        queue.send({ id: 1, op: 'hello', role: 'hub', version: this.version });
        const hello = await queue.next();
        if (hello && !hello.version) {
          peer.destroy();
          throw new Failure(`something other than a hub answers on ${this.path}`);
        }
        if (hello) {
          if (compareVersions(this.version, hello.version) <= 0) {
            peer.destroy();
            removeIfPresent(temporary);
            this.finish();
            return;
          }
          if (await this.takeOver(queue, temporary, peerFile)) return;
        }
        // The peer closed the connection without answering, refused the handover, or no longer holds the path; look at
        // the path again.
        peer.destroy();
        await sleep(CLAIM_RETRY_MS);
        continue;
      }
      const outcome = await withClaimLock(this.path, `${temporary}.lock`, async () => {
        const again = await tryConnect(this.path);
        if (again) {
          again.destroy();
          return 'answered';
        }
        if (fileAt(this.path) !== null && socketOwnerRunning(this.path)) return 'owned';
        this.releaseOwner = recordOwner(this.path, `${temporary}.owner`);
        removeIfPresent(this.path);
        linkSync(temporary, this.path);
        return 'linked';
      });
      if (outcome === 'answered') continue;
      if (outcome === 'owned') {
        removeIfPresent(temporary);
        this.finish();
        return;
      }
      removeIfPresent(temporary);
      this.beginGrace();
      this.socketMode.start();
      this.scheduleIdleExit();
      return;
    }
  }

  // The new hub opens its Socket Mode connection once the older hub has accepted, and claims the path only once that
  // connection is open, so one is open at every moment of the handover and a refused hub never opens one. It holds the
  // claim lock from before it opens that connection until it has claimed the path, and opens it only while the path
  // still holds `peerFile`, the older hub's socket, so no other hub can claim the path in between, even one that
  // finds the older hub dead, and this hub never opens a connection it must give up to another hub. Resolves to false
  // when the older hub refuses or closes the connection, or the path no longer holds its socket.
  async takeOver(queue, temporary, peerFile) {
    queue.send({ id: 2, op: 'handover' });
    const answer = await queue.next();
    if (answer?.op !== 'accepted') return false;
    const claimed = await withClaimLock(this.path, `${temporary}.lock`, async () => {
      if (fileAt(this.path) !== peerFile) return false;
      this.predecessor = true;
      this.early = [];
      this.socketMode.start();
      const ready = await timeout(
        this.socketMode.ready.then(() => true),
        SOCKET_MODE_READY_MS,
        false,
      );
      if (!ready) {
        await this.socketMode.stop();
        removeIfPresent(temporary);
        throw new Failure(`the Socket Mode connection did not open within ${SOCKET_MODE_READY_MS / 1000} seconds`);
      }
      this.releaseOwner = recordOwner(this.path, `${temporary}.owner`);
      renameSync(temporary, this.path);
      return true;
    });
    if (!claimed) return false;
    this.beginGrace();
    queue.send({ op: 'claimed' });
    this.followPredecessor(queue);
    return true;
  }

  async followPredecessor(queue) {
    for (let message = await queue.next(); message; message = await queue.next()) {
      if (message.op === 'state') this.adopt(message);
      else if (message.op === 'event') this.onEvent(message.event);
    }
    this.predecessor = false;
    this.releaseEarly();
    this.scheduleIdleExit();
  }

  // Takes over the previous hub's state: the channel names it resolved, the threads its clients had subscribed to or
  // it held replies for, and those held replies.
  adopt({ channels, threads, held = [] }) {
    for (const [name, id] of channels) this.channels.set(name, id);
    for (const key of threads) {
      this.graceThreads?.delete(key);
      if (!this.subscribers.get(key)?.size && !this.orphans.has(key)) this.orphans.set(key, []);
    }
    for (const [key, events] of held) for (const event of events) this.deliver(key, event);
    this.releaseEarly();
  }

  // Handles the replies held back until the previous hub's state arrived, or until it went without sending any.
  releaseEarly() {
    const early = this.early ?? [];
    this.early = null;
    for (const event of early) this.onEvent(event);
  }

  onEvent(event) {
    if (!isHumanReply(event)) return;
    // Held back until the previous hub's state arrives, so a reply in a thread only that hub knew of is kept.
    if (this.early) {
      this.early.push(event);
      return;
    }
    if (this.successor) {
      this.successor({ op: 'event', event });
      return;
    }
    this.deliver(threadKey(event.channel, event.thread_ts), event);
  }

  // Opens the 30 seconds in which a reply in any thread with no subscriber is held, so a reply that arrives before a
  // client of a hub that died, or of the hub this one took over from, has subscribed again reaches it once it has.
  beginGrace() {
    this.graceThreads = new Set();
    setTimeout(() => {
      for (const key of this.graceThreads) this.orphans.delete(key);
      this.graceThreads = null;
    }, scaled(RECONNECT_GRACE_MS)).unref();
  }

  // Sends a reply to the thread's subscribers. A thread with none has the reply held when its replies are held already
  // or the 30 seconds `beginGrace` opens have not run out, and dropped otherwise.
  deliver(key, event) {
    const subscribers = this.subscribers.get(key);
    if (!subscribers?.size) {
      if (this.graceThreads && !this.orphans.has(key)) {
        this.orphans.set(key, []);
        this.graceThreads.add(key);
      }
      this.orphans.get(key)?.push(event);
      return;
    }
    for (const connection of subscribers) connection.send(this.replyMessage(event));
  }

  replyMessage({ channel, thread_ts, ts, user, text }) {
    return { op: 'reply', channel, thread_ts, ts, user, text };
  }

  accept(socket) {
    // `unanswered` counts the requests received and not yet answered; `onAnswered` holds what waits for it to be 0.
    const connection = { socket, role: null, threads: new Set(), unanswered: 0, onAnswered: [] };
    connection.send = attachLines(socket, (message) => this.receive(connection, message));
    socket.on('error', () => socket.destroy());
    socket.on('close', () => this.drop(connection));
  }

  async receive(connection, message) {
    const answer = (fields) => connection.send({ id: message.id, ...fields });
    connection.unanswered += 1;
    try {
      await this.handle(connection, message, answer);
    } finally {
      connection.unanswered -= 1;
      if (connection.unanswered === 0) for (const resolve of connection.onAnswered.splice(0)) resolve();
    }
  }

  async handle(connection, message, answer) {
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
          // Until its own predecessor is done this hub lacks that hub's state, so it has none whole to hand on.
          if (this.handingOver || this.predecessor) {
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
    // A hub that closes before claiming the path leaves this one serving, idle timer included.
    if (connection === this.handingOver && !this.successor) {
      this.handingOver = null;
      this.scheduleIdleExit();
    }
    if (connection.role === 'client') this.scheduleIdleExit();
  }

  scheduleIdleExit() {
    clearTimeout(this.idleTimer);
    if (this.idleMinutes > 0 && this.clients.size === 0 && !this.handingOver && !this.predecessor) {
      this.idleTimer = setTimeout(() => this.finish(), scaled(this.idleMinutes * 60000));
    }
  }

  async handOff(connection) {
    connection.send({
      op: 'state',
      channels: [...this.channels],
      threads: [...new Set([...this.subscribers.keys(), ...this.orphans.keys()])],
      held: [...this.orphans].filter(([, events]) => events.length > 0),
    });
    this.successor = connection.send;
    this.releaseOwner?.();
    const clientsClosed = Promise.all([...this.clients].map((client) => this.closeClient(client)));
    this.server.close();
    await this.socketMode.stop();
    connection.send({ op: 'done' });
    await new Promise((resolve) => connection.socket.end(resolve));
    await clientsClosed;
    this.finish();
  }

  // Closes a client's connection once every request it sent is answered and every write to it is flushed, so a client
  // that reads slowly, or waits on an answer from Slack, still gets it. One that takes longer than CLIENT_CLOSE_MS is
  // closed regardless and loses what is still pending.
  async closeClient(connection) {
    const { socket } = connection;
    if (socket.destroyed) return;
    const closed = new Promise((resolve) => socket.once('close', resolve));
    const answered =
      connection.unanswered === 0 ? Promise.resolve() : new Promise((resolve) => connection.onAnswered.push(resolve));
    const ended = answered.then(() => {
      if (!socket.destroyed) socket.end();
      return closed;
    });
    await timeout(ended, CLIENT_CLOSE_MS);
    socket.destroy();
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
    this.graceThreads?.delete(key);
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
