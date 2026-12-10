const DEFAULT_API_URL = 'https://slack.com/api/';

/** The error `callSlack` resolves to, with no request made, for a token holding a character no Slack token has. */
export const MALFORMED_TOKEN = 'malformed_token';

function methodUrl(method) {
  const base = process.env.SLACK_REMOTE_CONTROL_API_URL || DEFAULT_API_URL;
  return new URL(method, base.endsWith('/') ? base : `${base}/`);
}

/**
 * Calls a Slack Web API method at `SLACK_REMOTE_CONTROL_API_URL`, or Slack's own API when that is unset, and
 * resolves to Slack's JSON answer. A malformed token, a request that does not reach Slack or that `signal` aborts, an
 * HTTP error status, or an answer that is not a JSON object resolves to `{ ok: false, error }` like an error Slack
 * reports, so the caller checks `ok` alone. No `error` made here carries the token.
 */
export async function callSlack(method, token, params = {}, signal = undefined) {
  // White space around a token is not part of it: a YAML block scalar ends in a line break.
  const bearer = token.trim();
  if (!/^[\x21-\x7e]+$/.test(bearer)) return { ok: false, error: MALFORMED_TOKEN };
  let response;
  try {
    response = await fetch(methodUrl(method), {
      method: 'POST',
      headers: { authorization: `Bearer ${bearer}`, 'content-type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams(params),
      signal,
    });
  } catch (error) {
    // The error's own message is left out, since fetch quotes a header it rejects.
    const code = error.cause?.code;
    return { ok: false, error: code ? `request_failed (${code})` : 'request_failed' };
  }
  if (!response.ok) return { ok: false, error: `http_${response.status}` };
  let answer;
  try {
    answer = await response.json();
  } catch {
    return { ok: false, error: 'invalid_response' };
  }
  if (answer === null || typeof answer !== 'object' || Array.isArray(answer)) {
    return { ok: false, error: 'invalid_response' };
  }
  return answer;
}
