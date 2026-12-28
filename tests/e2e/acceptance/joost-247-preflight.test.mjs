import assert from 'node:assert/strict';
import test from 'node:test';
import { preflight } from './joost-247-fixture.mjs';

const secret = 'pw-sentinel-value';
const comment = 'speedtest-fixture:joost-247:v1';
const good = { APP_ENV: 'test', SPEEDTEST_DB_HOST: '127.0.0.1', SPEEDTEST_DB_PORT: '5432', SPEEDTEST_DB_NAME: 'fixture_db',
  SPEEDTEST_DB_USER: 'fixture_user', SPEEDTEST_DB_PASSWORD: secret };
const row = (name = 'fixture_db', user = 'fixture_user', owner = 'fixture_user', note = comment) => [name, user, owner, note].join('|');
const refused = error => error.message.startsWith('refusing to run') && !error.message.includes(secret) && !error.message.includes('sentinel-target');
function stub(result) {
  const calls = [];
  return { calls, read: (db, text) => { calls.push({ db, text }); if (result instanceof Error) throw result; return result; } };
}

const bad = {
  'APP_ENV unset': { APP_ENV: undefined },
  'APP_ENV empty': { APP_ENV: '' },
  'APP_ENV production': { APP_ENV: 'production' },
  'alternate browser origin': { E2E_BROWSER_ORIGIN: 'http://sentinel-target' },
  'PGHOSTADDR set': { PGHOSTADDR: 'sentinel-target' },
  'PGSERVICE set': { PGSERVICE: 'sentinel-target' },
  'PGSERVICEFILE set': { PGSERVICEFILE: 'sentinel-target' },
  'non-loopback host': { SPEEDTEST_DB_HOST: 'sentinel-target' },
  'non-numeric port': { SPEEDTEST_DB_PORT: 'abc' },
  'port out of range': { SPEEDTEST_DB_PORT: '70000' },
  'unsafe database name': { SPEEDTEST_DB_NAME: "x'; DROP" },
  'unsafe user name': { SPEEDTEST_DB_USER: 'a|b' },
};
for (const key of ['SPEEDTEST_DB_HOST', 'SPEEDTEST_DB_PORT', 'SPEEDTEST_DB_NAME', 'SPEEDTEST_DB_USER', 'SPEEDTEST_DB_PASSWORD']) bad['missing ' + key] = { [key]: undefined };

for (const [label, patch] of Object.entries(bad)) {
  test('refuses before any connection: ' + label, () => {
    const { calls, read } = stub(row());
    assert.throws(() => preflight({ ...good, ...patch }, read), refused);
    assert.equal(calls.length, 0);
  });
}

const wrongIdentity = {
  'other database': row('other_db'),
  'other user': row(undefined, 'other_user'),
  'other owner': row(undefined, undefined, 'other_owner'),
  'no comment': row(undefined, undefined, undefined, ''),
  'other fixture version': row(undefined, undefined, undefined, 'speedtest-fixture:joost-247:v2'),
  'other fixture ticket': row(undefined, undefined, undefined, 'speedtest-fixture:joost-248:v1'),
  'extra field': row() + '|extra',
};
for (const [label, value] of Object.entries(wrongIdentity)) {
  test('refuses wrong identity: ' + label, () => {
    const { calls, read } = stub(value);
    assert.throws(() => preflight(good, read), refused);
    assert.equal(calls.length, 1);
  });
}

test('a failed read-only check hides the driver message', () => {
  assert.throws(() => preflight(good, stub(new Error('password=' + secret)).read), refused);
});

test('accepts the exact identity and reads read-only on loopback', () => {
  const { calls, read } = stub(row());
  assert.deepEqual(preflight(good, read), { name: 'fixture_db', secrets: [secret] });
  assert.equal(calls.length, 1);
  assert.match(calls[0].db.pg.PGOPTIONS, /default_transaction_read_only=on/);
  assert.equal(calls[0].db.pg.PGHOST, '127.0.0.1');
});
