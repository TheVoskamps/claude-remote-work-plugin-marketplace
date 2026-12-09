import { PREFIX } from './errors.mjs';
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
 * Runs a program's `main` after the yq check and exits: with 0 when `main` resolves, and otherwise with the error's
 * `status` (1 when it has none) after writing its message to stderr as one line.
 */
export async function runMain(main) {
  try {
    checkYq();
    await main();
  } catch (error) {
    process.stderr.write(`${PREFIX} ${error.message}\n`);
    await exit(error.status ?? 1);
  }
  await exit(0);
}
