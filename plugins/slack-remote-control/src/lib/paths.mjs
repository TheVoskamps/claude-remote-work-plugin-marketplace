import { chmodSync, mkdirSync } from 'node:fs';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { Failure } from './errors.mjs';

/** A workspace name: the label a person picks for a Slack workspace. */
export const WORKSPACE_NAME = /^[a-z0-9-]+$/;

// The longest Unix socket path macOS accepts; sun_path is 104 bytes there, one of them the terminating NUL.
const SOCKET_PATH_LIMIT = 103;

function xdgDirectory(variable, fallback) {
  const base = process.env[variable];
  return join(base ? base : join(homedir(), fallback), 'slack-remote-control');
}

/** `$XDG_CONFIG_HOME/slack-remote-control` when that is non-empty, else `$HOME/.config/slack-remote-control`. */
export function configDirectory() {
  return xdgDirectory('XDG_CONFIG_HOME', '.config');
}

/** `$XDG_STATE_HOME/slack-remote-control` when that is non-empty, else `$HOME/.local/state/slack-remote-control`. */
export function stateDirectory() {
  return xdgDirectory('XDG_STATE_HOME', join('.local', 'state'));
}

/** The tokens file `slack-remote-control-tokens` writes for a workspace. */
export function tokensFileFor(workspace) {
  return join(configDirectory(), 'workspaces', `${workspace}.yml`);
}

/** Creates the state directory and its `hub/` subdirectory with mode 0700, and returns `hub/`. */
export function ensureHubDirectory() {
  const state = stateDirectory();
  const hub = join(state, 'hub');
  mkdirSync(hub, { recursive: true, mode: 0o700 });
  chmodSync(state, 0o700);
  chmodSync(hub, 0o700);
  return hub;
}

/** The workspace hub's socket path. Throws a Failure naming the path and the limit when it is too long to bind. */
export function socketPath(workspace) {
  const path = join(stateDirectory(), 'hub', `${workspace}.sock`);
  if (Buffer.byteLength(path) > SOCKET_PATH_LIMIT) {
    throw new Failure(`the hub socket path ${path} is longer than ${SOCKET_PATH_LIMIT} bytes`);
  }
  return path;
}
