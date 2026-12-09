import { execFileSync } from 'node:child_process';
import { Failure } from './errors.mjs';

const REQUIRED = 'mikefarah yq 4 or later is required';

/**
 * Throws a Failure naming yq and the minimum unless `yq --version` reports mikefarah yq at major version 4 or
 * higher. mikefarah yq 3 reports `yq version 3.x` without naming mikefarah; another yq reports neither form.
 */
export function checkYq() {
  let output;
  try {
    output = execFileSync('yq', ['--version'], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });
  } catch (error) {
    throw new Failure(error.code === 'ENOENT' ? `yq was not found; ${REQUIRED}` : `yq --version failed; ${REQUIRED}`);
  }
  const match = /mikefarah\S*\s+version\s+v?(\d+)(\S*)/.exec(output) ?? /^yq version v?(\d+)(\S*)/m.exec(output);
  if (!match) throw new Failure(`the yq on PATH is not mikefarah yq; ${REQUIRED}`);
  if (Number(match[1]) < 4) throw new Failure(`yq ${match[1]}${match[2]} is too old; ${REQUIRED}`);
}

/**
 * Returns the YAML mapping in the file at `path`. Throws a Failure naming the path when the file is not YAML or not
 * a mapping; the message never quotes the file's content.
 */
export function readYaml(path) {
  let data;
  try {
    const json = execFileSync('yq', ['-o=json', '.', path], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });
    data = JSON.parse(json);
  } catch {
    throw new Failure(`${path} is not valid YAML`);
  }
  if (data === null || typeof data !== 'object' || Array.isArray(data)) {
    throw new Failure(`${path} is not a YAML mapping`);
  }
  return data;
}

/** Returns `value` as YAML text. The value reaches yq on stdin, never on its command line. */
export function toYaml(value) {
  return execFileSync('yq', ['-p=json', '-o=yaml', '-P', '.', '-'], {
    input: JSON.stringify(value),
    encoding: 'utf8',
    stdio: ['pipe', 'pipe', 'pipe'],
  });
}
