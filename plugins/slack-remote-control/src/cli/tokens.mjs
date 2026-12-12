import { randomBytes } from 'node:crypto';
import { createServer } from 'node:http';
import { parseArgs } from 'node:util';
import { readTokens, tokensPathFor, writeTokens } from '../lib/config.mjs';
import { Failure } from '../lib/errors.mjs';
import { print, runMain } from '../lib/main.mjs';
import { WORKSPACE_NAME } from '../lib/paths.mjs';
import { scaled } from '../lib/plugin.mjs';
import { callSlack, isRefusal } from '../lib/slack-api.mjs';

const FORM_TIMEOUT_MS = 60 * 60 * 1000;
const BODY_LIMIT_BYTES = 64 * 1024;

function parseArguments(args) {
  const usage = 'usage: slack-remote-control-tokens --workspace=<name> [--check]';
  let values;
  try {
    ({ values } = parseArgs({ args, options: { workspace: { type: 'string' }, check: { type: 'boolean' } } }));
  } catch {
    // parseArgs quotes the argument it rejects, which may be a token pasted in the wrong place.
    throw new Failure(usage);
  }
  if (values.workspace === undefined) throw new Failure(usage);
  if (!WORKSPACE_NAME.test(values.workspace)) {
    throw new Failure(`workspace name ${values.workspace} is not lowercase letters, digits and hyphens`);
  }
  return values;
}

// The sentence for a token whose check failed with `error`: that Slack refused it, or that it could not be checked.
function checkFailure(token, error) {
  if (isRefusal(error)) return `Slack refused the ${token}: ${error}`;
  return `the ${token} could not be checked with Slack: ${error}`;
}

// Checks both tokens with Slack and returns auth.test's answer and one sentence per token whose check failed.
async function verify({ botToken, appToken }) {
  const [auth, connection] = await Promise.all([
    callSlack('auth.test', botToken),
    callSlack('apps.connections.open', appToken),
  ]);
  const failures = [];
  if (!auth.ok) failures.push(checkFailure('bot token', auth.error));
  if (!connection.ok) failures.push(checkFailure('app-level token', connection.error));
  return { auth, failures };
}

function printIdentity(workspace, auth) {
  print(`workspace ${workspace}`);
  print(`team ${auth.team}`);
  print(`bot-user ${auth.user_id}`);
}

function escapeHtml(text) {
  return String(text).replace(/[&<>"']/g, (character) => `&#${character.charCodeAt(0)};`);
}

function page(title, body) {
  return `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>${escapeHtml(title)}</title></head>
<body>
<h1>${escapeHtml(title)}</h1>
${body}
</body>
</html>
`;
}

function formPage(workspace, problems) {
  const errors = problems.map((problem) => `<p role="alert"><strong>${escapeHtml(problem)}</strong></p>`).join('\n');
  return page(
    `Slack tokens for workspace ${workspace}`,
    `${errors}
<form method="post">
<p><label>Bot token, on the app's OAuth &amp; Permissions page<br>
<input type="password" name="bot-token" autocomplete="off" required></label></p>
<p><label>App-level token, under Basic Information<br>
<input type="password" name="app-token" autocomplete="off" required></label></p>
<p><button type="submit">Save</button></p>
</form>`,
  );
}

// Sends a page, unless the browser has gone.
function send(response, status, html) {
  if (response.destroyed) return;
  response.writeHead(status, { 'content-type': 'text/html; charset=utf-8', 'cache-control': 'no-store' });
  response.end(html);
}

function readBody(request) {
  return new Promise((resolve, reject) => {
    let body = '';
    request.setEncoding('utf8');
    request.on('data', (chunk) => {
      body += chunk;
      if (Buffer.byteLength(body) > BODY_LIMIT_BYTES) {
        reject(new Error('the form data is too large'));
        request.destroy();
      }
    });
    request.on('end', () => resolve(body));
    request.on('error', reject);
  });
}

// Serves the form on 127.0.0.1 at a random path until a Save passes both checks, then writes the tokens file and
// resolves to auth.test's answer. Rejects with status 3 after an hour without one. Only the first Save to pass writes
// the file: one that passes after it, or after the hour, writes nothing.
function serveForm(workspace, path) {
  const secret = randomBytes(16).toString('hex');
  return new Promise((resolve, reject) => {
    const server = createServer();
    // True once a Save has written the tokens file or the form has stopped.
    let ended = false;
    const stop = () => {
      ended = true;
      clearTimeout(timer);
      server.close();
      server.closeAllConnections();
    };
    const timer = setTimeout(() => {
      stop();
      reject(new Failure('no tokens were saved within one hour', 3));
    }, scaled(FORM_TIMEOUT_MS));

    async function save(request, response) {
      const fields = new URLSearchParams(await readBody(request));
      const tokens = { botToken: fields.get('bot-token') ?? '', appToken: fields.get('app-token') ?? '' };
      if (!tokens.botToken || !tokens.appToken) {
        send(response, 400, formPage(workspace, ['Enter both tokens.']));
        return;
      }
      const { auth, failures } = await verify(tokens);
      if (failures.length > 0) {
        send(response, 200, formPage(workspace, failures));
        return;
      }
      if (ended) {
        const notStored = '<p>This form has stopped taking tokens, so these were not stored.</p>';
        send(response, 409, page('Tokens not stored', notStored));
        return;
      }
      writeTokens(path, tokens);
      ended = true;
      const finish = () => {
        stop();
        resolve(auth);
      };
      // A browser that has gone, or goes before it has the page, leaves the response without a `finish`.
      if (response.destroyed) {
        finish();
        return;
      }
      response.on('finish', finish);
      response.on('close', finish);
      const stored = `<p>The tokens for workspace ${escapeHtml(workspace)} are stored. You can close this page.</p>`;
      send(response, 200, page('Tokens stored', stored));
    }

    server.on('request', (request, response) => {
      // The request target up to any `?` is compared as sent, never parsed or normalized, so only the printed path
      // reaches the form.
      if (request.url.split('?')[0] !== `/${secret}`) {
        send(response, 404, page('Not found', ''));
      } else if (request.method === 'GET') {
        send(response, 200, formPage(workspace, []));
      } else if (request.method === 'POST') {
        save(request, response).catch((error) => send(response, 500, formPage(workspace, [error.message])));
      } else {
        send(response, 405, page('Method not allowed', ''));
      }
    });
    server.on('error', (error) => {
      stop();
      reject(new Failure(`the form could not be served: ${error.message}`));
    });
    server.listen(0, '127.0.0.1', () => print(`form http://127.0.0.1:${server.address().port}/${secret}`));
  });
}

/** Stores a workspace's tokens through a browser form, or with `--check` verifies the stored ones. */
export function run(args) {
  return runMain(async () => {
    const { workspace, check } = parseArguments(args);
    const path = tokensPathFor(workspace);
    if (check) {
      const { auth, failures } = await verify(readTokens(path, { missingStatus: 4 }));
      if (failures.length > 0) throw new Failure(failures.join('; '));
      printIdentity(workspace, auth);
      return;
    }
    printIdentity(workspace, await serveForm(workspace, path));
  });
}
