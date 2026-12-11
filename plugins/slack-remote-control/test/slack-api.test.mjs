import assert from 'node:assert/strict';
import { after, afterEach, before, beforeEach, describe, test } from 'node:test';
import { callSlack } from '../src/lib/slack-api.mjs';
import { startMockSlack } from './helpers/mock-slack.mjs';
import { APP_TOKEN, BOT_TOKEN } from './helpers/sandbox.mjs';

const ENV_KEYS = ['SLACK_REMOTE_CONTROL_API_URL', 'SLACK_REMOTE_CONTROL_TIME_SCALE'];

describe('a Slack Web API call', () => {
  let mock;
  let savedEnv;

  before(async () => {
    mock = await startMockSlack({ botToken: BOT_TOKEN, appToken: APP_TOKEN });
  });
  beforeEach(() => {
    savedEnv = Object.fromEntries(ENV_KEYS.map((key) => [key, process.env[key]]));
    process.env.SLACK_REMOTE_CONTROL_API_URL = mock.url;
    delete process.env.SLACK_REMOTE_CONTROL_TIME_SCALE;
    mock.requests.length = 0;
    mock.rateLimits.length = 0;
  });
  afterEach(() => {
    for (const [key, value] of Object.entries(savedEnv)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
  });
  after(() => mock.close());

  function waits() {
    const times = mock.calls('auth.test').map(({ at }) => at);
    return times.slice(1).map((at, index) => at - times[index]);
  }

  test('answered with status 429 is made again after the seconds Retry-After gives', async () => {
    mock.rateLimits.push({ method: 'auth.test', retryAfter: 2 });
    const answer = await callSlack('auth.test', BOT_TOKEN);
    assert.equal(answer.ok, true);
    const [wait] = waits();
    assert.ok(wait >= 1990 && wait < 2900, `made again after ${wait} ms`);
  });

  test('answered with status 429 and no Retry-After is made again after 1 second', async () => {
    mock.rateLimits.push({ method: 'auth.test' }, { method: 'auth.test' });
    const answer = await callSlack('auth.test', BOT_TOKEN);
    assert.equal(answer.ok, true);
    assert.equal(waits().length, 2);
    for (const wait of waits()) assert.ok(wait >= 990 && wait < 1900, `made again after ${wait} ms`);
  });

  test('with no response for 30 seconds fails naming the method and the timeout', async () => {
    // At this scale 30 seconds is 300 ms.
    process.env.SLACK_REMOTE_CONTROL_TIME_SCALE = '0.01';
    let release;
    mock.holds.set(
      'auth.test',
      new Promise((resolve) => {
        release = resolve;
      }),
    );
    try {
      const started = Date.now();
      const answer = await callSlack('auth.test', BOT_TOKEN);
      const waited = Date.now() - started;
      assert.deepEqual(answer, { ok: false, error: 'auth.test got no response within 30 seconds' });
      assert.ok(waited >= 290 && waited < 2000, `failed after ${waited} ms`);
    } finally {
      mock.holds.delete('auth.test');
      release();
    }
  });
});
