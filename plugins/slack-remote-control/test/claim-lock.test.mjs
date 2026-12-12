import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { Database } from 'node:sqlite';
import { afterEach, beforeEach, describe, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { claimLockHeld, tryOwnSocket, withClaimLock } from '../src/lib/claim-lock.mjs';
import { start } from './helpers/sandbox.mjs';

const HOLDER = fileURLToPath(new URL('./helpers/lock-holder.mjs', import.meta.url));

function sleep(milliseconds) {
  return new Promise((resolve) => setTimeout(resolve, milliseconds));
}

describe('the claim lock', () => {
  let root;
  let path;
  let runs;

  function startHolder(...args) {
    const run = start(HOLDER, [path, ...args], { env: process.env, cwd: root });
    runs.push(run);
    return run;
  }

  beforeEach(() => {
    root = mkdtempSync(join(tmpdir(), 'src-'));
    path = join(root, 'fablegate.sock');
    runs = [];
  });
  afterEach(async () => {
    for (const { child } of runs) child.kill('SIGKILL');
    await Promise.all(runs.map(({ done }) => done));
    rmSync(root, { recursive: true, force: true });
  });

  test('is held while the action runs, and free before and after it, also when the action throws', async () => {
    assert.equal(claimLockHeld(path), false);
    assert.equal(await withClaimLock(path, async () => claimLockHeld(path)), true);
    assert.equal(claimLockHeld(path), false);
    await assert.rejects(
      withClaimLock(path, async () => {
        throw new Error('the action failed');
      }),
      { message: 'the action failed' },
    );
    assert.equal(claimLockHeld(path), false);
  });

  test('a stopped process keeps the claim lock and the ownership, and a killed one frees both at once', async () => {
    const holder = startHolder('hold');
    await holder.line(/^held$/);
    holder.child.kill('SIGSTOP');
    let claimed = false;
    const waiting = withClaimLock(path, async () => {
      claimed = true;
    });
    await sleep(1000);
    assert.equal(claimed, false);
    assert.equal(claimLockHeld(path), true);
    assert.equal(tryOwnSocket(path), null);

    holder.child.kill('SIGKILL');
    await holder.done;
    const release = tryOwnSocket(path);
    assert.notEqual(release, null);
    release();
    const killedAt = Date.now();
    await waiting;
    assert.ok(Date.now() - killedAt < 1000);
  });

  test('processes racing for the lock each time its holder is killed hold it one at a time', async () => {
    const log = join(root, 'log');
    const racers = Array.from({ length: 12 }, () => startHolder('race', log));
    await Promise.all(racers.map(({ done }) => done));
    assert.equal(racers.map(({ stderr }) => stderr).join(''), '');
    assert.deepEqual(readFileSync(log, 'utf8').trim().split('\n'), Array(12).fill('alone'));
  });

  test('a process stopped while it asks whether the lock is held keeps no hub from it and passes for no holder', async () => {
    await withClaimLock(path, async () => {});
    // A read kept open on the file `claimLockHeld` reads stands for a process stopped in the middle of asking.
    const asking = new Database(`${path}.claimed.db`, { readOnly: true });
    asking.exec('BEGIN; SELECT count(*) FROM sqlite_schema');
    assert.equal(claimLockHeld(path), false);
    const startedAt = Date.now();
    await withClaimLock(path, async () => {
      assert.ok(Date.now() - startedAt < 90, 'the lock was not taken at the first attempt');
      asking.close();
      await sleep(300);
      assert.equal(claimLockHeld(path), true);
    });
    assert.equal(claimLockHeld(path), false);
  });

  test('a later attempt to show the lock held that fails other than on a process asking is named on stderr', async () => {
    const shown = `${path}.claimed.db`;
    await withClaimLock(path, async () => {});
    // The first attempt finds a process asking; a directory in the file's place then fails every later one.
    const asking = new Database(shown, { readOnly: true });
    asking.exec('BEGIN; SELECT count(*) FROM sqlite_schema');
    const written = [];
    const write = process.stderr.write;
    process.stderr.write = (text) => written.push(String(text)) > 0;
    try {
      const result = await withClaimLock(path, async () => {
        asking.close();
        rmSync(shown);
        mkdirSync(shown);
        await sleep(300);
        return 'claimed';
      });
      assert.equal(result, 'claimed');
    } finally {
      process.stderr.write = write;
    }
    const expected = `slack-remote-control: could not show that the claim lock of ${path} is held: `;
    assert.equal(written.length, 1, written.join(''));
    assert.ok(written[0].startsWith(expected) && written[0].endsWith('\n'), written[0]);
  });
});
