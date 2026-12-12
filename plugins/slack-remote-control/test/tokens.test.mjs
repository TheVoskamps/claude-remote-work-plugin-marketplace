import assert from 'node:assert/strict';
import { existsSync, rmSync } from 'node:fs';
import { get as httpGet } from 'node:http';
import { join } from 'node:path';
import { after, before, beforeEach, describe, test } from 'node:test';
import { startMockSlack } from './helpers/mock-slack.mjs';
import {
  APP_TOKEN,
  BOT_TOKEN,
  createSandbox,
  destroySandbox,
  PLUGIN_ROOT,
  readWithStat,
  runScript,
  start,
  tokensText,
  waitFor,
  writeConfig,
  writeTokensFile,
} from './helpers/sandbox.mjs';

const SCRIPT = join(PLUGIN_ROOT, 'bin', 'slack-remote-control-tokens');
const IDENTITY = 'workspace fablegate\nteam Fablegate\nbot-user U0BOTUSER\n';

function assertNoToken(...texts) {
  for (const text of texts) {
    assert.ok(!text.includes(BOT_TOKEN) && !text.includes(APP_TOKEN), 'a token was printed');
  }
}

function save(url, botToken, appToken) {
  return fetch(url, {
    method: 'POST',
    headers: { 'content-type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({ 'bot-token': botToken, 'app-token': appToken }),
  });
}

function rawStatus(port, path) {
  return new Promise((resolve, reject) => {
    const request = httpGet({ host: '127.0.0.1', port, path }, (response) => {
      response.resume();
      resolve(response.statusCode);
    });
    request.on('error', reject);
  });
}

describe('slack-remote-control-tokens', () => {
  let mock;
  let sandbox;
  let tokensPath;
  const sandboxes = [];

  before(async () => {
    mock = await startMockSlack({ botToken: BOT_TOKEN, appToken: APP_TOKEN });
  });
  beforeEach(() => {
    sandbox = createSandbox({ SLACK_REMOTE_CONTROL_API_URL: mock.url });
    sandboxes.push(sandbox);
    tokensPath = join(sandbox.configDir, 'workspaces', 'fablegate.yml');
    mock.requests.length = 0;
  });
  after(async () => {
    await mock.close();
    for (const each of sandboxes) await destroySandbox(each);
  });

  function startForm(env = sandbox.env) {
    const run = start(SCRIPT, ['--workspace=fablegate'], { env, cwd: sandbox.root });
    return run.line(/^form (http:\/\/127\.0\.0\.1:(\d+)\/([0-9a-f]{32}))$/).then((match) => ({ run, url: match[1], match }));
  }

  test('serves the form only at the printed path and answers 404 elsewhere', async () => {
    const { run, url, match } = await startForm();
    const origin = `http://127.0.0.1:${match[2]}`;
    const form = await fetch(url);
    assert.equal(form.status, 200);
    const html = await form.text();
    assert.equal(html.match(/type="password"/g).length, 2);
    assert.match(html, /<button type="submit">Save<\/button>/);
    for (const path of ['/', `/${'0'.repeat(32)}`, `/${match[3]}/x`, '/favicon.ico']) {
      assert.equal((await fetch(`${origin}${path}`)).status, 404, path);
    }
    // fetch normalizes a path before sending it, so these go out as written through node:http.
    const secret = match[3];
    for (const path of ['//', `/./${secret}`, `//x/${secret}`, `/${secret}/../${secret}`, `/%2E/${secret}`]) {
      assert.equal(await rawStatus(Number(match[2]), path), 404, path);
    }
    assert.equal((await fetch(url)).status, 200);
    run.child.kill();
    await run.done;
  });

  test('a refused token is shown with Slack error, writes no file, and the form stays usable', async () => {
    const { run, url } = await startForm();
    const refusedBot = await (await save(url, 'xoxb-wrong', APP_TOKEN)).text();
    assert.match(refusedBot, /Slack refused the bot token: invalid_auth/);
    assert.doesNotMatch(refusedBot, /app-level token: /);
    const refusedApp = await (await save(url, BOT_TOKEN, 'xapp-wrong')).text();
    assert.match(refusedApp, /Slack refused the app-level token: invalid_auth/);
    assert.equal(existsSync(tokensPath), false);
    assert.equal((await fetch(url)).status, 200);
    const stored = await save(url, BOT_TOKEN, APP_TOKEN);
    assert.match(await stored.text(), /are stored/);
    const result = await run.done;
    assert.equal(result.status, 0);
    assert.equal(result.stdout.split('\n').slice(1).join('\n'), IDENTITY);
  });

  test('a Save with two good tokens writes the tokens file with mode 0600 and prints the identity', async () => {
    const { run, url } = await startForm();
    await save(url, BOT_TOKEN, APP_TOKEN);
    const result = await run.done;
    assert.equal(result.status, 0);
    assert.match(result.stdout, /^form http:\/\/127\.0\.0\.1:\d+\/[0-9a-f]{32}\n/);
    assert.equal(result.stdout.replace(/^form .*\n/, ''), IDENTITY);
    const stored = readWithStat(tokensPath);
    assert.equal(stored.mode, 0o600);
    assert.equal(stored.text, tokensText());
    assert.deepEqual(
      mock.requests.map(({ method }) => method).sort(),
      ['apps.connections.open', 'auth.test'],
    );
    assertNoToken(result.stdout, result.stderr);
  });

  test('a second successful Save replaces the tokens file', async () => {
    writeTokensFile(sandbox, 'fablegate', tokensText('xoxb-old', 'xapp-old'), 0o644);
    const { run, url } = await startForm();
    await save(url, BOT_TOKEN, APP_TOKEN);
    assert.equal((await run.done).status, 0);
    const stored = readWithStat(tokensPath);
    assert.equal(stored.text, tokensText());
    assert.equal(stored.mode, 0o600);
  });

  test('a Save and --check use the tokens path config.yml gives the workspace', async () => {
    const configured = join(sandbox.configDir, 'secrets', 'fablegate-tokens.yml');
    writeConfig(sandbox, 'schema-version: 1\nworkspaces:\n  fablegate:\n    tokens: secrets/fablegate-tokens.yml\n');
    const { run, url } = await startForm();
    await save(url, BOT_TOKEN, APP_TOKEN);
    assert.equal((await run.done).status, 0);
    assert.equal(readWithStat(configured).text, tokensText());
    assert.equal(existsSync(tokensPath), false);
    const checked = await runScript('slack-remote-control-tokens', ['--workspace=fablegate', '--check'], {
      env: sandbox.env,
      cwd: sandbox.root,
    });
    assert.equal(checked.status, 0, checked.stderr);
    assert.equal(checked.stdout, IDENTITY);
    rmSync(configured);
    const missing = await runScript('slack-remote-control-tokens', ['--workspace=fablegate', '--check'], {
      env: sandbox.env,
      cwd: sandbox.root,
    });
    assert.equal(missing.status, 4);
    assert.equal(missing.stderr, `slack-remote-control: there is no tokens file at ${configured}\n`);
  });

  test('a Save uses workspaces/<name>.yml when config.yml has no entry for the workspace', async () => {
    writeConfig(sandbox, 'schema-version: 1\nworkspaces:\n  acme:\n    tokens: secrets/acme.yml\n');
    const { run, url } = await startForm();
    await save(url, BOT_TOKEN, APP_TOKEN);
    assert.equal((await run.done).status, 0);
    assert.equal(readWithStat(tokensPath).text, tokensText());
  });

  test('a Save whose browser goes while Slack checks the tokens stores them and exits 0', async () => {
    const { run, url } = await startForm();
    let release;
    mock.holds.set(
      'auth.test',
      new Promise((resolve) => {
        release = resolve;
      }),
    );
    const browser = new AbortController();
    const saved = fetch(url, {
      method: 'POST',
      body: new URLSearchParams({ 'bot-token': BOT_TOKEN, 'app-token': APP_TOKEN }),
      signal: browser.signal,
    });
    await waitFor(() => mock.calls('auth.test').length === 1, 2000, 'the tokens to be checked');
    browser.abort();
    await assert.rejects(saved, { name: 'AbortError' });
    await new Promise((resolve) => setTimeout(resolve, 200));
    release();
    mock.holds.delete('auth.test');
    const waited = new Promise((resolve) => setTimeout(() => resolve(null), 5000).unref());
    const result = await Promise.race([run.done, waited]);
    run.child.kill();
    assert.equal(result?.status, 0, 'the script did not end');
    assert.equal(result.stdout.replace(/^form .*\n/, ''), IDENTITY);
    assert.equal(readWithStat(tokensPath).text, tokensText());
  });

  // Runs in this process, with process.exit stubbed, since the script exits at once after the first Save and would
  // otherwise end before a later Save is answered.
  test('a Save Slack passes after another Save has stored the tokens writes nothing', async () => {
    const second = { bot: 'xoxb-second-bot-token-0123456789', app: 'xapp-second-app-token-9876543210' };
    mock.botTokens.add(second.bot);
    mock.appTokens.add(second.app);
    let releaseSecond;
    const secondHeld = new Promise((resolve) => {
      releaseSecond = resolve;
    });
    mock.holds.set('auth.test', (token) => (token === second.bot ? secondHeld : undefined));
    const keys = ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'SLACK_REMOTE_CONTROL_API_URL'];
    const savedEnv = Object.fromEntries(keys.map((key) => [key, process.env[key]]));
    const { exit, stdout } = process;
    const write = stdout.write;
    const printed = [];
    let exited;
    const exitedWith = new Promise((resolve) => {
      exited = resolve;
    });
    try {
      for (const key of keys) process.env[key] = sandbox.env[key];
      process.exit = exited;
      // The script's own lines are kept from the test runner, which reads this process's stdout.
      stdout.write = (text, ...rest) => {
        if (typeof text === 'string' && /^(form|workspace|team|bot-user) /.test(text)) {
          printed.push(text);
          return true;
        }
        return write.call(stdout, text, ...rest);
      };
      const { run } = await import('../src/cli/tokens.mjs');
      run(['--workspace=fablegate']);
      const url = (await waitFor(() => printed.join('').match(/^form (\S+)$/m), 5000, 'the form'))[1];
      const late = save(url, second.bot, second.app).then(
        (response) => response.text(),
        () => '',
      );
      await waitFor(() => mock.calls('auth.test').length === 1, 2000, 'the late Save to be checked');
      assert.match(await (await save(url, BOT_TOKEN, APP_TOKEN)).text(), /are stored/);
      assert.equal(await exitedWith, 0);
      releaseSecond();
      assert.doesNotMatch(await late, /are stored/);
      // Gives the late Save's answer from Slack time to arrive and be handled.
      await new Promise((resolve) => setTimeout(resolve, 300));
      assert.equal(readWithStat(tokensPath).text, tokensText());
    } finally {
      process.exit = exit;
      stdout.write = write;
      for (const [key, value] of Object.entries(savedEnv)) {
        if (value === undefined) delete process.env[key];
        else process.env[key] = value;
      }
      mock.holds.delete('auth.test');
      releaseSecond();
      mock.botTokens.delete(second.bot);
      mock.appTokens.delete(second.app);
    }
  });

  test('exits 3 when an hour passes without a successful Save', async () => {
    const { run } = await startForm({ ...sandbox.env, SLACK_REMOTE_CONTROL_TIME_SCALE: '0.0005' });
    const result = await run.done;
    assert.equal(result.status, 3);
    assert.equal(result.stderr, 'slack-remote-control: no tokens were saved within one hour\n');
  });

  test('a workspace name that is not lowercase letters, digits and hyphens serves no form and calls no Slack', async () => {
    for (const args of [['--workspace=Fable_Gate'], ['--workspace=Fable_Gate', '--check']]) {
      const result = await runScript('slack-remote-control-tokens', args, { env: sandbox.env, cwd: sandbox.root });
      assert.equal(result.status, 1);
      assert.equal(result.stdout, '');
      assert.equal(
        result.stderr,
        'slack-remote-control: workspace name Fable_Gate is not lowercase letters, digits and hyphens\n',
      );
    }
    assert.equal(mock.requests.length, 0);
  });

  describe('--check', () => {
    function check() {
      return runScript('slack-remote-control-tokens', ['--workspace=fablegate', '--check'], {
        env: sandbox.env,
        cwd: sandbox.root,
      });
    }

    test('prints the identity for stored tokens Slack accepts', async () => {
      writeTokensFile(sandbox, 'fablegate', tokensText());
      const result = await check();
      assert.equal(result.status, 0);
      assert.equal(result.stdout, IDENTITY);
      assertNoToken(result.stdout, result.stderr);
    });

    test('exits 4 naming the missing tokens file', async () => {
      const result = await check();
      assert.equal(result.status, 4);
      assert.equal(result.stdout, '');
      assert.equal(result.stderr, `slack-remote-control: there is no tokens file at ${tokensPath}\n`);
      assert.equal(mock.requests.length, 0);
    });

    test('exits 1 naming the file when it fails a check', async () => {
      writeTokensFile(sandbox, 'fablegate', tokensText(), 0o640);
      const result = await check();
      assert.equal(result.status, 1);
      assert.equal(result.stdout, '');
      assert.equal(
        result.stderr,
        `slack-remote-control: ${tokensPath} is readable by group or others; run chmod 600 on it\n`,
      );
    });

    test('exits 1 naming the token Slack refuses', async () => {
      writeTokensFile(sandbox, 'fablegate', tokensText(BOT_TOKEN, 'xapp-revoked'));
      const result = await check();
      assert.equal(result.status, 1);
      assert.equal(result.stdout, '');
      assert.equal(result.stderr, 'slack-remote-control: Slack refused the app-level token: invalid_auth\n');
      assertNoToken(result.stderr);
    });

    test('exits 1 saying a check Slack does not answer for 30 seconds could not be made, naming the method', async () => {
      writeTokensFile(sandbox, 'fablegate', tokensText());
      let release;
      mock.holds.set(
        'auth.test',
        new Promise((resolve) => {
          release = resolve;
        }),
      );
      try {
        // At this scale 30 seconds is 300 ms.
        const result = await runScript('slack-remote-control-tokens', ['--workspace=fablegate', '--check'], {
          env: { ...sandbox.env, SLACK_REMOTE_CONTROL_TIME_SCALE: '0.01' },
          cwd: sandbox.root,
        });
        assert.equal(result.status, 1);
        assert.equal(result.stdout, '');
        assert.equal(
          result.stderr,
          'slack-remote-control: the bot token could not be checked with Slack: auth.test got no response within 30 seconds\n',
        );
      } finally {
        mock.holds.delete('auth.test');
        release();
      }
    });

    test('prints no part of a token with a line break inside it, and sends it nowhere', async () => {
      writeTokensFile(sandbox, 'fablegate', tokensText('"xoxb-first\\nsecond"', '"xapp-first\\nsecond"'));
      const result = await check();
      assert.equal(result.status, 1);
      assert.equal(result.stdout, '');
      assert.equal(
        result.stderr,
        'slack-remote-control: Slack refused the bot token: malformed_token; ' +
          'Slack refused the app-level token: malformed_token\n',
      );
      assert.equal(mock.requests.length, 0);
    });

    test('takes a token with a line break after it, as a YAML block scalar has', async () => {
      writeTokensFile(sandbox, 'fablegate', tokensText(`|\n  ${BOT_TOKEN}`, `|\n  ${APP_TOKEN}`));
      const result = await check();
      assert.equal(result.status, 0, result.stderr);
      assert.equal(result.stdout, IDENTITY);
    });
  });
});
