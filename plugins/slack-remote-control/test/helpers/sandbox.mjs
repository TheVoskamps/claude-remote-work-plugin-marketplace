// Isolated config and state directories, and process helpers, for the plugin's tests.
import { spawn, spawnSync } from 'node:child_process';
import {
  chmodSync,
  closeSync,
  cpSync,
  fstatSync,
  mkdirSync,
  mkdtempSync,
  openSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { messageQueue, tryConnect } from '../../src/lib/lines.mjs';

export const PLUGIN_ROOT = dirname(dirname(dirname(fileURLToPath(import.meta.url))));

export const BOT_TOKEN = 'xoxb-test-bot-token-0123456789';
export const APP_TOKEN = 'xapp-test-app-token-9876543210';

/**
 * Creates a sandbox: a temporary root with HOME, XDG_CONFIG_HOME and XDG_STATE_HOME inside it, and `env` for the
 * plugin's programs. Socket paths stay short because the root sits in the system temporary directory.
 */
export function createSandbox(extraEnv = {}) {
  const root = mkdtempSync(join(tmpdir(), 'src-'));
  const sandbox = {
    root,
    configDir: join(root, 'c', 'slack-remote-control'),
    stateDir: join(root, 's', 'slack-remote-control'),
    env: {
      ...process.env,
      HOME: join(root, 'home'),
      XDG_CONFIG_HOME: join(root, 'c'),
      XDG_STATE_HOME: join(root, 's'),
      ...extraEnv,
    },
    hubPids: new Set(),
  };
  mkdirSync(sandbox.env.HOME, { recursive: true });
  mkdirSync(sandbox.configDir, { recursive: true });
  return sandbox;
}

/** Writes `config.yml` with the given text. */
export function writeConfig(sandbox, text) {
  writeFileSync(join(sandbox.configDir, 'config.yml'), text);
}

/** Writes a tokens file for `workspace` with the given text and mode. */
export function writeTokensFile(sandbox, workspace, text, mode = 0o600) {
  const path = join(sandbox.configDir, 'workspaces', `${workspace}.yml`);
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, text);
  chmodSync(path, mode);
  return path;
}

/** The tokens file text for the test tokens. */
export function tokensText(botToken = BOT_TOKEN, appToken = APP_TOKEN) {
  return `schema-version: 1\nbot-token: ${botToken}\napp-token: ${appToken}\n`;
}

/** Reads a file's text, permission bits and modification time through one descriptor, so all three are of one file. */
export function readWithStat(path) {
  const file = openSync(path, 'r');
  try {
    const { mode, mtimeMs } = fstatSync(file);
    return { text: readFileSync(file, 'utf8'), mode: mode & 0o777, mtime: mtimeMs };
  } finally {
    closeSync(file);
  }
}

/** Starts a program with Node and collects its output; `line` resolves when a stdout line matches a pattern. */
export function start(file, args, { env, cwd }) {
  const child = spawn(process.execPath, [file, ...args], { env, cwd, stdio: ['pipe', 'pipe', 'pipe'] });
  const run = { child, stdout: '', stderr: '' };
  const watchers = [];
  child.stdout.setEncoding('utf8');
  child.stderr.setEncoding('utf8');
  child.stdout.on('data', (chunk) => {
    run.stdout += chunk;
    // A watcher removes itself when it matches, so the loop runs over a copy.
    for (const watcher of watchers.slice()) watcher();
  });
  child.stderr.on('data', (chunk) => {
    run.stderr += chunk;
  });
  run.done = new Promise((resolve) => {
    child.on('close', (status) => resolve({ status, stdout: run.stdout, stderr: run.stderr }));
  });
  run.line = (pattern) =>
    new Promise((resolve, reject) => {
      const check = () => {
        const match = run.stdout.split('\n').map((line) => pattern.exec(line)).find(Boolean);
        if (!match) return;
        watchers.splice(watchers.indexOf(check), 1);
        resolve(match);
      };
      watchers.push(check);
      check();
      run.done.then(() => {
        if (watchers.includes(check)) reject(new Error(`exited before printing ${pattern}: ${run.stderr}`));
      });
    });
  return run;
}

/** Runs one of the plugin's scripts under `bin/` to completion. */
export function runScript(name, args, options) {
  return start(join(options.root ?? PLUGIN_ROOT, 'bin', name), args, options).done;
}

/** Asks the hub on a workspace's socket for its version and process ID, or resolves to null when none answers. */
export async function askHub(sandbox, workspace) {
  const socket = await tryConnect(join(sandbox.stateDir, 'hub', `${workspace}.sock`));
  if (!socket) return null;
  const queue = messageQueue(socket);
  queue.send({ id: 1, op: 'hello', role: 'hub', version: '0' });
  const answer = await queue.next();
  socket.destroy();
  if (answer?.pid) sandbox.hubPids.add(answer.pid);
  return answer;
}

/** Whether a process is running. */
export function alive(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    if (error.code === 'ESRCH') return false;
    throw error;
  }
}

/** Kills every hub the sandbox has seen and removes the sandbox. */
export async function destroySandbox(sandbox, workspaces = []) {
  for (const workspace of workspaces) await askHub(sandbox, workspace);
  for (const pid of sandbox.hubPids) if (alive(pid)) process.kill(pid, 'SIGKILL');
  rmSync(sandbox.root, { recursive: true, force: true });
}

/** Copies the plugin to a fresh directory, so a test can change its package.json or plugin.json. */
export function copyPlugin(sandbox, name, { only } = {}) {
  const target = join(sandbox.root, name);
  for (const entry of only ?? ['.claude-plugin', 'bin', 'src', 'package.json', 'slack-app-manifest.yaml']) {
    mkdirSync(dirname(join(target, entry)), { recursive: true });
    cpSync(join(PLUGIN_ROOT, entry), join(target, entry), { recursive: true });
  }
  return target;
}

/** Creates a git repository with the given origin URL, or none, and returns its path. */
export function gitRepository(sandbox, name, origin) {
  const path = join(sandbox.root, name);
  mkdirSync(path, { recursive: true });
  spawnSync('git', ['init', '--quiet', path]);
  if (origin) spawnSync('git', ['-C', path, 'remote', 'add', 'origin', origin]);
  return path;
}

/**
 * Polls `check` every 20 ms until it returns a truthy value, failing after `milliseconds` with `what`, or what a
 * function `what` returns then.
 */
export async function waitFor(check, milliseconds = 5000, what = 'condition') {
  const deadline = Date.now() + milliseconds;
  for (;;) {
    const value = await check();
    if (value) return value;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${typeof what === 'function' ? what() : what}`);
    await new Promise((resolve) => setTimeout(resolve, 20));
  }
}
