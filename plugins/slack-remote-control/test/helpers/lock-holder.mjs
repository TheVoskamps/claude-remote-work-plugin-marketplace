// A process that takes the locks of the socket path in its first argument, for the claim lock's tests.
//
// With `hold` it takes the claim lock and the socket's ownership, prints `held`, and keeps both until it is killed.
// With `race` and a log file it waits for the claim lock, appends `alone` to the log, or `overlap` when another process
// holds the lock too, and kills itself while it still holds the lock.
import fs, { appendFileSync, rmSync, writeFileSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { tryOwnSocket, withClaimLock } from '../../src/lib/claim-lock.mjs';

const [path, mode, log] = process.argv.slice(2);

function sleep(milliseconds) {
  return new Promise((resolve) => setTimeout(resolve, milliseconds));
}

// Each removal of a file waits first, as in a process the scheduler suspends there. A lock that a waiting process
// clears by removing its file has its check and its removal pulled apart by this, which lets two processes hold it.
const { unlinkSync } = fs;
fs.unlinkSync = (file) => {
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 30);
  unlinkSync(file);
};
syncBuiltinESMExports();

await withClaimLock(path, async () => {
  if (mode === 'hold') {
    const release = tryOwnSocket(path);
    process.stdout.write('held\n');
    await sleep(600000);
    release();
    return;
  }
  const marker = `${log}.holder`;
  let outcome = 'alone';
  try {
    writeFileSync(marker, '', { flag: 'wx' });
  } catch (error) {
    if (error.code !== 'EEXIST') throw error;
    outcome = 'overlap';
  }
  await sleep(50);
  appendFileSync(log, `${outcome}\n`);
  rmSync(marker, { force: true });
  process.kill(process.pid, 'SIGKILL');
});
