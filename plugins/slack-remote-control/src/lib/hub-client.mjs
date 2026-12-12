import { spawn } from 'node:child_process';
import { EventEmitter } from 'node:events';
import { closeSync, fstatSync, openSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { claimLockHeld } from './claim-lock.mjs';
import { Failure, PREFIX } from './errors.mjs';
import { attachLines, tryConnect } from './lines.mjs';
import { ensureHubDirectory, socketPath } from './paths.mjs';
import { compareVersions, PLUGIN_ROOT, pluginVersion, sleep, timeout } from './plugin.mjs';

const START_TIMEOUT_MS = 5000;
const REPLACE_TIMEOUT_MS = 15000;
const RETRY_INTERVAL_MS = 100;

// Starts this plugin's hub detached, with its stderr appended to `<state-dir>/hub/<workspace>.log`, and returns a
// record of whether and how it exited and of the log's length before the hub wrote to it.
function startHub(workspace) {
  const logPath = join(ensureHubDirectory(), `${workspace}.log`);
  const log = openSync(logPath, 'a', 0o600);
  const logOffset = fstatSync(log).size;
  const child = spawn(process.execPath, [join(PLUGIN_ROOT, 'src', 'hub.mjs'), workspace], {
    detached: true,
    stdio: ['ignore', 'ignore', log],
  });
  closeSync(log);
  child.unref();
  const started = { logPath, logOffset, exited: false, status: null };
  child.on('exit', (code) => Object.assign(started, { exited: true, status: code ?? 1 }));
  child.on('error', (error) => Object.assign(started, { exited: true, status: 1, error }));
  return started;
}

// The hub writes its failure as one prefixed line; a client relays that line as its own failure. Only what was
// written after this client started the hub is read, so a line an earlier hub left is never relayed.
function hubFailure(started, workspace) {
  const written = readFileSync(started.logPath).subarray(started.logOffset).toString('utf8');
  const last = written.split('\n').filter(Boolean).at(-1);
  if (last?.startsWith(PREFIX)) return new Failure(last.slice(PREFIX.length).trim());
  const cause = started.error ? `could not start: ${started.error.message}` : `exited with status ${started.status}`;
  return new Failure(`the hub for workspace ${workspace} ${cause}`);
}

/**
 * A connection to a workspace's hub. `open` reaches the running hub, starting one when none answers and replacing
 * one older than this plugin. When the connection closes the client connects again the same way and subscribes
 * again to its threads; a failure to do so is emitted as `error`, unless `close` was called first. So is the hub's
 * report that no reply can arrive because Slack refuses the app-level token. Each human reply in a subscribed thread is
 * emitted as `reply`: `{ channel, thread_ts, ts, user, text }`.
 */
export class HubClient extends EventEmitter {
  #workspace;
  #path;
  #version = pluginVersion();
  #socket = null;
  #send = null;
  #adopted = null;
  #pending = new Map();
  #nextId = 1;
  #threads = new Map();
  #closed = false;

  /** The hub's answer to this client's hello: `{ version, pid }`. */
  hub = null;

  constructor(workspace) {
    super();
    this.#workspace = workspace;
    this.#path = socketPath(workspace);
  }

  /** Resolves to a client connected to the workspace's hub, or rejects with a Failure. */
  static async open(workspace) {
    const client = new HubClient(workspace);
    await client.#connect();
    return client;
  }

  // Gives up 5 seconds after it begins, or 15 after starting a hub to replace an older one, and no sooner than that
  // long after it last saw a running hub holding the claim lock, since a hub waiting for that lock can claim the path
  // only once the holder lets go.
  async #connect() {
    let deadline = Date.now() + START_TIMEOUT_MS;
    let started = null;
    let replacing = false;
    // Throws the Failure that ends the wait for a hub, once there is one.
    const checkWait = () => {
      if (this.#closed) throw new Failure('the client is closed');
      if (started?.exited && started.status !== 0) throw hubFailure(started, this.#workspace);
      if (claimLockHeld(this.#path)) {
        deadline = Math.max(deadline, Date.now() + (replacing ? REPLACE_TIMEOUT_MS : START_TIMEOUT_MS));
      }
      if (Date.now() > deadline) throw new Failure(`no hub for workspace ${this.#workspace} answered on ${this.#path}`);
    };
    for (;;) {
      if (this.#closed) throw new Failure('the client is closed');
      const socket = await tryConnect(this.#path);
      if (socket) {
        // A connection destroyed while its answer was read, such as by a line that is not JSON after it, has its
        // `close` still to come. It counts as one that closed without answering, so it is never adopted and nothing
        // is sent on it.
        const answer = await this.#greet(socket, checkWait);
        const hub = socket.destroyed ? null : answer;
        if (hub && typeof hub.version !== 'string') {
          socket.destroy();
          throw new Failure(`something other than a hub answers on ${this.#path}`);
        }
        if (hub && compareVersions(this.#version, hub.version) <= 0) {
          this.#adopted = socket;
          this.hub = { version: hub.version, pid: hub.pid };
          return;
        }
        socket.destroy();
        if (hub && !replacing) {
          replacing = true;
          started = startHub(this.#workspace);
          deadline = Date.now() + REPLACE_TIMEOUT_MS;
        }
      } else if (!started || (started.exited && started.status === 0)) {
        // A hub this client started that exited 0 left the path to another hub, which may have gone since. One that
        // exited with another status is the failure `checkWait` throws.
        started = startHub(this.#workspace);
      }
      checkWait();
      await sleep(RETRY_INTERVAL_MS);
    }
  }

  // Resolves to the hub's hello answer, or to null when the socket closes first; any other error rejects. A stopped hub
  // accepts a connection and never answers on it, so `checkWait` runs while there is no answer, and what it throws
  // destroys the socket and rejects.
  async #greet(socket, checkWait) {
    this.#socket = socket;
    this.#send = attachLines(socket, (message) => this.#receive(message));
    socket.on('close', () => this.#lost(socket));
    const answered = this.request({ op: 'hello', role: 'client', version: this.#version }).catch((error) => {
      if (error instanceof Failure) return null;
      throw error;
    });
    for (;;) {
      const answer = await timeout(answered, RETRY_INTERVAL_MS, undefined);
      if (answer !== undefined) return answer;
      try {
        checkWait();
      } catch (error) {
        socket.destroy();
        throw error;
      }
    }
  }

  #receive(message) {
    if (message.op === 'reply') {
      this.emit('reply', message);
      return;
    }
    if (message.op === 'failed') {
      if (!this.#closed) this.emit('error', new Failure(message.error));
      return;
    }
    const entry = this.#pending.get(message.id);
    if (!entry) return;
    this.#pending.delete(message.id);
    entry.resolve(message);
  }

  #lost(socket) {
    for (const [id, entry] of this.#pending) {
      if (entry.socket !== socket) continue;
      this.#pending.delete(id);
      entry.reject(new Failure('the connection to the hub closed'));
    }
    if (socket !== this.#adopted || this.#closed) return;
    this.#adopted = null;
    this.#connect()
      .then(async () => {
        const adopted = this.#adopted;
        // A client closed while it connected again keeps no connection.
        if (this.#closed) {
          adopted.end();
          return;
        }
        try {
          await Promise.all([...this.#threads.values()].map(({ channel, ts }) => this.subscribe(channel, ts)));
        } catch (error) {
          // A connection that closed during these subscriptions, or was destroyed and has its `close` still to come,
          // has a reconnect of its own, which subscribes again. A refusal on a live connection is rethrown.
          if (adopted !== this.#adopted || adopted.destroyed || this.#closed) return;
          throw error;
        }
      })
      .catch((error) => {
        if (!this.#closed) this.emit('error', error);
      });
  }

  /**
   * Sends one request to the hub and resolves to its answer, which carries `ok` and, on failure, `error`. Rejects
   * with a Failure when the connection is closed already or closes before the answer arrives.
   */
  request(message) {
    const socket = this.#socket;
    if (!socket || socket.destroyed) return Promise.reject(new Failure('the connection to the hub closed'));
    const id = this.#nextId;
    this.#nextId += 1;
    return new Promise((resolve, reject) => {
      this.#pending.set(id, { resolve, reject, socket });
      this.#send({ ...message, id });
    });
  }

  /**
   * Subscribes to the thread whose root message is `ts` in `channel`, a channel ID or name, and keeps the thread
   * to subscribe to again after a reconnect. Throws a Failure naming the thread when the hub refuses.
   */
  async subscribe(channel, ts) {
    const answer = await this.request({ op: 'subscribe', channel, ts });
    if (!answer.ok) throw new Failure(`the hub could not subscribe to thread ${ts} in ${channel}: ${answer.error}`);
    this.#threads.set(`${answer.channel} ${ts}`, { channel: answer.channel, ts });
  }

  /** Closes the connection for good. */
  close() {
    this.#closed = true;
    this.#socket?.end();
  }
}
