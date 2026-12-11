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

const JSON_STRING = /"(?:[^"\\]|\\.)*"/y;

/**
 * Returns the first key that appears twice in one object of `json`, well-formed JSON text, or null when none does.
 * yq writes each key of a YAML mapping as it stands, so a key the YAML repeats is repeated here, where `JSON.parse`
 * would keep only its last value.
 */
function duplicateKey(json) {
  // One Set of keys per object open at `index`, innermost last; null for an array.
  const open = [];
  let expectKey = false;
  for (let index = 0; index < json.length; index += 1) {
    const character = json[index];
    if (character === '"') {
      JSON_STRING.lastIndex = index;
      const [text] = JSON_STRING.exec(json);
      index += text.length - 1;
      if (expectKey) {
        const keys = open.at(-1);
        const key = JSON.parse(text);
        if (keys.has(key)) return key;
        keys.add(key);
        expectKey = false;
      }
    } else if (character === '{') {
      open.push(new Set());
      expectKey = true;
    } else if (character === '[') {
      open.push(null);
    } else if (character === '}' || character === ']') {
      open.pop();
    } else if (character === ',') {
      expectKey = open.at(-1) !== null;
    }
  }
  return null;
}

/**
 * Returns the YAML mapping in the file at `path`. Throws a Failure naming the path when the file is not YAML or not
 * a mapping, and naming the path and the key when a key appears twice in one mapping; the message never quotes a
 * value from the file.
 */
export function readYaml(path) {
  let json;
  let data;
  try {
    json = execFileSync('yq', ['-o=json', '.', path], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });
    data = JSON.parse(json);
  } catch {
    throw new Failure(`${path} is not valid YAML`);
  }
  if (data === null || typeof data !== 'object' || Array.isArray(data)) {
    throw new Failure(`${path} is not a YAML mapping`);
  }
  const key = duplicateKey(json);
  if (key !== null) throw new Failure(`${path} has the key ${key} twice in one mapping`);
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
