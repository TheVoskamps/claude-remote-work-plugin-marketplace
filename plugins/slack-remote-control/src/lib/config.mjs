import { mkdirSync, renameSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { randomBytes } from 'node:crypto';
import { dirname, join, resolve } from 'node:path';
import { Failure } from './errors.mjs';
import { configDirectory, tokensFileFor, WORKSPACE_NAME } from './paths.mjs';
import { readYaml, toYaml } from './yq.mjs';

/** The `schema-version` this reader understands in `config.yml` and in a tokens file. */
const SCHEMA_VERSION = 1;

/** A Slack channel ID, as opposed to a channel name. */
export const CHANNEL_ID = /^[CG][A-Z0-9]{8,}$/;

const REPO_KEY = /^repo:([^/\s]+)\/([^/\s]+)\/([^/\s]+)$/;
const ORG_KEY = /^org:([^/\s]+)\/([^/\s]+)$/;

function isMapping(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function readVersioned(path) {
  const data = readYaml(path);
  const version = data['schema-version'];
  if (version === undefined || version === null) throw new Failure(`${path} has no schema-version`);
  if (!Number.isInteger(version)) throw new Failure(`${path} has a schema-version that is not an integer`);
  if (version < SCHEMA_VERSION) {
    throw new Failure(
      `${path} has schema-version ${version}; this slack-remote-control reads schema-version ${SCHEMA_VERSION}`,
    );
  }
  return data;
}

function mappingAt(data, key, path) {
  const value = data[key];
  if (value === undefined || value === null) return {};
  if (!isMapping(value)) throw new Failure(`${key} in ${path} is not a mapping`);
  return value;
}

/** Returns a route's channel as the hub takes it: an ID as given, a name with one leading `#` dropped. */
export function normalizeChannel(channel) {
  const value = String(channel);
  if (CHANNEL_ID.test(value)) return value;
  return value.startsWith('#') ? value.slice(1) : value;
}

function parseRoute(key, entry, workspaces, path) {
  const repo = REPO_KEY.exec(key);
  const org = ORG_KEY.exec(key);
  if (!repo && !org) {
    throw new Failure(`route key ${key} in ${path} is neither repo:<host>/<owner>/<repo> nor org:<host>/<owner>`);
  }
  if (!isMapping(entry)) throw new Failure(`route ${key} in ${path} is not a mapping`);
  const { workspace } = entry;
  if (workspace === undefined || workspace === null || workspace === '') {
    throw new Failure(`route ${key} in ${path} has no workspace`);
  }
  if (!workspaces.has(String(workspace))) {
    throw new Failure(`route ${key} in ${path} names workspace ${workspace}, which is not under workspaces`);
  }
  if (!('channel' in entry)) throw new Failure(`route ${key} in ${path} has no channel`);
  // YAML reads an unquoted value such as 2024_01 or 0123 as a number, which turns back into another name.
  if (entry.channel !== null && typeof entry.channel !== 'string') {
    throw new Failure(`route ${key} in ${path} has a channel YAML does not read as text; quote the value`);
  }
  const channel = entry.channel === null ? '' : normalizeChannel(entry.channel);
  if (channel === '') {
    throw new Failure(
      `route ${key} in ${path} has an empty channel; ` +
        'an unquoted # starts a YAML comment, so quote a name that starts with #',
    );
  }
  const [, host, owner, name] = repo ?? org;
  return { key, host, owner, repo: repo ? name : undefined, workspace: String(workspace), channel };
}

function parseIdleExit(value, path) {
  if (value === undefined || value === null) return 0;
  if (Number.isInteger(value) && value >= 0) return value;
  throw new Failure(`hub-idle-exit ${JSON.stringify(value)} in ${path} is not a whole number of minutes`);
}

// Whether `path` exists. Throws a Failure naming it when it cannot be looked at.
function present(path) {
  try {
    statSync(path);
    return true;
  } catch (error) {
    if (error.code === 'ENOENT') return false;
    throw new Failure(`${path} cannot be read: ${error.code}`);
  }
}

/**
 * Reads and checks `<config-dir>/config.yml`. Returns its path, the workspaces as a Map from name to
 * `{ tokensPath }`, the routes, and `hubIdleExit` in minutes (0 for never). Throws a Failure naming the file, key
 * or value at fault for each check that fails.
 */
export function loadConfig() {
  const directory = configDirectory();
  const path = join(directory, 'config.yml');
  if (!present(path)) throw new Failure(`there is no config file at ${path}`);
  const data = readVersioned(path);
  const workspaces = new Map();
  for (const [name, entry] of Object.entries(mappingAt(data, 'workspaces', path))) {
    if (!WORKSPACE_NAME.test(name)) {
      throw new Failure(`workspace ${name} in ${path} is not lowercase letters, digits and hyphens`);
    }
    if (!isMapping(entry) || typeof entry.tokens !== 'string' || entry.tokens === '') {
      throw new Failure(`workspace ${name} in ${path} has no tokens`);
    }
    workspaces.set(name, { tokensPath: resolve(directory, entry.tokens) });
  }
  const routes = Object.entries(mappingAt(data, 'routes', path)).map(([key, entry]) =>
    parseRoute(key, entry, workspaces, path),
  );
  return { path, workspaces, routes, hubIdleExit: parseIdleExit(data['hub-idle-exit'], path) };
}

/**
 * Returns a workspace's tokens file: the path its `tokens` entry in `config.yml` gives, and
 * `<config-dir>/workspaces/<name>.yml` when `config.yml` is absent or has no entry for the workspace. Throws a Failure
 * as `loadConfig` does when `config.yml` is present and fails a check.
 */
export function tokensPathFor(workspace) {
  if (!present(join(configDirectory(), 'config.yml'))) return tokensFileFor(workspace);
  return loadConfig().workspaces.get(workspace)?.tokensPath ?? tokensFileFor(workspace);
}

function asciiLower(text) {
  return text.replace(/[A-Z]/g, (letter) => letter.toLowerCase());
}

/**
 * Returns the route that applies to a repository: its `repo:` entry, else its owner's `org:` entry. Host and owner
 * match ignoring ASCII case, the repository name exactly. Throws a Failure naming both keys when neither exists.
 */
export function resolveRoute(config, { host, owner, repo }) {
  const sameOwner = (route) =>
    asciiLower(route.host) === asciiLower(host) && asciiLower(route.owner) === asciiLower(owner);
  const route =
    config.routes.find((candidate) => candidate.repo === repo && sameOwner(candidate)) ??
    config.routes.find((candidate) => candidate.repo === undefined && sameOwner(candidate));
  if (!route) {
    throw new Failure(
      `no route in ${config.path} matches ${host}/${owner}/${repo}; ` +
        `add repo:${host}/${owner}/${repo} or org:${host}/${owner} under routes`,
    );
  }
  return route;
}

/**
 * Reads and checks a tokens file and returns `{ botToken, appToken }`. Throws a Failure naming the path when the file
 * is missing (with `missingStatus`), readable by group or others, malformed, or lacks a token.
 */
export function readTokens(path, { missingStatus = 1 } = {}) {
  let mode;
  try {
    ({ mode } = statSync(path));
  } catch (error) {
    if (error.code === 'ENOENT') throw new Failure(`there is no tokens file at ${path}`, missingStatus);
    throw new Failure(`${path} cannot be read: ${error.code}`);
  }
  if (mode & 0o077) throw new Failure(`${path} is readable by group or others; run chmod 600 on it`);
  const data = readVersioned(path);
  for (const key of ['bot-token', 'app-token']) {
    if (typeof data[key] !== 'string' || data[key] === '') throw new Failure(`${path} has no ${key}`);
  }
  return { botToken: data['bot-token'], appToken: data['app-token'] };
}

/** Writes a tokens file with mode 0600, replacing any file at `path`. */
export function writeTokens(path, { botToken, appToken }) {
  mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
  const temporary = `${path}.${randomBytes(4).toString('hex')}.tmp`;
  const text = toYaml({ 'schema-version': SCHEMA_VERSION, 'bot-token': botToken, 'app-token': appToken });
  writeFileSync(temporary, text, { mode: 0o600, flag: 'wx' });
  try {
    renameSync(temporary, path);
  } catch (error) {
    rmSync(temporary, { force: true });
    throw error;
  }
}
