import { loadConfig, resolveRoute } from '../lib/config.mjs';
import { Failure } from '../lib/errors.mjs';
import { HubClient } from '../lib/hub-client.mjs';
import { print, runMain } from '../lib/main.mjs';
import { scaled } from '../lib/plugin.mjs';
import { repoFromOrigin } from '../lib/remote.mjs';

const REPLY_TIMEOUT_MS = 10 * 60 * 1000;

// Slack's answers when the app is not in the channel, and the hub's when no channel has the name.
const NOT_REACHABLE = new Set(['not_in_channel', 'channel_not_found', 'channel_name_not_found']);

function postFailure(error, channel) {
  if (NOT_REACHABLE.has(error)) {
    return new Failure(`the app cannot post in channel ${channel}; invite the app to ${channel} and run this again`);
  }
  return new Failure(`Slack refused the message to channel ${channel}: ${error}`);
}

// Subscribes to the thread and resolves once the hub has the subscription, to `{ reply }`: a promise of the first human
// reply in it, which rejects after ten minutes without one or when the client emits `error`. The object keeps the
// caller's await of this function from waiting for the reply as well.
async function awaitFirstReply(client, channel, ts) {
  let settle;
  const reply = new Promise((resolve, reject) => {
    settle = { resolve, reject };
  });
  const timer = setTimeout(
    () => settle.reject(new Failure('no reply arrived in the test thread within ten minutes', 3)),
    scaled(REPLY_TIMEOUT_MS),
  );
  client.on('reply', (message) => {
    if (message.channel !== channel || message.thread_ts !== ts) return;
    clearTimeout(timer);
    settle.resolve(message);
  });
  client.on('error', (error) => {
    clearTimeout(timer);
    settle.reject(error);
  });
  try {
    await client.subscribe(channel, ts);
  } catch (error) {
    clearTimeout(timer);
    throw error;
  }
  return { reply };
}

/** Proves the route of the repository in the working directory with a message a human answers in Slack. */
export function run() {
  return runMain(async () => {
    const repo = repoFromOrigin(process.cwd());
    const route = resolveRoute(loadConfig(), repo);
    const client = await HubClient.open(route.workspace);
    try {
      const posted = await client.request({
        op: 'post',
        channel: route.channel,
        text: `Setup test for ${repo.host}/${repo.owner}/${repo.repo}. Reply in this thread to finish.`,
      });
      if (!posted.ok) throw postFailure(posted.error, route.channel);
      // The subscription is in place before the line appears, so no reply can arrive unwatched.
      const waiting = await awaitFirstReply(client, posted.channel, posted.ts);
      print(`posted ${posted.channel} ${posted.ts}`);
      const reply = await waiting.reply;
      const confirmed = await client.request({
        op: 'post',
        channel: posted.channel,
        thread_ts: posted.ts,
        text: 'Received. This channel is connected.',
      });
      if (!confirmed.ok) throw postFailure(confirmed.error, route.channel);
      print(`reply-from ${reply.user}`);
    } finally {
      client.close();
    }
  });
}
