import assert from 'node:assert/strict';
import { chmodSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { after, before, describe, test } from 'node:test';
import { copyPlugin, createSandbox, destroySandbox, PLUGIN_ROOT, runScript, start } from './helpers/sandbox.mjs';

const SCRIPTS = ['slack-remote-control-app-link', 'slack-remote-control-tokens', 'slack-remote-control-test'];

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

  for (const [label, script, reason] of [
    ['missing', null, 'yq was not found'],
    ['another yq', 'echo "yq 3.4.1"', 'the yq on PATH is not mikefarah yq'],
    ['mikefarah yq 3', 'echo "yq version 3.4.1"', 'yq 3.4.1 is too old'],
  ]) {
    test(`a yq that is ${label} is reported naming yq and the minimum`, async () => {
      const bin = join(sandbox.root, `yq-${label.replace(/\s/g, '-')}`);
      mkdirSync(bin);
      if (script) {
        writeFileSync(join(bin, 'yq'), `#!/bin/sh\n${script}\n`);
        chmodSync(join(bin, 'yq'), 0o755);
      }
      for (const result of await runEach(PLUGIN_ROOT, { ...sandbox.env, PATH: bin })) {
        assert.equal(result.status, 1);
        assert.equal(result.stderr, `slack-remote-control: ${reason}; mikefarah yq 4 or later is required\n`);
      }
    });
  }
});
