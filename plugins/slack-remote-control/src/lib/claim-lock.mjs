import {
  closeSync,
  fstatSync,
  linkSync,
  lstatSync,
  openSync,
  readFileSync,
  unlinkSync,
  utimesSync,
  writeFileSync,
} from 'node:fs';
import { sleep } from './plugin.mjs';

const CLAIM_RETRY_MS = 100;
// How often a holder refreshes the lock's modification time.
const LOCK_REFRESH_MS = 1000;
// A lock not refreshed for this long was left by a holder whose event loop no longer runs, such as one whose PID now
// names another process.
const STALE_LOCK_MS = 30000;

function inodeAt(path) {
  try {
    return lstatSync(path).ino;
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
}

/** Removes the file at `path`, when there is one. */
export function removeIfPresent(path) {
  try {
    unlinkSync(path);
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
}

// Whether a process with `pid` is running. One this user may not signal answers EPERM, and that counts as running.
function processAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    return error.code === 'EPERM';
  }
}

// The lock at `lockPath` as `{ inode, pid, ageMs }`, read through one descriptor so the three belong to one file, or
// null when there is none. `ageMs` counts from the holder's last refresh.
function lockHolder(lockPath) {
  let descriptor;
  try {
    descriptor = openSync(lockPath, 'r');
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
  try {
    const { ino, mtimeMs } = fstatSync(descriptor);
    return { inode: ino, pid: Number(readFileSync(descriptor, 'utf8').trim()), ageMs: Date.now() - mtimeMs };
  } finally {
    closeSync(descriptor);
  }
}

function live(holder) {
  return holder !== null && processAlive(holder.pid) && holder.ageMs <= STALE_LOCK_MS;
}

/** Whether a running holder has the claim lock of the socket at `path` and has refreshed it lately. */
export function claimLockHeld(path) {
  return live(lockHolder(`${path}.lock`));
}

// Sets the file's modification time to now.
function touch(path) {
  const now = new Date();
  utimesSync(path, now, now);
}

/**
 * Runs `action` while holding `<path>.lock`, so no two hubs interleave their check of the socket path with their
 * replacing of it. The lock is a file naming the holder's PID, created whole by linking it into place, which fails
 * while another hub holds it. The holder refreshes its modification time right before each attempt to link it and
 * every second while it holds it, so a lock goes stale only once its holder has stopped. A lock whose PID is not
 * running, or that has not been refreshed for 30 seconds, is removed. `mine` is the path this hub writes its own lock file at before
 * linking it; that file is removed on every exit. Resolves to what `action` resolves to.
 */
export async function withClaimLock(path, mine, action) {
  const lockPath = `${path}.lock`;
  writeFileSync(mine, `${process.pid}\n`, { mode: 0o600 });
  try {
    for (;;) {
      // `mine` may have waited here longer than a lock stays fresh, so it is refreshed before it becomes the lock.
      touch(mine);
      try {
        linkSync(mine, lockPath);
        break;
      } catch (error) {
        if (error.code !== 'EEXIST') throw error;
      }
      const holder = lockHolder(lockPath);
      if (holder && !live(holder)) {
        if (inodeAt(lockPath) === holder.inode) removeIfPresent(lockPath);
        continue;
      }
      await sleep(CLAIM_RETRY_MS);
    }
    // `mine` and the lock are one file, so refreshing `mine` refreshes the lock.
    const refresher = setInterval(() => touch(mine), LOCK_REFRESH_MS);
    try {
      return await action();
    } finally {
      clearInterval(refresher);
      if (inodeAt(lockPath) === inodeAt(mine)) removeIfPresent(lockPath);
    }
  } finally {
    removeIfPresent(mine);
  }
}
