import assert from 'node:assert/strict';
import { join } from 'node:path';
import { after, beforeEach, describe, test } from 'node:test';
import { loadConfig, normalizeChannel, readTokens, resolveRoute } from '../src/lib/config.mjs';
import { Failure } from '../src/lib/errors.mjs';
import { configDirectory, socketPath, stateDirectory } from '../src/lib/paths.mjs';
import { createSandbox, destroySandbox, tokensText, writeConfig, writeTokensFile } from './helpers/sandbox.mjs';

const WORKSPACES = 'workspaces:\n  fablegate:\n    tokens: workspaces/fablegate.yml\n';

let sandbox;
let configPath;

function useSandbox() {
  sandbox = createSandbox();
  configPath = join(sandbox.configDir, 'config.yml');
  for (const key of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME']) process.env[key] = sandbox.env[key];
}

function fails(action, message) {
  assert.throws(action, (error) => error instanceof Failure && error.message === message);
}

describe('config', () => {
  const sandboxes = [];
  beforeEach(() => {
    useSandbox();
    sandboxes.push(sandbox);
  });
  after(async () => {
    for (const each of sandboxes) await destroySandbox(each);
  });

  test('the config and state directories follow XDG variables, then HOME', () => {
    assert.equal(configDirectory(), join(sandbox.root, 'c', 'slack-remote-control'));
    assert.equal(stateDirectory(), join(sandbox.root, 's', 'slack-remote-control'));
    process.env.XDG_CONFIG_HOME = '';
    process.env.XDG_STATE_HOME = '';
    assert.equal(configDirectory(), join(sandbox.env.HOME, '.config', 'slack-remote-control'));
    assert.equal(stateDirectory(), join(sandbox.env.HOME, '.local', 'state', 'slack-remote-control'));
  });

  test('a socket path over 103 bytes is refused naming the path and the limit', () => {
    process.env.XDG_STATE_HOME = join(sandbox.root, 'x'.repeat(100));
    const path = join(process.env.XDG_STATE_HOME, 'slack-remote-control', 'hub', 'fablegate.sock');
    fails(() => socketPath('fablegate'), `the hub socket path ${path} is longer than 103 bytes`);
  });

  test('a repo: entry applies before its owner org: entry, matching host and owner ignoring ASCII case', () => {
    writeConfig(
      sandbox,
      `schema-version: 1
${WORKSPACES}routes:
  org:github.com/fablegate:
    workspace: fablegate
    channel: claude-sessions
  repo:GitHub.com/FableGate/fablegate-infra-repo:
    workspace: fablegate
    channel: C0ZZZZZZZ
`,
    );
    const config = loadConfig();
    const repoRoute = resolveRoute(config, { host: 'github.com', owner: 'fablegate', repo: 'fablegate-infra-repo' });
    assert.equal(repoRoute.key, 'repo:GitHub.com/FableGate/fablegate-infra-repo');
    assert.equal(repoRoute.channel, 'C0ZZZZZZZ');
    const orgRoute = resolveRoute(config, { host: 'GITHUB.COM', owner: 'Fablegate', repo: 'other' });
    assert.equal(orgRoute.key, 'org:github.com/fablegate');
    assert.equal(orgRoute.channel, 'claude-sessions');
    const exactName = resolveRoute(config, { host: 'github.com', owner: 'fablegate', repo: 'Fablegate-Infra-Repo' });
    assert.equal(exactName.key, 'org:github.com/fablegate');
  });

  test('no matching route names both keys that would match', () => {
    writeConfig(sandbox, `schema-version: 1\n${WORKSPACES}`);
    fails(
      () => resolveRoute(loadConfig(), { host: 'github.com', owner: 'acme', repo: 'app' }),
      `no route in ${configPath} matches github.com/acme/app; add repo:github.com/acme/app or org:github.com/acme under routes`,
    );
  });

  test('a channel ID is kept and a name loses one leading #', () => {
    assert.equal(normalizeChannel('C0ZZZZZZZ'), 'C0ZZZZZZZ');
    assert.equal(normalizeChannel('G12345678AB'), 'G12345678AB');
    assert.equal(normalizeChannel('general'), 'general');
    assert.equal(normalizeChannel('#general'), 'general');
    assert.equal(normalizeChannel('##general'), '#general');
    assert.equal(normalizeChannel('C0ZZ'), 'C0ZZ');
  });

  test('a schema-version above 1 is read for the listed keys and unlisted keys are ignored', () => {
    writeConfig(
      sandbox,
      `schema-version: 2
future-key: [1, 2]
thread-prefix: Edwin
hub-idle-exit: 5
${WORKSPACES}routes:
  org:github.com/fablegate:
    workspace: fablegate
    channel: '#claude-sessions'
    future-route-key: yes
`,
    );
    const config = loadConfig();
    assert.equal(config.hubIdleExit, 5);
    assert.equal(config.routes[0].channel, 'claude-sessions');
  });

  const failures = [
    ['a malformed file', 'schema-version: 1\nroutes: [\n', () => `${configPath} is not valid YAML`],
    ['a file without schema-version', `${WORKSPACES}`, () => `${configPath} has no schema-version`],
    [
      'a schema-version below 1',
      `schema-version: 0\n${WORKSPACES}`,
      () => `${configPath} has schema-version 0; this slack-remote-control reads schema-version 1`,
    ],
    [
      'a route key of an unknown shape',
      `schema-version: 1\n${WORKSPACES}routes:\n  team:github.com/fablegate:\n    workspace: fablegate\n    channel: general\n`,
      () => `route key team:github.com/fablegate in ${configPath} is neither repo:<host>/<owner>/<repo> nor org:<host>/<owner>`,
    ],
    [
      'a route without workspace',
      `schema-version: 1\n${WORKSPACES}routes:\n  org:github.com/fablegate:\n    channel: general\n`,
      () => `route org:github.com/fablegate in ${configPath} has no workspace`,
    ],
    [
      'a route without channel',
      `schema-version: 1\n${WORKSPACES}routes:\n  org:github.com/fablegate:\n    workspace: fablegate\n`,
      () => `route org:github.com/fablegate in ${configPath} has no channel`,
    ],
    [
      'a route naming a workspace with no entry',
      `schema-version: 1\n${WORKSPACES}routes:\n  org:github.com/fablegate:\n    workspace: acme\n    channel: general\n`,
      () => `route org:github.com/fablegate in ${configPath} names workspace acme, which is not under workspaces`,
    ],
    [
      'an empty channel',
      `schema-version: 1\n${WORKSPACES}routes:\n  org:github.com/fablegate:\n    workspace: fablegate\n    channel: #general\n`,
      () =>
        `route org:github.com/fablegate in ${configPath} has an empty channel; an unquoted # starts a YAML comment, so quote a name that starts with #`,
    ],
    ...['2024_01', '0123', 'true'].map((value) => [
      `an unquoted channel ${value}, which YAML does not read as text,`,
      `schema-version: 1\n${WORKSPACES}routes:\n  org:github.com/fablegate:\n    workspace: fablegate\n    channel: ${value}\n`,
      () => `route org:github.com/fablegate in ${configPath} has a channel YAML does not read as text; quote the value`,
    ]),
    [
      'a key that appears twice in the top-level mapping',
      `schema-version: 1\n${WORKSPACES}${WORKSPACES}`,
      () => `${configPath} has the key workspaces twice in one mapping`,
    ],
    [
      'a key that appears twice in a nested mapping',
      `schema-version: 1\n${WORKSPACES}routes:\n  org:github.com/fablegate:\n    workspace: fablegate\n    channel: general\n    channel: other\n`,
      () => `${configPath} has the key channel twice in one mapping`,
    ],
    [
      'a workspace key that is not lowercase letters, digits and hyphens',
      'schema-version: 1\nworkspaces:\n  Fable_Gate:\n    tokens: workspaces/x.yml\n',
      () => `workspace Fable_Gate in ${configPath} is not lowercase letters, digits and hyphens`,
    ],
    [
      'a hub-idle-exit that is not a whole number',
      `schema-version: 1\nhub-idle-exit: 2.5\n${WORKSPACES}`,
      () => `hub-idle-exit 2.5 in ${configPath} is not a whole number of minutes`,
    ],
    [
      'a negative hub-idle-exit',
      `schema-version: 1\nhub-idle-exit: -1\n${WORKSPACES}`,
      () => `hub-idle-exit -1 in ${configPath} is not a whole number of minutes`,
    ],
    [
      'a hub-idle-exit that is text',
      `schema-version: 1\nhub-idle-exit: soon\n${WORKSPACES}`,
      () => `hub-idle-exit "soon" in ${configPath} is not a whole number of minutes`,
    ],
  ];
  for (const [label, text, message] of failures) {
    test(`${label} is a failure naming what is wrong`, () => {
      writeConfig(sandbox, text);
      fails(() => loadConfig(), message());
    });
  }

  test('a missing config file is a failure naming its path', () => {
    fails(() => loadConfig(), `there is no config file at ${configPath}`);
  });

  test('a tokens file readable by group or others is a failure naming its path', () => {
    for (const mode of [0o640, 0o604, 0o610]) {
      const path = writeTokensFile(sandbox, 'fablegate', tokensText(), mode);
      fails(() => readTokens(path), `${path} is readable by group or others; run chmod 600 on it`);
    }
  });

  test('a tokens file is read for both tokens and checked like config.yml', () => {
    const path = writeTokensFile(sandbox, 'fablegate', tokensText('xoxb-1', 'xapp-2'));
    assert.deepEqual(readTokens(path), { botToken: 'xoxb-1', appToken: 'xapp-2' });
    writeTokensFile(sandbox, 'fablegate', 'bot-token: xoxb-1\napp-token: xapp-2\n');
    fails(() => readTokens(path), `${path} has no schema-version`);
    writeTokensFile(sandbox, 'fablegate', 'schema-version: 1\nbot-token: xoxb-1\n');
    fails(() => readTokens(path), `${path} has no app-token`);
    writeTokensFile(sandbox, 'fablegate', 'schema-version: 1\nbot-token: xoxb-1\napp-token: xapp-2\nbot-token: xoxb-3\n');
    fails(() => readTokens(path), `${path} has the key bot-token twice in one mapping`);
  });

  test('a key repeated in different mappings, or a value repeated, is no failure', () => {
    writeConfig(
      sandbox,
      `schema-version: 1
workspaces:
  fablegate:
    tokens: workspaces/fablegate.yml
  acme:
    tokens: workspaces/fablegate.yml
routes:
  org:github.com/fablegate:
    workspace: fablegate
    channel: 'say "channel", then {'
  org:github.com/acme:
    workspace: acme
    channel: general
`,
    );
    assert.deepEqual(
      loadConfig().routes.map(({ channel }) => channel),
      ['say "channel", then {', 'general'],
    );
  });
});
