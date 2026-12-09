import { spawnSync } from 'node:child_process';
import { Failure } from './errors.mjs';

const REMOTE_FORMS = [
  /^git@([^:/@\s]+):([^/\s]+)\/([^/\s]+?)(?:\.git)?$/,
  /^ssh:\/\/git@([^:/@\s]+)\/([^/\s]+)\/([^/\s]+?)(?:\.git)?$/,
  /^https:\/\/([^:/@\s]+)\/([^/\s]+)\/([^/\s]+?)(?:\.git)?$/,
];

function git(args, cwd) {
  const result = spawnSync('git', args, { cwd, encoding: 'utf8' });
  if (result.error) throw new Failure(`git could not run: ${result.error.code ?? result.error.message}`);
  return result;
}

/**
 * Returns `{ host, owner, repo }` from a remote URL of the form `git@<host>:<owner>/<repo>`,
 * `ssh://git@<host>/<owner>/<repo>` or `https://<host>/<owner>/<repo>`, each with or without `.git`. Throws a
 * Failure for any other form; the message leaves the URL out, since one can carry a credential.
 */
export function parseRemote(url) {
  for (const form of REMOTE_FORMS) {
    const match = form.exec(url);
    if (match) return { host: match[1], owner: match[2], repo: match[3] };
  }
  throw new Failure(
    'the origin remote is not git@<host>:<owner>/<repo>, ' +
      'ssh://git@<host>/<owner>/<repo> or https://<host>/<owner>/<repo>',
  );
}

/** Returns the repository the `origin` remote of the checkout at `cwd` names. */
export function repoFromOrigin(cwd) {
  if (git(['rev-parse', '--git-dir'], cwd).status !== 0) throw new Failure(`${cwd} is not inside a git repository`);
  const origin = git(['remote', 'get-url', 'origin'], cwd);
  if (origin.status !== 0) throw new Failure(`the repository at ${cwd} has no origin remote`);
  return parseRemote(origin.stdout.trim());
}
