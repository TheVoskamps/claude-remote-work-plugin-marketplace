import { scaled, sleep } from './plugin.mjs';

const DEFAULT_API_URL = 'https://slack.com/api/';
const RESPONSE_TIMEOUT_MS = 30000;
const DEFAULT_RETRY_AFTER_SECONDS = 1;

/** The error `callSlack` resolves to, with no request made, for a token holding a character no Slack token has. */
export const MALFORMED_TOKEN = 'malformed_token';

// The errors that say a token will not do, as opposed to those that can pass by themselves, such as the network's.
const REFUSALS = new Set([
  MALFORMED_TOKEN,
  'access_denied',
  'account_inactive',
  'enterprise_is_restricted',
  'forbidden_team',
  'invalid_auth',
  'missing_scope',
  'no_permission',
  'not_allowed_token_type',
  'not_authed',
  'team_access_not_granted',
  'team_disabled',
  'token_expired',
  'token_revoked',
  'user_removed_from_team',
]);

/** Whether `error`, from `callSlack`, says that Slack refuses the token rather than that the call failed otherwise. */
export function isRefusal(error) {
  return REFUSALS.has(error);
}

function methodUrl(method) {
  const base = process.env.SLACK_REMOTE_CONTROL_API_URL || DEFAULT_API_URL;
  return new URL(method, base.endsWith('/') ? base : `${base}/`);
}

// The seconds a 429 answer's `Retry-After` header asks for, or DEFAULT_RETRY_AFTER_SECONDS when it gives none.
function retryAfterSeconds(response) {
  const header = response.headers.get('retry-after');
  const seconds = header === null || header.trim() === '' ? NaN : Number(header);
  return Number.isFinite(seconds) && seconds >= 0 ? seconds : DEFAULT_RETRY_AFTER_SECONDS;
}

// Makes one request, reading its whole answer within RESPONSE_TIMEOUT_MS. Resolves to `{ retryAfter }` for a 429, and
// to `{ answer }`, what `callSlack` resolves to, otherwise.
async function attempt(method, bearer, params) {
  const signal = AbortSignal.timeout(Math.ceil(scaled(RESPONSE_TIMEOUT_MS)));
  const failed = (error) => ({ answer: { ok: false, error } });
  const timedOut = () => failed(`${method} got no response within ${RESPONSE_TIMEOUT_MS / 1000} seconds`);
  let response;
  try {
    response = await fetch(methodUrl(method), {
      method: 'POST',
      headers: { authorization: `Bearer ${bearer}`, 'content-type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams(params),
      signal,
    });
  } catch (error) {
    if (signal.aborted) return timedOut();
    // The error's own message is left out, since fetch quotes a header it rejects.
    const code = error.cause?.code;
    return failed(code ? `request_failed (${code})` : 'request_failed');
  }
  if (response.status === 429) {
    await response.body?.cancel();
    return { retryAfter: retryAfterSeconds(response) };
  }
  if (!response.ok) {
    await response.body?.cancel();
    return failed(`http_${response.status}`);
  }
  let answer;
  try {
    answer = await response.json();
  } catch {
    return signal.aborted ? timedOut() : failed('invalid_response');
  }
  if (answer === null || typeof answer !== 'object' || Array.isArray(answer)) return failed('invalid_response');
  return { answer };
}

/**
 * Calls a Slack Web API method at `SLACK_REMOTE_CONTROL_API_URL`, or Slack's own API when that is unset, and
 * resolves to Slack's JSON answer. A call answered with HTTP status 429 is made again after the seconds its
 * `Retry-After` header gives, or 1 second without one. A malformed token, a request that does not reach Slack, one
 * with no whole answer within 30 seconds, any other HTTP error status, or an answer that is not a JSON object resolves
 * to `{ ok: false, error }` like an error Slack reports, so the caller checks `ok` alone. No `error` made here carries
 * the token.
 */
export async function callSlack(method, token, params = {}) {
  // White space around a token is not part of it: a YAML block scalar ends in a line break.
  const bearer = token.trim();
  if (!/^[\x21-\x7e]+$/.test(bearer)) return { ok: false, error: MALFORMED_TOKEN };
  for (;;) {
    const { answer, retryAfter } = await attempt(method, bearer, params);
    if (answer) return answer;
    await sleep(retryAfter * 1000);
  }
}
