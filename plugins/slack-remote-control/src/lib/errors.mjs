/** The start of every line the plugin's programs write to stderr. */
export const PREFIX = 'slack-remote-control:';

/**
 * The stderr line for a failure: `PREFIX` and the message of `error`, an Error or the message itself, with its line
 * breaks joined into one line.
 */
export function failureLine(error) {
  const message = (error instanceof Error && error.message) || String(error);
  return `${PREFIX} ${message.split(/\s*\n\s*/).join(' ')}\n`;
}

/**
 * A failure a program reports as one stderr line, `PREFIX` and the message, and ends with `status`. A message must
 * not carry a token, since the line reaches the terminal and the hub's log.
 */
export class Failure extends Error {
  constructor(message, status = 1) {
    super(message);
    this.status = status;
  }
}
