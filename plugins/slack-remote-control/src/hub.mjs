// The hub's entry: node <plugin-root>/src/hub.mjs <workspace>.
//
// It checks the running Node against the plugin's engines.node floor before any of the plugin's other modules load,
// in syntax Node 18 parses, so an older Node reports the version it needs instead of failing on what it cannot run.
import { readFileSync } from 'node:fs';

// Any failure nothing else reports, the entry file's own and its modules' loading included, ends as one prefixed
// stderr line and status 1. A failure the hub already reported has set process.exitCode, and gets no second line.
// It repeats errors.mjs's failureLine rather than loading it, so a module that fails to load is reported too.
function fail(error) {
  if (process.exitCode) return;
  process.exitCode = 1;
  const message = (error instanceof Error && error.message) || String(error);
  process.stderr.write(`slack-remote-control: ${message.split(/\s*\n\s*/).join(' ')}\n`, () => process.exit(1));
}
process.on('uncaughtException', fail);
process.on('unhandledRejection', fail);

const manifest = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
const floor = manifest.engines.node.replace(/^>=\s*/, '');
const running = process.versions.node.split('.').map(Number);
const behind = floor
  .split('.')
  .map((part, index) => (running[index] || 0) - Number(part))
  .find((difference) => difference !== 0);

if (behind < 0) {
  process.stderr.write(
    `slack-remote-control: Node ${process.versions.node} is running; Node ${floor} or later is required\n`,
  );
  process.exitCode = 1;
} else {
  import('./hub-server.mjs').then((hub) => hub.run(process.argv.slice(2))).catch(fail);
}
