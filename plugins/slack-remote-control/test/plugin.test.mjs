import assert from 'node:assert/strict';
import { test } from 'node:test';
import { setLongTimeout } from '../src/lib/plugin.mjs';

const LONGEST_TIMER_MS = 2 ** 31 - 1;

test('setLongTimeout waits longer than one timer can, and can be cancelled in any part of the wait', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const fired = [];
  const thirtyDays = 43200 * 60000;
  setLongTimeout(() => fired.push('kept'), thirtyDays);
  const cancel = setLongTimeout(() => fired.push('cancelled'), thirtyDays);
  t.mock.timers.tick(LONGEST_TIMER_MS);
  cancel();
  t.mock.timers.tick(thirtyDays - LONGEST_TIMER_MS - 1);
  assert.deepEqual(fired, []);
  t.mock.timers.tick(1);
  assert.deepEqual(fired, ['kept']);
});
