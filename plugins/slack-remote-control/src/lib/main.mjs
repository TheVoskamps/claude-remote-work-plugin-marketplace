import { failureLine } from './errors.mjs';
import { checkYq } from './yq.mjs';

/** Writes one line to stdout. */
export function print(line) {
  process.stdout.write(`${line}\n`);
}

// A write to a pipe can complete asynchronously, so a process.exit straight after one can drop it.
async function exit(status) {
  await new Promise((resolve) => process.stdout.write('', resolve));
  await new Promise((resolve) => process.stderr.write('', resolve));
  process.exit(status);
}

/**
 * Runs a program's `main` after the yq check, unless `yq` is false for a program that reads and writes no YAML, and
 * exits: with 0 when `main` resolves, and otherwise with the error's `status` (1 when it has none) after writing its
 * `failureLine` to stderr.
 */
export async function runMain(main, { yq = true } = {}) {
  try {
    if (yq) checkYq();
    await main();
  } catch (error) {
    const status = error?.status ?? 1;
    // Set before the line is written, so the entry file's handler for an error nothing catches writes no second one.
    process.exitCode = status;
    process.stderr.write(failureLine(error));
    await exit(status);
  }
  await exit(0);
}
