// The hub's entry: node <plugin-root>/src/hub.mjs <workspace>.
//
// It checks the running Node against the plugin's engines.node floor before any of the plugin's other modules load,
// in syntax Node 18 parses, so an older Node reports the version it needs instead of failing on what it cannot run.
import { readFileSync } from 'node:fs';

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
  const hub = await import('./hub-server.mjs');
  hub.run(process.argv.slice(2));
}
