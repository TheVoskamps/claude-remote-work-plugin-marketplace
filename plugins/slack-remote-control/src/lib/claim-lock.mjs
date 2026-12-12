import { unlinkSync } from 'node:fs';
import { Database } from 'node:sqlite';
import { failureLine } from './errors.mjs';
import { sleep } from './plugin.mjs';

const CLAIM_RETRY_MS = 100;
// SQLite's result codes for a database another connection has locked and for a file it cannot open. An error's
// `errcode` can carry more detail above these low 8 bits.
const SQLITE_BUSY = 5;
const SQLITE_CANTOPEN = 14;

function resultCode(error) {
  return error.errcode & 0xff;
}

// The lock a holder of the claim lock takes as well, for `claimLockHeld` to ask about. Asking locks a file for the
// length of a read, so the claim lock itself is never asked about: a process stopped in that read would keep every hub
// from it.
function shownFile(path) {
  return `${path}.claimed.db`;
}

/** Removes the file at `path`, when there is one. */
export function removeIfPresent(path) {
  try {
    unlinkSync(path);
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
}

// Tries once to lock `file`, an empty SQLite database, with an exclusive transaction. Returns a function that releases
// the lock, or null when another connection has `file` locked. The operating system releases the lock when this
// process ends, and keeps it while this process is stopped. The file itself is never removed: a lock belongs to the
// file it was taken on, so a second file at the same path would be a second lock. The caller must keep the returned
// function for as long as it needs the lock, since a database nothing refers to is closed when it is collected.
function tryLock(file) {
  const database = new Database(file, { timeout: 0 });
  try {
    // With its journal in memory, a holder that is killed leaves no journal file for the next connection to clear.
    database.exec('PRAGMA journal_mode = MEMORY; BEGIN EXCLUSIVE');
  } catch (error) {
    database.close();
    if (resultCode(error) === SQLITE_BUSY) return null;
    throw error;
  }
  return () => database.close();
}

// Shows `claimLockHeld` that this process holds the claim lock, until the returned function is called. A process that
// is asking at this moment puts that off to a later attempt, and never holds up the caller. A later attempt that fails
// for another reason is named on stderr and ends the attempts, leaving the claim lock held but not shown.
function showHeld(path) {
  let release = tryLock(shownFile(path));
  const retry = setInterval(() => {
    try {
      release ??= tryLock(shownFile(path));
    } catch (error) {
      clearInterval(retry);
      process.stderr.write(failureLine(`could not show that the claim lock of ${path} is held: ${error.message}`));
      return;
    }
    if (release) clearInterval(retry);
  }, CLAIM_RETRY_MS);
  return () => {
    clearInterval(retry);
    release?.();
  };
}

/**
 * Whether a running hub has the claim lock of the socket at `path`. Asking never keeps a hub from a lock it needs, and
 * a process that is asking never passes for a holder to another.
 */
export function claimLockHeld(path) {
  let database;
  try {
    database = new Database(shownFile(path), { readOnly: true, timeout: 0 });
    database.exec('SELECT count(*) FROM sqlite_schema');
    return false;
  } catch (error) {
    if (resultCode(error) === SQLITE_BUSY) return true;
    // No hub has made the file yet.
    if (resultCode(error) === SQLITE_CANTOPEN) return false;
    throw error;
  } finally {
    database?.close();
  }
}

/**
 * Tries once to make this process the owner of the socket at `path`. Returns a function that gives the ownership up,
 * or null while another process has it. The caller must keep that function for as long as it needs the ownership, which
 * is lost once nothing refers to the function. A hub whose connection queue is full refuses a connection as a socket
 * nobody listens on does, so only this tells the two apart.
 */
export function tryOwnSocket(path) {
  return tryLock(`${path}.owner.db`);
}

/**
 * Runs `action` while holding the claim lock of the socket at `path`, so no two hubs interleave their check of the
 * socket path with their replacing of it. Waits for as long as another process holds the lock. Resolves to what
 * `action` resolves to.
 */
export async function withClaimLock(path, action) {
  let release = tryLock(`${path}.claim.db`);
  while (!release) {
    await sleep(CLAIM_RETRY_MS);
    release = tryLock(`${path}.claim.db`);
  }
  try {
    const hide = showHeld(path);
    try {
      return await action();
    } finally {
      hide();
    }
  } finally {
    release();
  }
}
