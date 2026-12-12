// A mock of the Slack Web API and its Socket Mode WebSocket endpoint, on 127.0.0.1, for the plugin's tests.
import { createHash } from 'node:crypto';
import { createServer } from 'node:http';

const WEBSOCKET_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';
const PING_INTERVAL_MS = 20;
// The payload of the pings `mock.ping` sends, which tells their pongs from those of the pings every socket gets.
const COUNTED_PING = Buffer.from('counted');

function encodeFrame(opcode, payload) {
  const { length } = payload;
  let header;
  if (length < 126) {
    header = Buffer.from([0x80 | opcode, length]);
  } else if (length < 65536) {
    header = Buffer.alloc(4);
    header[1] = 126;
    header.writeUInt16BE(length, 2);
  } else {
    header = Buffer.alloc(10);
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(length), 2);
  }
  header[0] = 0x80 | opcode;
  return Buffer.concat([header, payload]);
}

// Splits complete client frames off the front of `buffer`; returns the frames and what is left.
function decodeFrames(buffer) {
  const frames = [];
  let rest = buffer;
  while (rest.length >= 2) {
    const opcode = rest[0] & 0x0f;
    const masked = (rest[1] & 0x80) !== 0;
    let length = rest[1] & 0x7f;
    let offset = 2;
    if (length === 126) {
      if (rest.length < 4) break;
      length = rest.readUInt16BE(2);
      offset = 4;
    } else if (length === 127) {
      if (rest.length < 10) break;
      length = Number(rest.readBigUInt64BE(2));
      offset = 10;
    }
    const mask = masked ? rest.subarray(offset, offset + 4) : null;
    if (masked) offset += 4;
    if (rest.length < offset + length) break;
    const payload = Buffer.from(rest.subarray(offset, offset + length));
    if (mask) for (let i = 0; i < payload.length; i += 1) payload[i] ^= mask[i % 4];
    frames.push({ opcode, payload });
    rest = rest.subarray(offset + length);
  }
  return { frames, rest };
}

/**
 * Starts the mock. `channels` lists `{ id, name, member, archived }`, and stays the mock's `channels`, which a test
 * may change; `pageSize` is how many channels a conversations.list page holds. The returned object records every Web
 * API request, post, acknowledgement and WebSocket, and has methods to send Socket Mode envelopes and pings. Every
 * WebSocket is pinged every 20 ms until its `silent` is true.
 */
export async function startMockSlack({
  botToken,
  appToken,
  team = 'Fablegate',
  botUser = 'U0BOTUSER',
  channels = [],
  pageSize = 2,
}) {
  const mock = {
    requests: [],
    posts: [],
    acks: [],
    sockets: [],
    // The tokens Slack accepts; any other is refused with invalid_auth.
    botTokens: new Set([botToken]),
    appTokens: new Set([appToken]),
    // How many of the next WebSockets get no `hello`.
    hellosWithheld: 0,
    connectionsOpenFailures: 0,
    // Bodies apps.connections.open answers with, as they stand and with status 200, before it answers normally.
    connectionsOpenBodies: [],
    // While true, each apps.connections.open request has its connection cut without an answer.
    connectionsOpenCut: false,
    // A promise per Web API method, which each answer to that method waits for after the request is recorded, or a
    // function of the request's token that returns the promise for it.
    holds: new Map(),
    // Requests to answer with HTTP status 429, each `{ method, cursor, retryAfter }` and used once: the next request to
    // `method`, with `cursor` when that is given, gets a `Retry-After` header of `retryAfter` when that is given.
    rateLimits: [],
    channels,
    // A promise the answer to each WebSocket close waits for, which keeps the closing connection open until then.
    closeHold: null,
    // How many times the number of open sockets fell to zero after the first one opened.
    gaps: 0,
    url: '',
  };
  let nextTs = 1;
  let nextEnvelope = 1;

  const handlers = {
    'auth.test': (token) =>
      mock.botTokens.has(token) ? { ok: true, team, user_id: botUser } : { ok: false, error: 'invalid_auth' },
    'apps.connections.open': (token) => {
      if (!mock.appTokens.has(token)) return { ok: false, error: 'invalid_auth' };
      if (mock.connectionsOpenFailures > 0) {
        mock.connectionsOpenFailures -= 1;
        return { ok: false, error: 'internal_error' };
      }
      return { ok: true, url: `${mock.url.replace(/^http/, 'ws')}link?token=${encodeURIComponent(token)}` };
    },
    'chat.postMessage': (token, params) => {
      if (!mock.botTokens.has(token)) return { ok: false, error: 'invalid_auth' };
      const channel = channels.find((candidate) => candidate.id === params.channel);
      if (!channel) return { ok: false, error: 'channel_not_found' };
      if (channel.archived) return { ok: false, error: 'is_archived' };
      if (!channel.member) return { ok: false, error: 'not_in_channel' };
      const ts = `${1700000000 + nextTs}.000100`;
      nextTs += 1;
      mock.posts.push({ channel: channel.id, text: params.text, thread_ts: params.thread_ts, ts });
      return { ok: true, channel: channel.id, ts };
    },
    'conversations.list': (token, params) => {
      if (!mock.botTokens.has(token)) return { ok: false, error: 'invalid_auth' };
      if (params.types !== 'public_channel,private_channel') return { ok: false, error: 'unexpected_types' };
      const listed = channels.filter(({ archived }) => !archived || params.exclude_archived !== 'true');
      const start = Number(params.cursor || 0);
      const end = start + pageSize;
      return {
        ok: true,
        channels: listed.slice(start, end).map(({ id, name }) => ({ id, name })),
        response_metadata: { next_cursor: end < listed.length ? String(end) : '' },
      };
    },
  };

  const server = createServer((request, response) => {
    let body = '';
    request.setEncoding('utf8');
    request.on('data', (chunk) => {
      body += chunk;
    });
    request.on('end', async () => {
      const method = new URL(request.url, mock.url).pathname.replace(/^\/api\//, '');
      const token = (request.headers.authorization ?? '').replace(/^Bearer /, '');
      const params = Object.fromEntries(new URLSearchParams(body));
      mock.requests.push({ method, token, params, at: Date.now() });
      const hold = mock.holds.get(method);
      await (typeof hold === 'function' ? hold(token) : hold);
      const limit = mock.rateLimits.findIndex(
        (candidate) =>
          candidate.method === method && (candidate.cursor === undefined || candidate.cursor === (params.cursor ?? '')),
      );
      if (limit !== -1) {
        const [{ retryAfter }] = mock.rateLimits.splice(limit, 1);
        response.writeHead(429, retryAfter === undefined ? {} : { 'retry-after': String(retryAfter) });
        response.end();
        return;
      }
      if (method === 'apps.connections.open' && mock.connectionsOpenCut) {
        request.socket.destroy();
        return;
      }
      if (method === 'apps.connections.open' && mock.appTokens.has(token) && mock.connectionsOpenBodies.length > 0) {
        response.writeHead(200, { 'content-type': 'text/html' });
        response.end(mock.connectionsOpenBodies.shift());
        return;
      }
      const handler = handlers[method];
      const answer = handler ? handler(token, params) : { ok: false, error: 'unknown_method' };
      response.writeHead(200, { 'content-type': 'application/json' });
      response.end(JSON.stringify(answer));
    });
  });

  server.on('upgrade', (request, socket) => {
    const accept = createHash('sha1')
      .update(`${request.headers['sec-websocket-key']}${WEBSOCKET_GUID}`)
      .digest('base64');
    socket.write(
      `HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`,
    );
    const token = new URL(request.url, mock.url).searchParams.get('token');
    const connection = { socket, token, openedAt: Date.now(), closedAt: null, pongs: 0, silent: false };
    mock.sockets.push(connection);
    const pings = setInterval(() => {
      if (!connection.silent && socket.writable) socket.write(encodeFrame(9, Buffer.alloc(0)));
    }, PING_INTERVAL_MS);
    let buffer = Buffer.alloc(0);
    socket.on('data', (chunk) => {
      const { frames, rest } = decodeFrames(Buffer.concat([buffer, chunk]));
      buffer = rest;
      for (const { opcode, payload } of frames) {
        if (opcode === 1) {
          const message = JSON.parse(payload.toString('utf8'));
          if (message.envelope_id) mock.acks.push(message.envelope_id);
        } else if (opcode === 8) {
          Promise.resolve(mock.closeHold).then(() => socket.end(encodeFrame(8, payload)));
        } else if (opcode === 9) {
          socket.write(encodeFrame(10, payload));
        } else if (opcode === 10 && payload.equals(COUNTED_PING)) {
          connection.pongs += 1;
        }
      }
    });
    socket.on('error', () => socket.destroy());
    // An HTTP server's sockets allow half-open connections, so the peer's FIN alone does not close one.
    socket.on('end', () => socket.end());
    socket.on('close', () => {
      clearInterval(pings);
      connection.closedAt = Date.now();
      if (mock.openSockets().length === 0) mock.gaps += 1;
    });
    if (mock.hellosWithheld > 0) mock.hellosWithheld -= 1;
    else socket.write(encodeFrame(1, Buffer.from(JSON.stringify({ type: 'hello' }))));
  });

  mock.openSockets = () => mock.sockets.filter((connection) => connection.closedAt === null);

  // Resolves to the most recently opened socket that is still open, waiting up to 5 seconds for one.
  async function latestSocket() {
    const deadline = Date.now() + 5000;
    while (mock.openSockets().length === 0) {
      if (Date.now() > deadline) throw new Error('no Socket Mode connection is open');
      await new Promise((resolve) => setTimeout(resolve, 20));
    }
    return mock.openSockets().at(-1);
  }

  /** Sends an envelope to `connection`, or to the most recently opened open socket. */
  mock.send = async (envelope, connection) => {
    (connection ?? (await latestSocket())).socket.write(encodeFrame(1, Buffer.from(JSON.stringify(envelope))));
  };

  /** Sends a message event, as Slack's events_api envelope, and resolves to its envelope_id once sent. */
  mock.sendEvent = async (event, connection) => {
    const envelopeId = `envelope-${nextEnvelope}`;
    nextEnvelope += 1;
    await mock.send({ envelope_id: envelopeId, type: 'events_api', payload: { event } }, connection);
    return envelopeId;
  };

  /** Pings `connection`. Its `pongs` grows once the peer has read the ping, and so everything sent on it before. */
  mock.ping = (connection) => connection.socket.write(encodeFrame(9, COUNTED_PING));

  mock.calls = (method) => mock.requests.filter((request) => request.method === method);

  mock.close = () => {
    for (const { socket } of mock.sockets) socket.destroy();
    server.closeAllConnections();
    return new Promise((resolve) => server.close(resolve));
  };

  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  mock.url = `http://127.0.0.1:${server.address().port}/api/`;
  return mock;
}
