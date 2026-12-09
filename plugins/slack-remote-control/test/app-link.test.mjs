import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { test } from 'node:test';
import { PLUGIN_ROOT, runScript } from './helpers/sandbox.mjs';

const PREFIX = 'https://api.slack.com/apps?new_app=1&manifest_yaml=';

test('slack-remote-control-app-link prints the create link with the manifest URL-encoded', async () => {
  const result = await runScript('slack-remote-control-app-link', [], { env: process.env, cwd: PLUGIN_ROOT });
  assert.equal(result.status, 0);
  const [line, ...rest] = result.stdout.split('\n');
  assert.deepEqual(rest, ['']);
  assert.ok(line.startsWith(PREFIX));
  const encoded = line.slice(PREFIX.length);
  assert.doesNotMatch(encoded, /[\s&#:]/);
  assert.equal(decodeURIComponent(encoded), readFileSync(join(PLUGIN_ROOT, 'slack-app-manifest.yaml'), 'utf8'));
});

test('the manifest declares the app the plugin needs and no other scope', () => {
  const manifest = readFileSync(join(PLUGIN_ROOT, 'slack-app-manifest.yaml'), 'utf8');
  assert.match(manifest, /^display_information:\n {2}name: Claude Code$/m);
  assert.match(manifest, /^ {4}display_name: Claude Code$/m);
  const scopes = [...manifest.matchAll(/^ {6}- (\S+:\S+)$/gm)].map((match) => match[1]);
  assert.deepEqual(scopes, ['chat:write', 'channels:history', 'groups:history', 'channels:read', 'groups:read']);
  const events = [...manifest.matchAll(/^ {6}- (message\.\S+)$/gm)].map((match) => match[1]);
  assert.deepEqual(events, ['message.channels', 'message.groups']);
  assert.match(manifest, /^ {2}socket_mode_enabled: true$/m);
  assert.match(manifest, /^ {2}interactivity:\n {4}is_enabled: true$/m);
  assert.doesNotMatch(manifest, /scopes:[\s\S]*scopes:/);
  assert.doesNotMatch(manifest, /^ {4}user:/m);
});
