import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { after, afterEach, before, beforeEach, describe, test } from 'node:test';
import { parseRemote } from '../src/lib/remote.mjs';
import { startMockSlack } from './helpers/mock-slack.mjs';
import {
  APP_TOKEN,
  BOT_TOKEN,
  createSandbox,
  destroySandbox,
  gitRepository,
  PLUGIN_ROOT,
  readWithStat,
  runScript,
  start,
  tokensText,
  waitFor,
  writeConfig,
  writeTokensFile,
} from './helpers/sandbox.mjs';

const SCRIPT = join(PLUGIN_ROOT, 'bin', 'slack-remote-control-test');
const CONFIRMATION = 'Received. This channel is connected.';
const CHANNELS = [
  { id: 'C0ALPHA001', name: 'alpha', member: true },
  { id: 'C0BETA0001', name: 'beta', member: true },
  { id: 'C0ZZZZZZZ', name: 'infra', member: true },
  { id: 'C0SESSION1', name: 'claude-sessions', member: true },
  { id: 'C0OUTSIDE1', name: 'outside', member: false },
];
const CONFIG = `schema-version: 1
workspaces:
  fablegate:
    tokens: workspaces/fablegate.yml
routes:
  org:github.com/fablegate:
    workspace: fablegate
    channel: '#claude-sessions'
  repo:github.com/fablegate/fablegate-infra-repo:
    workspace: fablegate
    channel: C0ZZZZZZZ
  repo:github.com/fablegate/plain-name:
    workspace: fablegate
    channel: claude-sessions
  repo:github.com/fablegate/gone-id:
    workspace: fablegate
    channel: C0MISSING1
  org:github.com/outsiders:
    workspace: fablegate
    channel: outside
  org:github.com/ghosts:
    workspace: fablegate
    channel: no-such-channel
`;

function reply(channel, threadTs, fields = {}) {
  return { type: 'message', channel, thread_ts: threadTs, ts: '1800000000.000200', user: 'U0HUMAN01', text: 'hi', ...fields };
}

describe('slack-remote-control-test', () => {
  let mock;
  let sandbox;

  before(async () => {
    mock = await startMockSlack({ botToken: BOT_TOKEN, appToken: APP_TOKEN, channels: CHANNELS });
  });
  beforeEach(() => {
    sandbox = createSandbox({ SLACK_REMOTE_CONTROL_API_URL: mock.url });
    writeConfig(sandbox, CONFIG);
    writeTokensFile(sandbox, 'fablegate', tokensText());
    mock.requests.length = 0;
    mock.posts.length = 0;
    mock.rateLimits.length = 0;
  });
  afterEach(() => destroySandbox(sandbox, ['fablegate']));
  after(() => mock.close());

  function startTest(origin, env = sandbox.env) {
    const cwd = gitRepository(sandbox, `repo-${Math.random().toString(16).slice(2)}`, origin);
    return start(SCRIPT, [], { env, cwd });
  }

  test('posts to the routed channel ID, ignores events that are not a human reply, and confirms the reply', async () => {
    const configPath = join(sandbox.configDir, 'config.yml');
    const configBefore = readWithStat(configPath);
    const run = startTest('git@github.com:fablegate/fablegate-infra-repo.git');
    const [, channel, ts] = await run.line(/^posted (\S+) (\S+)$/);
    assert.equal(channel, 'C0ZZZZZZZ');
    assert.deepEqual(mock.posts[0], {
      channel: 'C0ZZZZZZZ',
      text: 'Setup test for github.com/fablegate/fablegate-infra-repo. Reply in this thread to finish.',
      thread_ts: undefined,
      ts,
    });
    const ignored = [
      { type: 'message', channel, ts: '1800000000.000100', user: 'U0HUMAN01', text: 'top level' },
      reply(channel, ts, { bot_id: 'B0BOT0001' }),
      reply(channel, ts, { user: undefined }),
      reply(channel, ts, { subtype: 'message_changed' }),
      reply(channel, '1700009999.000100'),
      reply('C0BETA0001', ts),
    ];
    const envelopes = [];
    for (const event of ignored) envelopes.push(await mock.sendEvent(event));
    await waitFor(() => envelopes.every((id) => mock.acks.includes(id)), 2000, 'acknowledgements');
    await new Promise((resolve) => setTimeout(resolve, 200));
    assert.equal(run.child.exitCode, null);
    await mock.sendEvent(reply(channel, ts));
    const result = await run.done;
    assert.equal(result.status, 0, result.stderr);
    assert.equal(result.stdout, `posted C0ZZZZZZZ ${ts}\nreply-from U0HUMAN01\n`);
    assert.deepEqual(mock.posts[1], { channel, text: CONFIRMATION, thread_ts: ts, ts: mock.posts[1].ts });
    assert.equal(mock.calls('conversations.list').length, 0);
    assert.deepEqual(readWithStat(configPath), configBefore);
    const hubLog = readFileSync(join(sandbox.stateDir, 'hub', 'fablegate.log'), 'utf8');
    for (const text of [result.stdout, result.stderr, hubLog]) {
      assert.ok(!text.includes(BOT_TOKEN) && !text.includes(APP_TOKEN), 'a token was printed');
    }
  });

  test('a channel name, with or without #, is found on any page and not asked for again within 10 minutes', async () => {
    for (const origin of ['https://github.com/fablegate/other-repo', 'ssh://git@github.com/fablegate/plain-name.git']) {
      const run = startTest(origin);
      const [, channel, ts] = await run.line(/^posted (\S+) (\S+)$/);
      assert.equal(channel, 'C0SESSION1');
      await mock.sendEvent(reply(channel, ts, { subtype: 'thread_broadcast' }));
      const result = await run.done;
      assert.equal(result.status, 0, result.stderr);
      assert.equal(result.stdout, `posted C0SESSION1 ${ts}\nreply-from U0HUMAN01\n`);
    }
    const pages = mock.calls('conversations.list');
    assert.deepEqual(
      pages.map(({ params }) => params.cursor),
      [undefined, '2'],
    );
  });

  test('a conversations.list walk rate-limited on a later page goes on from that page and finds the name', async () => {
    mock.rateLimits.push({ method: 'conversations.list', cursor: '2' });
    const run = startTest('https://github.com/fablegate/other-repo');
    const [, channel, ts] = await run.line(/^posted (\S+) (\S+)$/);
    assert.equal(channel, 'C0SESSION1');
    await mock.sendEvent(reply(channel, ts));
    const result = await run.done;
    assert.equal(result.status, 0, result.stderr);
    const pages = mock.calls('conversations.list');
    assert.deepEqual(
      pages.map(({ params }) => params.cursor),
      [undefined, '2', '2'],
    );
    const wait = pages[2].at - pages[1].at;
    assert.ok(wait >= 990 && wait < 1900, `asked again after ${wait} ms`);
  });

  for (const subtype of ['file_share', 'me_message']) {
    test(`a human reply with the subtype ${subtype} ends the test`, async () => {
      const run = startTest('git@github.com:fablegate/fablegate-infra-repo.git');
      const [, channel, ts] = await run.line(/^posted (\S+) (\S+)$/);
      await mock.sendEvent(reply(channel, ts, { subtype }));
      const result = await run.done;
      assert.equal(result.status, 0, result.stderr);
      assert.equal(result.stdout, `posted C0ZZZZZZZ ${ts}\nreply-from U0HUMAN01\n`);
    });
  }

  test('exits 3 when ten minutes pass without a reply', async () => {
    // At this scale ten minutes is 6 seconds, and the 30 seconds a Web API call may take is 300 ms.
    const run = startTest('git@github.com:fablegate/fablegate-infra-repo', {
      ...sandbox.env,
      SLACK_REMOTE_CONTROL_TIME_SCALE: '0.01',
    });
    const result = await run.done;
    assert.equal(result.status, 3);
    assert.match(result.stdout, /^posted C0ZZZZZZZ \S+\n$/);
    assert.equal(result.stderr, 'slack-remote-control: no reply arrived in the test thread within ten minutes\n');
  });

  test('names the error when Slack refuses the app-level token, rather than waiting for a reply', async () => {
    writeTokensFile(sandbox, 'fablegate', tokensText(BOT_TOKEN, 'xapp-revoked'));
    const run = startTest('git@github.com:fablegate/fablegate-infra-repo.git');
    const waited = new Promise((resolve) => setTimeout(() => resolve(null), 8000).unref());
    const result = await Promise.race([run.done, waited]);
    run.child.kill();
    assert.equal(result?.status, 1, 'the script did not end');
    // The refusal reaches the script in answer to its subscribe, or after it.
    assert.match(result.stderr, /^slack-remote-control: (the hub could not .*: )?Slack refused the app-level token: invalid_auth\n$/);
  });

  for (const [label, origin, channel] of [
    ['not_in_channel', 'git@github.com:outsiders/app.git', 'outside'],
    ['channel_not_found', 'git@github.com:fablegate/gone-id.git', 'C0MISSING1'],
    ['a name no channel has', 'git@github.com:ghosts/app.git', 'no-such-channel'],
  ]) {
    test(`on ${label} it names the channel and says to invite the app`, async () => {
      const result = await startTest(origin).done;
      assert.equal(result.status, 1);
      assert.equal(result.stdout, '');
      assert.equal(
        result.stderr,
        `slack-remote-control: the app cannot post in channel ${channel}; invite the app to ${channel} and run this again\n`,
      );
    });
  }

  test('fails outside a git repository, without origin, and on a remote of another shape', async () => {
    const outside = await runScript('slack-remote-control-test', [], { env: sandbox.env, cwd: sandbox.root });
    assert.equal(outside.status, 1);
    assert.match(outside.stderr, /^slack-remote-control: \S+ is not inside a git repository\n$/);
    const noOrigin = await startTest(null).done;
    assert.equal(noOrigin.status, 1);
    assert.match(noOrigin.stderr, /^slack-remote-control: the repository at \S+ has no origin remote\n$/);
    for (const origin of ['file:///srv/git/app.git', 'https://user:secret@github.com/fablegate/app.git']) {
      const other = await startTest(origin).done;
      assert.equal(other.status, 1);
      assert.equal(
        other.stderr,
        'slack-remote-control: the origin remote is not git@<host>:<owner>/<repo>, ssh://git@<host>/<owner>/<repo> or https://<host>/<owner>/<repo>\n',
      );
    }
  });

  test('every accepted remote form is read with and without .git', () => {
    const expected = { host: 'github.com', owner: 'fablegate', repo: 'fablegate-infra-repo' };
    for (const url of [
      'git@github.com:fablegate/fablegate-infra-repo',
      'ssh://git@github.com/fablegate/fablegate-infra-repo',
      'https://github.com/fablegate/fablegate-infra-repo',
    ]) {
      assert.deepEqual(parseRemote(url), expected);
      assert.deepEqual(parseRemote(`${url}.git`), expected);
    }
  });

  test('no script posts or opens a Socket Mode connection itself', () => {
    const cli = join(PLUGIN_ROOT, 'src', 'cli');
    for (const file of readdirSync(cli)) {
      const source = readFileSync(join(cli, file), 'utf8');
      assert.doesNotMatch(source, /chat\.postMessage|WebSocket|conversations\.list/, file);
    }
  });
});
