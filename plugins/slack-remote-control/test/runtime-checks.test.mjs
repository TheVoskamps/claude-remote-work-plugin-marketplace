import assert from 'node:assert/strict';
import { chmodSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { after, before, describe, test } from 'node:test';
import { copyPlugin, createSandbox, destroySandbox, PLUGIN_ROOT, runScript, start } from './helpers/sandbox.mjs';

const SCRIPTS = ['slack-remote-control-app-link', 'slack-remote-control-tokens', 'slack-remote-control-test'];
// The module each entry file loads once the runtime checks pass: the three scripts', then the hub's.
const PROGRAMS = ['src/cli/app-link.mjs', 'src/cli/tokens.mjs', 'src/cli/test.mjs', 'src/hub-server.mjs'];

function runEach(root, env) {
  return Promise.all([
    ...SCRIPTS.map((name) => runScript(name, ['--workspace=fablegate'], { root, env, cwd: root })),
    start(join(root, 'src', 'hub.mjs'), ['fablegate'], { env, cwd: root }).done,
  ]);
}

describe('runtime checks', () => {
  let sandbox;
  before(() => {
    sandbox = createSandbox();
  });
  after(() => destroySandbox(sandbox));

  test('the root package.json pins Node exactly and the plugin floor is that version', () => {
    const root = JSON.parse(readFileSync(join(PLUGIN_ROOT, '..', '..', 'package.json'), 'utf8'));
    const plugin = JSON.parse(readFileSync(join(PLUGIN_ROOT, 'package.json'), 'utf8'));
    assert.equal(root.devEngines.runtime.name, 'node');
    assert.match(root.devEngines.runtime.version, /^26\.\d+\.\d+$/);
    assert.equal(plugin.engines.node, `>=${root.devEngines.runtime.version}`);
  });

  test('a Node below the floor is reported before any other module of the plugin loads', async () => {
    // The copy holds no src/lib or src/cli, so loading any of them would fail with a different message.
    const root = copyPlugin(sandbox, 'old-node', { only: ['bin', 'package.json'] });
    mkdirSync(join(root, 'src'));
    writeFileSync(join(root, 'src', 'hub.mjs'), readFileSync(join(PLUGIN_ROOT, 'src', 'hub.mjs')));
    const manifest = JSON.parse(readFileSync(join(root, 'package.json'), 'utf8'));
    manifest.engines.node = '>=999.0.0';
    writeFileSync(join(root, 'package.json'), JSON.stringify(manifest));
    for (const result of await runEach(root, sandbox.env)) {
      assert.equal(result.status, 1);
      assert.equal(
        result.stderr,
        `slack-remote-control: Node ${process.versions.node} is running; Node 999.0.0 or later is required\n`,
      );
    }
  });

  test('an entry file that cannot read package.json reports it as one line and exits 1', async () => {
    const root = copyPlugin(sandbox, 'no-manifest', { only: ['bin', 'src'] });
    for (const result of await runEach(root, sandbox.env)) {
      assert.equal(result.status, 1);
      assert.match(result.stderr, /^slack-remote-control: ENOENT[^\n]*package\.json'\n$/);
    }
  });

  for (const [label, program, expected] of [
    ['a module that fails to load', 'export function run( {\n', /^slack-remote-control: [^\n]+\n$/],
    [
      'an uncaught exception',
      "export function run() { setTimeout(() => { throw new Error('first line\\n  second line'); }); }\n",
      /^slack-remote-control: first line second line\n$/,
    ],
    [
      'an unhandled rejection',
      "export function run() { Promise.reject(new Error('rejected')); setTimeout(() => {}, 5000); }\n",
      /^slack-remote-control: rejected\n$/,
    ],
    [
      'an error event nothing listens for',
      "import { EventEmitter } from 'node:events';\n" +
        "export function run() { setTimeout(() => new EventEmitter().emit('error', new Error('emitted'))); }\n",
      /^slack-remote-control: emitted\n$/,
    ],
  ]) {
    test(`${label} in any script or the hub is reported as one line and exits 1`, async () => {
      const root = copyPlugin(sandbox, label.replace(/\s/g, '-'));
      for (const path of PROGRAMS) writeFileSync(join(root, path), program);
      for (const result of await runEach(root, sandbox.env)) {
        assert.equal(result.status, 1);
        assert.match(result.stderr, expected);
      }
    });
  }

  for (const [label, script, reason] of [
    ['missing', null, 'yq was not found'],
    ['another yq', 'echo "yq 3.4.1"', 'the yq on PATH is not mikefarah yq'],
    ['mikefarah yq 3', 'echo "yq version 3.4.1"', 'yq 3.4.1 is too old'],
  ]) {
    test(`a yq that is ${label} is reported naming yq and the minimum, and app-link prints its link`, async () => {
      const bin = join(sandbox.root, `yq-${label.replace(/\s/g, '-')}`);
      mkdirSync(bin);
      if (script) {
        writeFileSync(join(bin, 'yq'), `#!/bin/sh\n${script}\n`);
        chmodSync(join(bin, 'yq'), 0o755);
      }
      const [appLink, ...readers] = await runEach(PLUGIN_ROOT, { ...sandbox.env, PATH: bin });
      assert.equal(appLink.status, 0, appLink.stderr);
      assert.match(appLink.stdout, /^https:\/\/api\.slack\.com\/apps\?new_app=1&manifest_yaml=\S+\n$/);
      for (const result of readers) {
        assert.equal(result.status, 1);
        assert.equal(result.stderr, `slack-remote-control: ${reason}; mikefarah yq 4 or later is required\n`);
      }
    });
  }
});
