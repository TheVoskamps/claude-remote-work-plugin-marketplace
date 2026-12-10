import { subscribe, unsubscribe } from 'node:diagnostics_channel';
import { failureLine } from './errors.mjs';
import { scaled, timeout } from './plugin.mjs';
import { callSlack, MALFORMED_TOKEN } from './slack-api.mjs';

const FIRST_RETRY_MS = 1000;
const LONGEST_RETRY_MS = 30000;
const SOCKET_CLOSE_MS = 2000;
// How long a connection may go without a ping from Slack, or without its `hello`, and a request for one without an
// answer.
const SILENCE_MS = 30000;
// WebSocket has no event for a ping; Node's implementation publishes each one here, with the WebSocket it arrived on.
const PING_CHANNEL = 'undici:websocket:ping';

// The errors of apps.connections.open that say the token will not do, as opposed to those that can pass by themselves.
const REFUSALS = new Set([
  MALFORMED_TOKEN,
  'access_denied',
  'account_inactive',
  'enterprise_is_restricted',
  'forbidden_team',
  'invalid_auth',
  'missing_scope',
  'no_permission',
  'not_allowed_token_type',
  'not_authed',
  'team_access_not_granted',
  'team_disabled',
  'token_expired',
  'token_revoked',
  'user_removed_from_team',
]);

/** The text of a failure caused by Slack refusing the app-level token with `error`. */
export function refusalText(error) {
  return `Slack refused the app-level token: ${error}`;
}

/**
 * The connection opened with one app-level token. It reconnects after a `disconnect` envelope, a message that is not
 * JSON, a close, an error, or SILENCE_MS without a ping or without Slack's `hello`. It waits 1 second before the first
 * retry and doubles the wait after each failed attempt up to 30 seconds. An error of apps.connections.open goes to
 * stderr, once for as long as it stays the same.
 */
class Link {
  /** The tokens this link belongs to. Only the `botToken` may change. */
  tokens;

  /** Whether the connection is open and has received Slack's `hello`. */
  connected = false;

  /** The error Slack last refused the token with, or null once it accepts the token. */
  refusal = null;

  /** The error of the last apps.connections.open to finish when Slack refused the token with it, else null. */
  latestRefusal = null;

  #onEvent;
  #onHello;
  #onChange;
  #socket = null;
  #delay = FIRST_RETRY_MS;
  #stopped = false;
  #timer = null;
  #reported = null;

  constructor(tokens, { onEvent, onHello, onChange }) {
    this.tokens = tokens;
    this.#onEvent = onEvent;
    this.#onHello = onHello;
    this.#onChange = onChange;
  }

  async open() {
    const signal = AbortSignal.timeout(Math.ceil(scaled(SILENCE_MS)));
    const answer = await callSlack('apps.connections.open', this.tokens.appToken, {}, signal);
    if (this.#stopped) return;
    if (!answer.ok) {
      this.#fail(answer.error);
      return;
    }
    this.refusal = null;
    this.latestRefusal = null;
    let socket;
    try {
      socket = new WebSocket(answer.url);
    } catch {
      // A url WebSocket refuses, such as one that is missing or not a URL, is a failed attempt like any other.
      this.#fail('invalid_url');
      return;
    }
    this.#follow(socket);
    this.#onChange();
  }

  #fail(error) {
    const refused = REFUSALS.has(error);
    // An error that can pass by itself leaves `refusal`, since it does not say that Slack accepts the token.
    if (refused) this.refusal = error;
    this.latestRefusal = refused ? error : null;
    if (error !== this.#reported) {
      this.#reported = error;
      const text = refused ? refusalText(error) : `the Socket Mode connection could not be opened: ${error}`;
      process.stderr.write(failureLine(text));
    }
    this.#onChange();
    this.#retry();
  }

  #retry() {
    if (this.#stopped) return;
    const delay = this.#delay;
    this.#delay = Math.min(delay * 2, LONGEST_RETRY_MS);
    this.#timer = setTimeout(() => this.open(), scaled(delay));
  }

  // Handles `socket` until it is lost. Losing it never waits for its `close`, which a dead connection does not get.
  #follow(socket) {
    this.#socket = socket;
    let lost = false;
    const lose = () => {
      if (lost) return;
      lost = true;
      clearTimeout(helloTimer);
      clearTimeout(pingTimer);
      unsubscribe(PING_CHANNEL, onPing);
      this.#socket = null;
      this.connected = false;
      socket.close();
      this.#onChange();
      this.#retry();
    };
    const helloTimer = setTimeout(lose, scaled(SILENCE_MS));
    let pingTimer = setTimeout(lose, scaled(SILENCE_MS));
    const onPing = ({ websocket }) => {
      if (websocket !== socket) return;
      clearTimeout(pingTimer);
      pingTimer = setTimeout(lose, scaled(SILENCE_MS));
    };
    subscribe(PING_CHANNEL, onPing);
    socket.addEventListener('close', lose);
    socket.addEventListener('error', lose);
    socket.addEventListener('message', ({ data }) => {
      // Once stopped or lost, an envelope goes unacknowledged, so Slack redelivers it to the connection that replaces
      // this one.
      if (this.#stopped || lost) return;
      let envelope;
      try {
        envelope = JSON.parse(data);
      } catch {
        lose();
        return;
      }
      // Slack redelivers an envelope it has no acknowledgement for, so the acknowledgement goes first.
      if (envelope.envelope_id) socket.send(JSON.stringify({ envelope_id: envelope.envelope_id }));
      if (envelope.type === 'hello') {
        clearTimeout(helloTimer);
        this.#delay = FIRST_RETRY_MS;
        this.#reported = null;
        this.connected = true;
        this.#onHello(this);
      } else if (envelope.type === 'disconnect') {
        lose();
      } else if (envelope.type === 'events_api') {
        this.#onEvent(envelope.payload?.event);
      }
    });
  }

  /** Closes the connection for good and resolves once it is closed, or after SOCKET_CLOSE_MS when it is not by then. */
  stop() {
    this.#stopped = true;
    clearTimeout(this.#timer);
    const socket = this.#socket;
    if (!socket) return Promise.resolve();
    const closed = new Promise((resolve) => socket.addEventListener('close', resolve));
    socket.close();
    return timeout(closed, SOCKET_CLOSE_MS);
  }
}

/**
 * The hub's Socket Mode connection, and the workspace tokens in use with it. `replace` gives it new tokens: it opens a
 * connection with a new app-level token before it closes the one it has, and while Slack refuses the new one it keeps
 * the tokens and the connection it has and goes on trying. `onEvent` gets each event Slack sends, and `onRefused` is
 * called each time `refusal` turns from null to an error.
 */
export class SocketMode {
  #onEvent;
  #onRefused;
  #current;
  // The link of a new app-level token, until its connection is open and it becomes the current one.
  #next = null;
  #stopped = false;
  #refused = false;
  #markReady;

  /** Resolves once the first connection has received Slack's `hello`. */
  ready = new Promise((resolve) => {
    this.#markReady = resolve;
  });

  constructor(tokens, { onEvent, onRefused }) {
    this.#onEvent = onEvent;
    this.#onRefused = onRefused;
    this.#current = this.#link(tokens);
  }

  #link(tokens) {
    return new Link(tokens, {
      onEvent: this.#onEvent,
      onHello: (link) => this.#opened(link),
      onChange: () => this.#update(),
    });
  }

  /**
   * Opens the connection. With `held`, the tokens a previous hub had in use, those are the tokens it has, and the ones
   * it was constructed with replace them as `replace` does.
   */
  start(held) {
    const { tokens } = this.#current;
    if (held) this.#current = this.#link(held);
    this.#current.open();
    this.replace(tokens);
  }

  /** The tokens to call Slack with: the newest ones whose app-level token Slack has not refused, else the held ones. */
  get tokens() {
    return this.#next && this.#next.refusal === null ? this.#next.tokens : this.#current.tokens;
  }

  /** The tokens of the connection it has, which a new app-level token replaces only once its own connection is open. */
  get held() {
    return this.#current.tokens;
  }

  /** Whether a connection is open. */
  get connected() {
    return this.#current.connected;
  }

  /**
   * Slack's error while no connection is open because Slack refuses every app-level token there is, else null. It is
   * null too while the latest attempt with one of them failed with an error that can pass by itself.
   */
  get refusal() {
    if (this.connected || this.#current.latestRefusal === null) return null;
    return this.#next ? this.#next.latestRefusal : this.#current.latestRefusal;
  }

  replace(tokens) {
    if (this.#stopped) return;
    if (tokens.appToken === this.#current.tokens.appToken) {
      this.#current.tokens = tokens;
      this.#next?.stop();
      this.#next = null;
    } else if (tokens.appToken === this.#next?.tokens.appToken) {
      this.#next.tokens = tokens;
    } else {
      this.#next?.stop();
      this.#next = this.#link(tokens);
      this.#next.open();
    }
    this.#update();
  }

  #opened(link) {
    if (link === this.#next) {
      this.#current.stop();
      this.#current = link;
      this.#next = null;
    }
    this.#markReady();
    this.#update();
  }

  #update() {
    if (this.#stopped) return;
    const before = this.#refused;
    this.#refused = this.refusal !== null;
    if (this.#refused && !before) this.#onRefused();
  }

  /** Closes every connection for good, as `Link.stop` does. */
  async stop() {
    this.#stopped = true;
    await Promise.all([this.#current.stop(), this.#next?.stop()]);
  }
}
