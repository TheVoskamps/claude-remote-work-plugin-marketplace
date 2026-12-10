import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs, { existsSync, mkdtempSync, rmSync, statSync, utimesSync, writeFileSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, test } from 'node:test';
import { claimLockHeld, withClaimLock } from '../src/lib/claim-lock.mjs';

function sleep(milliseconds) {
  return new Promise((resolve) => setTimeout(resolve, milliseconds));
}

describe('the claim lock', () => {
  let root;
  let path;
  let lockPath;

  // The lock's age in milliseconds, counted from its modification time.
  function lockAge() {
    return Date.now() - statSync(lockPath).mtimeMs;
  }

  // Puts a lock naming `pid` in place, last refreshed `ageMs` ago.
  function placeLock(pid, ageMs = 0) {
    writeFileSync(lockPath, `${pid}\n`);
    const then = new Date(Date.now() - ageMs);
    utimesSync(lockPath, then, then);
  }

  beforeEach(() => {
    root = mkdtempSync(join(tmpdir(), 'src-'));
    path = join(root, 'fablegate.sock');
    lockPath = `${path}.lock`;
  });
  afterEach(() => {
    rmSync(root, { recursive: true, force: true });
  });

  test('a hub that waited for the lock holds it fresh from the moment it takes it', async () => {
    placeLock(process.pid);
    const released = sleep(1500).then(() => rmSync(lockPath));
    const age = await withClaimLock(path, join(root, '.mine.lock'), async () => lockAge());
    await released;
    assert.ok(age < 500, `the lock was ${age} ms old when taken`);
  });

  test('a hub that waited longer than a lock stays fresh links a lock that is fresh at that moment', async () => {
    const mine = join(root, '.mine.lock');
    placeLock(process.pid);
    // The lock's age the moment each link puts it in place, before anything after the link can refresh it.
    const agesAtLink = [];
    const { linkSync } = fs;
    fs.linkSync = (from, to) => {
      linkSync(from, to);
      if (to === lockPath) agesAtLink.push(lockAge());
    };
    syncBuiltinESMExports();
    try {
      // The waiting hub's own file ages past 30 seconds, as one that waited that long would, before the lock frees.
      const released = sleep(500)
        .then(() => utimesSync(mine, new Date(Date.now() - 31000), new Date(Date.now() - 31000)))
        .then(() => sleep(500))
        .then(() => rmSync(lockPath));
      await withClaimLock(path, mine, async () => {});
      await released;
    } finally {
      fs.linkSync = linkSync;
      syncBuiltinESMExports();
    }
    assert.equal(agesAtLink.length, 1);
    assert.ok(agesAtLink[0] < 500, `the lock was ${agesAtLink[0]} ms old when linked`);
  });

  test('the lock stays fresh for as long as its holder holds it', async () => {
    const age = await withClaimLock(path, join(root, '.mine.lock'), async () => {
      await sleep(2500);
      assert.ok(claimLockHeld(path));
      return lockAge();
    });
    assert.ok(age < 1500, `the lock was ${age} ms old after 2.5 seconds held`);
    assert.equal(existsSync(lockPath), false);
    assert.equal(claimLockHeld(path), false);
  });

  test('a lock whose PID is not running is taken over at once', async () => {
    const { pid } = spawnSync(process.execPath, ['-e', '']);
    placeLock(pid);
    assert.equal(claimLockHeld(path), false);
    const started = Date.now();
    await withClaimLock(path, join(root, '.mine.lock'), async () => {});
    assert.ok(Date.now() - started < 500);
  });

  test('a lock of a running process not refreshed for over 30 seconds is taken over at once', async () => {
    placeLock(process.pid, 31000);
    assert.equal(claimLockHeld(path), false);
    const started = Date.now();
    await withClaimLock(path, join(root, '.mine.lock'), async () => {});
    assert.ok(Date.now() - started < 500);
  });
});
