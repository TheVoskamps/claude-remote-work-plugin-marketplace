import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

/** The plugin's root directory, the one holding `.claude-plugin/plugin.json`. */
export const PLUGIN_ROOT = dirname(dirname(dirname(fileURLToPath(import.meta.url))));

/** The `version` in the plugin's `plugin.json`. */
export function pluginVersion() {
  return JSON.parse(readFileSync(join(PLUGIN_ROOT, '.claude-plugin', 'plugin.json'), 'utf8')).version;
}

/** Compares two dotted numeric versions: negative when `a` is lower, positive when higher, 0 when equal. */
export function compareVersions(a, b) {
  const left = a.split('.').map(Number);
  const right = b.split('.').map(Number);
  for (let i = 0; i < Math.max(left.length, right.length); i += 1) {
    const difference = (left[i] || 0) - (right[i] || 0);
    if (difference !== 0) return difference;
  }
  return 0;
}

/**
 * Returns a duration in milliseconds multiplied by `SLACK_REMOTE_CONTROL_TIME_SCALE` when that is a positive number,
 * so the tests can run the hour, ten-minute, idle and reconnect waits in a fraction of the time.
 */
export function scaled(milliseconds) {
  const scale = Number(process.env.SLACK_REMOTE_CONTROL_TIME_SCALE);
  return scale > 0 ? milliseconds * scale : milliseconds;
}

/** Resolves after `milliseconds`. */
export function sleep(milliseconds) {
  return new Promise((resolve) => setTimeout(resolve, milliseconds));
}
