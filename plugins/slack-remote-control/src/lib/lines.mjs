import { connect } from 'node:net';

/**
 * Reads line-delimited JSON from `socket`, calling `onMessage` with each message, and returns a function that sends
 * one. A line that is not a JSON object destroys the socket.
 */
export function attachLines(socket, onMessage) {
  let buffer = '';
  socket.setEncoding('utf8');
  socket.on('data', (chunk) => {
    buffer += chunk;
    for (let end = buffer.indexOf('\n'); end !== -1; end = buffer.indexOf('\n')) {
      const line = buffer.slice(0, end);
      buffer = buffer.slice(end + 1);
      if (line === '') continue;
      let message;
      try {
        message = JSON.parse(line);
      } catch {
        message = null;
      }
      if (message === null || typeof message !== 'object' || Array.isArray(message)) {
        socket.destroy();
        return;
      }
      onMessage(message);
    }
  });
  return (message) => {
    if (!socket.destroyed) socket.write(`${JSON.stringify(message)}\n`);
  };
}

/**
 * Wraps `socket` for a strict exchange of messages: `send` writes one, and `next` resolves to the next one that
 * arrives, or to null once the socket has closed.
 */
export function messageQueue(socket) {
  const queue = [];
  const waiters = [];
  let closed = false;
  const send = attachLines(socket, (message) => {
    if (waiters.length > 0) waiters.shift()(message);
    else queue.push(message);
  });
  socket.on('close', () => {
    closed = true;
    for (const waiter of waiters.splice(0)) waiter(null);
  });
  const next = () => {
    if (queue.length > 0) return Promise.resolve(queue.shift());
    if (closed) return Promise.resolve(null);
    return new Promise((resolve) => waiters.push(resolve));
  };
  return { send, next };
}

/** Resolves to a socket connected to the Unix socket at `path`, or to null when nothing accepts there. */
export function tryConnect(path) {
  return new Promise((resolve) => {
    const socket = connect(path);
    socket.once('connect', () => {
      socket.removeAllListeners('error');
      socket.on('error', () => socket.destroy());
      resolve(socket);
    });
    socket.once('error', () => {
      socket.destroy();
      resolve(null);
    });
  });
}
