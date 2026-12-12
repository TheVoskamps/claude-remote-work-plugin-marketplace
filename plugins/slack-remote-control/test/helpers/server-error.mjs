// Loaded into a hub with --import: emits an error on every net server 500 ms after it starts listening, as a server
// does for a connection it could not accept.
import { Server } from 'node:net';

const listen = Server.prototype.listen;
Server.prototype.listen = function listenThenFail(...args) {
  this.once('listening', () => {
    setTimeout(() => this.emit('error', new Error('an injected accept failure')), 500).unref();
  });
  return listen.apply(this, args);
};
