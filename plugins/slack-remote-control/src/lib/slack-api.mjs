const DEFAULT_API_URL = 'https://slack.com/api/';

function methodUrl(method) {
  const base = process.env.SLACK_REMOTE_CONTROL_API_URL || DEFAULT_API_URL;
  return new URL(method, base.endsWith('/') ? base : `${base}/`);
}

/**
 * Calls a Slack Web API method at `SLACK_REMOTE_CONTROL_API_URL`, or Slack's own API when that is unset, and
 * resolves to Slack's JSON answer. A request that does not reach Slack, an HTTP error status, or an answer that is
 * not a JSON object resolves to `{ ok: false, error }` like an error Slack reports, so the caller checks `ok` alone.
 */
export async function callSlack(method, token, params = {}) {
  let response;
  try {
    response = await fetch(methodUrl(method), {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams(params),
    });
  } catch (error) {
    return { ok: false, error: `request_failed (${error.cause?.code ?? error.message})` };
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
