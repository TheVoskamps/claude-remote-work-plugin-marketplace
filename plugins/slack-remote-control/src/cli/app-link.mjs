import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { print, runMain } from '../lib/main.mjs';
import { PLUGIN_ROOT } from '../lib/plugin.mjs';

/** Prints the link that creates the plugin's Slack app from `slack-app-manifest.yaml`, which it reads as text. */
export function run() {
  return runMain(
    async () => {
      const manifest = readFileSync(join(PLUGIN_ROOT, 'slack-app-manifest.yaml'), 'utf8');
      print(`https://api.slack.com/apps?new_app=1&manifest_yaml=${encodeURIComponent(manifest)}`);
    },
    { yq: false },
  );
}
