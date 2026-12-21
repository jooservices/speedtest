import assert from 'node:assert/strict';
import test from 'node:test';
import { statusBounds } from '../e2e/steps/sidebar.mjs';

const rect = (left, top, width, height) => ({ left, top, width, height, right: left + width, bottom: top + height });
const statusBox = rect(0, 0, 200, 22);
const icon = rect(4, 3, 16, 16);
const measured = changes => ({
  box: statusBox, icon, lines: [rect(24, 3, 150, 16)], textHeight: 16,
  actions: [statusBox, rect(0, 30, 200, 32), rect(0, 70, 200, 32)], viewport: { width: 390, height: 900 }, ...changes,
});

test('AC1 single-line status in the 22px box fits, including text touching the 1 px tolerance', () => {
  const result = statusBounds(measured({ lines: [rect(24, -1, 177, 23)] }));
  assert.equal(result.lines, 1);
  assert.equal(result.height, 22);
  assert.ok(result.textFits && result.iconFits);
});

test('AC1 multiline status spilling past the top or bottom edge of the 22px box is rejected', () => {
  const above = rect(24, -8, 150, 16);
  const below = rect(24, 14, 150, 16);
  assert.equal(statusBounds(measured({ lines: [above, rect(24, 8, 150, 14)] })).textFits, false);
  assert.equal(statusBounds(measured({ lines: [rect(24, 0, 150, 14), below] })).textFits, false);
  const both = statusBounds(measured({ lines: [above, below] }));
  assert.equal(both.lines, 2);
  assert.equal(both.textFits, false);
});

test('AC1 status text clipped horizontally or overlapping the icon is rejected', () => {
  assert.equal(statusBounds(measured({ lines: [rect(24, 3, 178, 16)] })).textFits, false);
  assert.equal(statusBounds(measured({ lines: [rect(10, 3, 150, 16)] })).textFits, false);
});

test('AC2 stacked status, theme switch and sign-out inside a 390px viewport fit', () => {
  assert.equal(statusBounds(measured({})).actionsFit, true);
});

test('AC2 overlapping or off-screen actions at 390px are rejected', () => {
  assert.equal(statusBounds(measured({ actions: [statusBox, rect(0, 15, 200, 32), rect(0, 70, 200, 32)] })).actionsFit, false);
  assert.equal(statusBounds(measured({ actions: [statusBox, rect(0, 30, 200, 32), rect(0, 50, 200, 32)] })).actionsFit, false);
  assert.equal(statusBounds(measured({ actions: [statusBox, rect(200, 30, 200, 32), rect(0, 70, 200, 32)] })).actionsFit, false);
});