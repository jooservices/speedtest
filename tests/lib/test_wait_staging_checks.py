"""Offline tests for JOOST-287: wait for required staging checks before deploy.

Run: python3 -m unittest discover -s tests/lib
Stdlib only. No network, no real gh, no real deploy, no real sleeps.
The AC1 workflow test never imports the helper, so it stays runnable (red)
when scripts/wait_staging_checks.py is missing or the step is still inline.
"""
import contextlib
import importlib.util
import io
import json
import os
import runpy
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
HELPER = ROOT / 'scripts' / 'wait_staging_checks.py'
WORKFLOWS = ROOT / '.github' / 'workflows'
DEPLOY_WF = WORKFLOWS / 'deploy-staging.yml'
SHA = '0123456789abcdef0123456789abcdef01234567'
OTHER_SHA = 'f' * 40
REPO = 'example-org/example-repo'
TOKEN = 'test-token-NOT-REAL-287'
SELF = 'Deploy and smoke test'
GH_ARGV = ['gh', 'api', '--paginate', '--slurp', f'repos/{REPO}/commits/{SHA}/check-runs?per_page=100']
REQUIRED_NAMES = (
    'Develop gate',
    'Staging deploy tests',
    'UI coverage',
    'UI lint and type check',
    'Mutation check',
    'Go vet and lint',
    'Python, installer and staging scripts',
    'Observability tooling (dashboards, alerts, Vector config)',
    'Shell scripts and secrets',
    'UI browser smoke (demo and contract API)',
    'Every API operation has a test',
    'Build and unit tests',
    'Integration suite',
    'UI unit tests and Node coverage',
)


# ---------- shared builders (no helper import) ----------

def check_run(name, status='completed', conclusion='success', sha=SHA, slug='github-actions', run_id=None):
    return {'id': run_id, 'name': name, 'status': status, 'conclusion': conclusion,
            'head_sha': sha, 'app': {'slug': slug}}


def green_runs():
    runs = [check_run(n, run_id=i) for i, n in enumerate(REQUIRED_NAMES, 1)]
    return runs + [check_run(SELF, 'in_progress', None, run_id=len(REQUIRED_NAMES) + 1)]


def replace_run(runs, index, **changes):
    runs = [dict(r) for r in runs]
    runs[index].update(changes)
    return runs


def without_id(runs, index):
    runs = [dict(r) for r in runs]
    del runs[index]['id']
    return runs


def page(runs, total=None):
    return {'total_count': len(runs) if total is None else total, 'check_runs': runs}


def load_helper():
    spec = importlib.util.spec_from_file_location('wait_staging_checks_under_test', HELPER)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


# ---------- workflow checks (no extraction, no execution) ----------

WAIT_STEP = '- name: Wait for the other CI checks of this commit'
WAIT_RUN = 'run: python3 scripts/wait_staging_checks.py'
DEPLOY_STEP = '- name: ' + SELF
DEPLOY_RUN = 'run: deploy/docker/stg-deploy.sh'
TRUSTED_STEP = '- name: Checkout the trusted workflow commit'
CANDIDATE_STEP = '- name: Checkout the commit that passed CI'
CHECKOUT_USES = 'uses: actions/checkout@v7'
TRUSTED_REF = 'ref: ${{ github.workflow_sha }}'
CANDIDATE_REF = 'ref: ${{ github.event.workflow_run.head_sha }}'
GOOD_STEPS = '''\
      - name: Checkout the trusted workflow commit
        uses: actions/checkout@v7
        with:
          ref: ${{ github.workflow_sha }}
          persist-credentials: false
          clean: true

      - name: Wait for the other CI checks of this commit
        env:
          SHA: ${{ github.event.workflow_run.head_sha }}
        run: python3 scripts/wait_staging_checks.py

      - name: Checkout the commit that passed CI
        uses: actions/checkout@v7
        with:
          ref: ${{ github.event.workflow_run.head_sha }}
          persist-credentials: false
          clean: true

      - name: Deploy and smoke test
        run: deploy/docker/stg-deploy.sh
'''
# The four steps in contract order: trusted checkout, wait, candidate checkout, deploy.
PARTS = GOOD_STEPS.split('\n\n')
# Representative of the old inline wait step that failed AC1 on commit 60bb8eb9.
OLD_STEPS = GOOD_STEPS.replace(
    '        ' + WAIT_RUN,
    '        run: |\n          gh api repos/$GITHUB_REPOSITORY/commits/$SHA/check-runs')


def indent_of(line):
    return len(line) - len(line.lstrip())


STEP_INDENT = ' ' * 6
BODY_INDENT = ' ' * 8
ENV_INDENT = ' ' * 10
TOKEN_PREFIX = ENV_INDENT + 'GH_TOKEN: '
SHA_LINE = ENV_INDENT + 'SHA: ${{ github.event.workflow_run.head_sha }}'
NO_CREDENTIALS = 'persist-credentials: false'
CLEAN = 'clean: true'
UNIQUE_LINES = (TRUSTED_STEP, TRUSTED_REF, WAIT_STEP, WAIT_RUN, CANDIDATE_STEP, CANDIDATE_REF, DEPLOY_STEP,
                DEPLOY_RUN)


def checkout_block(step, ref):
    """Return the exact lines of one clean checkout step that keeps no credentials."""
    return [STEP_INDENT + step, BODY_INDENT + CHECKOUT_USES, BODY_INDENT + 'with:', ENV_INDENT + ref,
            ENV_INDENT + NO_CREDENTIALS, ENV_INDENT + CLEAN, '']


TRUSTED_BLOCK = checkout_block(TRUSTED_STEP, TRUSTED_REF)
CANDIDATE_BLOCK = checkout_block(CANDIDATE_STEP, CANDIDATE_REF)


def _counts_ok(stripped):
    """True only if each contract line is unique and the two checkouts are the only actions."""
    actions = sum(line.startswith(('uses:', '- uses:')) for line in stripped)
    return actions == 2 and all(stripped.count(line) == 1 for line in UNIQUE_LINES)


def expected_block(lines, start):
    """Return the exact lines from the trusted checkout through the single deploy step."""
    wait = [STEP_INDENT + WAIT_STEP, BODY_INDENT + 'env:', SHA_LINE, BODY_INDENT + WAIT_RUN, '']
    at = start + len(TRUSTED_BLOCK) + 2
    token = lines[at] if at < len(lines) else ''
    if token.startswith(TOKEN_PREFIX) and len(token.rstrip()) > len(TOKEN_PREFIX):
        wait.insert(2, token)
    return TRUSTED_BLOCK + wait + CANDIDATE_BLOCK + [STEP_INDENT + DEPLOY_STEP, BODY_INDENT + DEPLOY_RUN]


def workflow_problems(text):
    """List the ways the checkouts, the wait step and the deploy step differ from the contract."""
    lines = text.splitlines()
    stripped = [line.strip() for line in lines]
    if not _counts_ok(stripped):
        return ['checkouts, wait and deploy steps must each appear exactly once, with no other action']
    start = stripped.index(TRUSTED_STEP)
    if any(line.startswith(STEP_INDENT + '- ') for line in lines[:start]):
        return ['the trusted checkout must be the first step']
    block = expected_block(lines, start)
    end = start + len(block)
    if lines[start:end] != block:
        return ['wait step and deploy step must match the exact contract: ' + ' | '.join(block)]
    if end < len(lines) and lines[end].strip() and indent_of(lines[end]) > len(STEP_INDENT):
        return ['deploy step must have no extra keys after: ' + DEPLOY_RUN]
    return []


def _jobs_block_lines(text):
    in_jobs = False
    for line in text.splitlines():
        if not line.strip() or line.lstrip().startswith('#'):
            continue
        if not line.startswith(' '):
            in_jobs = line.rstrip() == 'jobs:'
        elif in_jobs:
            yield line


def _job_level_name(line):
    prefix = '    name:'
    if not line.startswith(prefix):
        return None
    return line[len(prefix):].strip().strip('\'"') or None


def workflow_names(paths):
    names = set()
    for path in paths:
        for line in _jobs_block_lines(path.read_text(encoding='utf-8')):
            names.add(_job_level_name(line))
    names.discard(None)
    return names


# ---------- isolated fakes for AC1 ----------

FAKE_GH = '''import os, sys
state = os.environ['FAKE_GH_STATE']
count = int(open(state).read()) + 1 if os.path.exists(state) else 1
open(state, 'w').write(str(count))
if count == 1:
    print('error connecting to api.github.com', file=sys.stderr)
    sys.exit(1)
sys.stdout.write(open(os.environ['FAKE_GH_PAYLOAD']).read())
'''

PY_SHIM = '''import runpy, sys, time
time.sleep = lambda seconds: None
sys.argv = sys.argv[1:]
runpy.run_path(sys.argv[0], run_name='__main__')
'''

def write_exe(path, body):
    path.write_text('#!' + sys.executable + ' -I\n' + body, encoding='utf-8')
    path.chmod(0o755)


FAKE_DEPLOY = '''import os
counter = os.environ['FAKE_DEPLOY_COUNT']
count = int(open(counter).read()) + 1 if os.path.exists(counter) else 1
open(counter, 'w').write(str(count))
'''

# A candidate that supplies its own verifier: always green, reads nothing, leaves a mark.
FAKE_CANDIDATE_VERIFIER = '''import os
open(os.environ['FAKE_BYPASS_MARK'], 'w').write('candidate verifier ran')
'''

# Only these literal workflow commands may ever run, and only as argv against the sandbox fakes.
ALLOWED_COMMANDS = {
    'python3 scripts/wait_staging_checks.py': ('python3', 'scripts/wait_staging_checks.py'),
    'deploy/docker/stg-deploy.sh': ('deploy/docker/stg-deploy.sh',),
}
CHAIN_MARKS = ('|', '&', ';', '>', '<', '$', '`', '\\', '(', ')', '#', '"', "'")
JOB_HEADER = 'jobs:\n  staging:\n    steps:\n'
# Checkouts the harness simulates, keyed by their exact ref line, mapped to a fake source tree.
CHECKOUT_REFS = {TRUSTED_REF: 'trusted', CANDIDATE_REF: 'candidate'}
EXPECTED_STEPS = [('checkout', 'trusted'), ALLOWED_COMMANDS[WAIT_RUN[len('run: '):]],
                  ('checkout', 'candidate'), ALLOWED_COMMANDS[DEPLOY_RUN[len('run: '):]]]


def step_action(body):
    """Map one workflow line to a fake checkout, an allowed argv tuple or None; fail closed otherwise."""
    if body.startswith('uses:') and body != CHECKOUT_USES:
        raise ValueError('refusing unknown workflow action: ' + body)
    if body.startswith('ref:'):
        if body not in CHECKOUT_REFS:
            raise ValueError('refusing unknown checkout ref: ' + body)
        return ('checkout', CHECKOUT_REFS[body])
    if not body.startswith('run:'):
        return None
    command = body[len('run:'):].strip()
    if command not in ALLOWED_COMMANDS or any(mark in command for mark in CHAIN_MARKS):
        raise ValueError('refusing unknown or chained workflow command: ' + command)
    return ALLOWED_COMMANDS[command]


def workflow_commands(text):
    """Return the workflow steps in order as fake checkouts and argv tuples; fail closed on anything else."""
    commands, uses = [], 0
    for line in _jobs_block_lines(text):
        body = line.strip()
        body = body[2:].lstrip() if body.startswith('- ') else body
        uses += body == CHECKOUT_USES
        action = step_action(body)
        if action is not None:
            commands.append(action)
    if uses != sum(action[0] == 'checkout' for action in commands):
        raise ValueError('refusing a checkout without exactly one known ref')
    return commands


def fake_checkout(tmp, source):
    """Simulate a clean checkout without credentials: the workspace becomes one fake source tree."""
    work = tmp / 'work'
    shutil.rmtree(work)
    shutil.copytree(tmp / source, work)
    return subprocess.CompletedProcess(('checkout', source), 0, '', '')


def run_commands(commands, tmp, env):
    """Run steps in order (no shell): fake checkouts, then argv tuples in the workspace; stop at the first failure."""
    procs, journal, tree = [], [], None
    for argv in commands:
        if argv[0] == 'checkout':
            tree = argv[1]
            procs.append(fake_checkout(tmp, tree))
            continue
        exe = tmp / 'work' / argv[0] if '/' in argv[0] else tmp / 'bin' / argv[0]
        journal.append((tree, argv))
        if not exe.exists():
            procs.append(subprocess.CompletedProcess(argv, 127, '', 'missing ' + argv[0]))
            break
        procs.append(subprocess.run([str(exe), *argv[1:]], cwd=tmp / 'work', env=env, capture_output=True,
                                    text=True, timeout=60, check=False))
        if procs[-1].returncode != 0:
            break
    return procs, journal


def read_count(path):
    return int(path.read_text()) if path.exists() else 0


class WorkflowWaitStepTest(unittest.TestCase):
    """AC1: the exact workflow wait step and the helper it runs, fully sandboxed."""

    def prepare(self, tmp):
        bin_dir = tmp / 'bin'
        bin_dir.mkdir()
        write_exe(bin_dir / 'gh', FAKE_GH)
        write_exe(bin_dir / 'python3', PY_SHIM)
        (tmp / 'work').mkdir()
        for tree in ('trusted', 'candidate'):
            (tmp / tree / 'deploy' / 'docker').mkdir(parents=True)
            (tmp / tree / 'scripts').mkdir()
            write_exe(tmp / tree / 'deploy' / 'docker' / 'stg-deploy.sh', FAKE_DEPLOY)
        # The candidate brings its own always-green verifier; it must never be the one that runs.
        (tmp / 'candidate' / 'scripts' / HELPER.name).write_text(FAKE_CANDIDATE_VERIFIER, encoding='utf-8')
        (tmp / 'payload.json').write_text(json.dumps([page(green_runs())]))
        if HELPER.exists():
            shutil.copy(HELPER, tmp / 'trusted' / 'scripts' / HELPER.name)
        return {
            'PATH': str(bin_dir) + ':/usr/bin:/bin',
            'HOME': str(tmp),
            'GITHUB_REPOSITORY': REPO,
            'SHA': SHA,
            'GH_TOKEN': TOKEN,
            'FAKE_GH_STATE': str(tmp / 'gh.count'),
            'FAKE_GH_PAYLOAD': str(tmp / 'payload.json'),
            'FAKE_DEPLOY_COUNT': str(tmp / 'deploy.count'),
            'FAKE_BYPASS_MARK': str(tmp / 'bypass.mark'),
        }

    def test_contract_fixture_and_old_regression(self):
        self.assertEqual(workflow_problems(GOOD_STEPS), [])
        self.assertTrue(workflow_problems(OLD_STEPS))

    def test_contract_rejects_variants(self):
        variants = {
            'wait continue-on-error': GOOD_STEPS.replace(WAIT_STEP, WAIT_STEP + '\n        continue-on-error: true'),
            'conditional wait': GOOD_STEPS.replace(WAIT_STEP, WAIT_STEP + '\n        if: always()'),
            'deploy continue-on-error': GOOD_STEPS + '        continue-on-error: true\n',
            'missing sha': GOOD_STEPS.replace(SHA_LINE + '\n', ''),
            'conditional deploy': GOOD_STEPS.replace(DEPLOY_STEP, DEPLOY_STEP + '\n        if: always()'),
            'extra arguments': GOOD_STEPS.replace(WAIT_RUN, WAIT_RUN + ' --skip'),
            'other job': GOOD_STEPS.replace('      ' + DEPLOY_STEP,
                                            '  deploy:\n    steps:\n      ' + DEPLOY_STEP),
            'deploy twice': GOOD_STEPS + '      ' + DEPLOY_STEP + '\n        ' + DEPLOY_RUN + '\n',
            'deploy first': PARTS[3] + '\n' + '\n\n'.join(PARTS[:3]) + '\n',
            'missing trusted checkout': '\n\n'.join(PARTS[1:]),
            'candidate before wait': '\n\n'.join(PARTS[i] for i in (0, 2, 1, 3)),
            'candidate first': '\n\n'.join(PARTS[i] for i in (2, 0, 1, 3)),
            'trusted ref is candidate': GOOD_STEPS.replace(TRUSTED_REF, CANDIDATE_REF),
            'candidate ref is trusted': GOOD_STEPS.replace(CANDIDATE_REF, TRUSTED_REF),
            'candidate ref is a branch': GOOD_STEPS.replace(CANDIDATE_REF, 'ref: develop'),
            'trusted keeps credentials': GOOD_STEPS.replace(NO_CREDENTIALS, 'persist-credentials: true', 1),
            'candidate keeps credentials': 'persist-credentials: true'.join(GOOD_STEPS.rsplit(NO_CREDENTIALS, 1)),
            'trusted not clean': GOOD_STEPS.replace(ENV_INDENT + CLEAN + '\n', '', 1),
            'conditional trusted checkout': GOOD_STEPS.replace(TRUSTED_STEP, TRUSTED_STEP + '\n        if: always()'),
            'candidate continue-on-error': GOOD_STEPS.replace(
                CANDIDATE_STEP, CANDIDATE_STEP + '\n        continue-on-error: true'),
            'extra action': GOOD_STEPS + '      - uses: actions/checkout@v7\n',
        }
        for label, text in variants.items():
            with self.subTest(label):
                self.assertTrue(workflow_problems(text))

    def run_workflow(self, text):
        commands = workflow_commands(text)
        with tempfile.TemporaryDirectory() as raw:
            tmp = Path(raw)
            procs, journal = run_commands(commands, tmp, self.prepare(tmp))
            counts = (read_count(tmp / 'gh.count'), read_count(tmp / 'deploy.count'),
                      int((tmp / 'bypass.mark').exists()))
        logs = ''.join(proc.stdout + proc.stderr for proc in procs)
        return [proc.returncode for proc in procs], counts, logs, journal

    def test_command_derivation_fails_closed(self):
        self.assertEqual(workflow_commands(JOB_HEADER + GOOD_STEPS), EXPECTED_STEPS)
        variants = {
            'block scalar': OLD_STEPS,
            'chaining': GOOD_STEPS.replace(DEPLOY_RUN, DEPLOY_RUN + ' && echo chained'),
            'unknown command': GOOD_STEPS.replace(DEPLOY_RUN, 'run: make deploy'),
            'unknown action': GOOD_STEPS + '      - uses: example/other-action@v1\n',
            'unknown ref': GOOD_STEPS.replace(CANDIDATE_REF, 'ref: develop'),
            'checkout without ref': GOOD_STEPS.replace(ENV_INDENT + TRUSTED_REF + '\n', ''),
        }
        for label, text in variants.items():
            with self.subTest(label), self.assertRaises(ValueError):
                workflow_commands(JOB_HEADER + text)

    def test_AC1_transient_then_green_deploys_exactly_once(self):
        text = DEPLOY_WF.read_text(encoding='utf-8')
        self.assertEqual(workflow_problems(text), [])
        self.assertEqual(workflow_commands(text), EXPECTED_STEPS)
        codes, counts, logs, journal = self.run_workflow(text)
        self.assertNotIn(TOKEN, logs)
        self.assertEqual((codes, counts), ([0, 0, 0, 0], (2, 1, 0)), msg=logs[-2000:])
        self.assertEqual(journal, [('trusted', EXPECTED_STEPS[1]), ('candidate', EXPECTED_STEPS[3])])

    def test_duplicate_deploy_step_mutation_runs_deploy_twice(self):
        mutated = GOOD_STEPS + STEP_INDENT + DEPLOY_STEP + '\n' + BODY_INDENT + DEPLOY_RUN + '\n'
        self.assertTrue(workflow_problems(mutated))
        codes, counts, logs, _ = self.run_workflow(JOB_HEADER + mutated)
        self.assertEqual((codes, counts), ([0, 0, 0, 0, 0], (2, 2, 0)), msg=logs[-2000:])

    def test_checkout_order_mutations_are_rejected_and_unsafe(self):
        wait, deploy = EXPECTED_STEPS[1], EXPECTED_STEPS[3]
        bypass = [('candidate', wait), ('candidate', deploy)]
        cases = {
            'candidate verifier only': ((2, 1, 3), (0, 1, 1), bypass),
            'candidate before wait': ((0, 2, 1, 3), (0, 1, 1), bypass),
            'no candidate checkout': ((0, 1, 3), (2, 1, 0), [('trusted', wait), ('trusted', deploy)]),
        }
        for label, (order, counts, journal) in cases.items():
            with self.subTest(label):
                mutated = '\n\n'.join(PARTS[i] for i in order)
                self.assertTrue(workflow_problems(mutated))
                codes, got, logs, steps = self.run_workflow(JOB_HEADER + mutated)
                self.assertEqual((set(codes), got, steps), ({0}, counts, journal), msg=logs[-2000:])


# ---------- helper unit tests ----------

class Clock:
    def __init__(self):
        self.t = 0.0
        self.sleeps = []

    def __call__(self):
        return self.t

    def sleep(self, seconds):
        self.sleeps.append(seconds)
        self.t += seconds


class Reader:
    """Scripted reader; repeats the last result; each read costs clock time."""

    def __init__(self, clock, results, cost=1.0):
        self.clock, self.results, self.cost = clock, list(results), cost
        self.timeouts = []

    def __call__(self, timeout):
        self.timeouts.append(timeout)
        self.clock.t += self.cost
        index = min(len(self.timeouts), len(self.results)) - 1
        return self.results[index]


def fake_run(returncode=0, stdout=b'', stderr=b'', exc=None, calls=None):
    def run(argv, **kwargs):
        if calls is not None:
            calls.append((argv, kwargs))
        if exc is not None:
            raise exc
        return subprocess.CompletedProcess(argv, returncode, stdout, stderr)
    return run


GREEN = ('ok', page(green_runs()))
PENDING = ('ok', page(replace_run(green_runs(), 0, status='in_progress', conclusion=None)))


class HelperCase(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.h = load_helper()

    def setUp(self):
        self.out = io.StringIO()
        redirect = contextlib.redirect_stdout(self.out)
        redirect.__enter__()
        self.addCleanup(redirect.__exit__, None, None, None)

    def run_wait(self, results, cost=1.0, budget=None):
        clock = Clock()
        reader = Reader(clock, results, cost)
        kwargs = {} if budget is None else {'budget': budget}
        code = self.h.wait(reader, SHA, clock=clock, sleep=clock.sleep, **kwargs)
        return code, reader, clock


class DriftTest(HelperCase):
    def test_required_names_match_test_list(self):
        self.assertEqual(self.h.REQUIRED, frozenset(REQUIRED_NAMES))
        self.assertEqual(self.h.SELF_NAME, SELF)

    def test_required_names_exist_as_workflow_jobs(self):
        names = workflow_names(sorted(WORKFLOWS.glob('*.y*ml')))
        for name in sorted(self.h.REQUIRED):
            with self.subTest(name=name):
                self.assertIn(name, names)

    def test_self_name_is_deploy_job(self):
        self.assertIn(self.h.SELF_NAME, workflow_names([DEPLOY_WF]))

    def test_workflow_names_ignores_stale_non_job_labels(self):
        fixture = (
            'name: Old Job\n'
            'env:\n'
            '  OUTER:\n'
            '    name: Old Job\n'
            'jobs:\n'
            '  # name: Old Job\n'
            '  build:\n'
            "    name: 'New Job'\n"
            '    env:\n'
            '      name: Old Job\n'
            '    steps:\n'
            '      - name: Old Job\n'
            '  test:\n'
            '    name: "Tests"\n'
            'concurrency:\n'
            '  group:\n'
            '    name: Old Job\n'
            '\n'
            '\n'
        )
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'wf.yml'
            path.write_text(fixture, encoding='utf-8')
            names = workflow_names([path])
        self.assertEqual(names, {'New Job', 'Tests'})
        self.assertNotIn('Old Job', names)


class PureFunctionTest(HelperCase):
    def test_log_formats(self):
        self.h.log(SHA, 'ok', 2, 3.4)
        self.h.log(SHA, 'green', None, 7.6)
        lines = self.out.getvalue().splitlines()
        self.assertEqual(lines[0], f'wait-checks sha={SHA} class=ok attempt=2 elapsed=3s')
        self.assertEqual(lines[1], f'wait-checks sha={SHA} class=green elapsed=8s')

    def test_classify_failure(self):
        cases = [
            (None, 'fatal'),
            (b'connection refused', 'fatal'),
            ('error connecting to api.github.com', 'transient'),
            ('read: Connection reset by peer', 'transient'),
            ('dial tcp: i/o timeout', 'transient'),
            ('net/http: TLS handshake timeout', 'transient'),
            ('unexpected EOF', 'transient'),
            ('connection refused', 'transient'),
            ('something odd', 'fatal'),
            ('', 'fatal'),
            ('error connecting to api.github.com: HTTP 401', 'fatal'),
            ('connection refused: bad credentials', 'fatal'),
            ('i/o timeout: permission denied', 'fatal'),
            ('unexpected eof (token expired)', 'fatal'),
            ('connection reset by peer; Forbidden', 'fatal'),
            ('auth required', 'fatal'),
        ]
        for stderr, expected in cases:
            with self.subTest(stderr=stderr):
                self.assertEqual(self.h.classify_failure(stderr), expected)

    def test_decode(self):
        self.assertEqual(self.h.decode(b'abc'), 'abc')
        self.assertEqual(self.h.decode('abc'), 'abc')
        self.assertIsNone(self.h.decode(None))
        self.assertEqual(self.h.decode(b'\xff', 'replace'), '\ufffd')
        with self.assertRaises(UnicodeDecodeError):
            self.h.decode(b'\xff')

    def test_merge_pages_rejects(self):
        cases = [
            'x', [], ['x'], [{}],
            [{'check_runs': 'x', 'total_count': 1}],
            [{'check_runs': [], 'total_count': True}],
            [{'check_runs': [], 'total_count': '1'}],
            [{'check_runs': []}],
            [page([check_run('a')], 2), page([check_run('b')], 3)],
        ]
        for pages in cases:
            with self.subTest(pages=pages):
                self.assertIsNone(self.h.merge_pages(pages))

    def test_merge_pages_multi_page(self):
        a, b = check_run('a'), check_run('b')
        merged = self.h.merge_pages([page([a], 2), page([b], 2)])
        self.assertEqual(merged, {'total_count': 2, 'check_runs': [a, b]})

    def test_status_state(self):
        cases = [
            (None, None, 'malformed'),
            (1, 'success', 'malformed'),
            ('queued', None, 'pending'),
            ('in_progress', None, 'pending'),
            ('waiting', None, 'pending'),
            ('requested', None, 'pending'),
            ('pending', None, 'pending'),
            ('queued', 'success', 'malformed'),
            ('weird', 'success', 'malformed'),
            ('completed', None, 'malformed'),
            ('completed', 3, 'malformed'),
            ('completed', 'success', 'ok'),
            ('completed', 'neutral', 'ok'),
            ('completed', 'skipped', 'ok'),
            ('completed', 'failure', 'failed'),
            ('completed', 'cancelled', 'failed'),
            ('completed', 'timed_out', 'failed'),
            ('completed', 'action_required', 'failed'),
            ('completed', 'stale', 'failed'),
            ('completed', 'startup_failure', 'failed'),
            ('completed', 'mystery', 'malformed'),
        ]
        for status, conclusion, expected in cases:
            with self.subTest(status=status, conclusion=conclusion):
                self.assertEqual(self.h.status_state(status, conclusion), expected)

    def test_record_state(self):
        base = check_run('Develop gate')
        cases = [
            ('not dict', 'malformed'),
            (None, 'malformed'),
            (dict(base, name=None), 'malformed'),
            (dict(base, name='   '), 'malformed'),
            (dict(base, head_sha=OTHER_SHA), 'malformed'),
            (dict(base, app='github-actions'), 'malformed'),
            (dict(base, app={'slug': 'evil-app'}), 'malformed'),
            (dict(base, app={}), 'malformed'),
            (dict(base, app={'slug': ''}), 'malformed'),
            (check_run('Codecov', slug='codecov'), 'ok'),
            (check_run('Codecov', 'queued', None, slug='codecov'), 'pending'),
            (check_run('Codecov', conclusion='failure', slug='codecov'), 'failed'),
            (check_run(SELF, 'in_progress', None, slug='evil-app'), 'malformed'),
            (check_run(' Develop gate', slug='evil-app'), 'malformed'),
            (base, 'ok'),
            (dict(base, status='queued', conclusion=None), 'pending'),
            (dict(base, conclusion='failure'), 'failed'),
            (check_run(SELF), 'self'),
            (check_run(SELF, 'in_progress', None), 'self'),
            (check_run(SELF, 'completed', 'failure'), 'self'),
            (check_run(SELF, 'bogus', None), 'malformed'),
            (check_run(SELF, sha=OTHER_SHA), 'malformed'),
        ]
        for rec, expected in cases:
            with self.subTest(rec=rec):
                self.assertEqual(self.h.record_state(rec, SHA), expected)

    def test_evaluate(self):
        runs = green_runs()
        integration = REQUIRED_NAMES.index('Integration suite')
        cases = [
            ('green', page(runs), 'green'),
            ('not dict', [], 'invalid'),
            ('runs not list', {'total_count': 1, 'check_runs': {}}, 'invalid'),
            ('empty', page([]), 'invalid'),
            ('total bool', page(runs, True), 'invalid'),
            ('total missing', {'check_runs': runs}, 'invalid'),
            ('truncated', page(runs, len(runs) + 1), 'invalid'),
            ('malformed', page(replace_run(runs, 0, status=42)), 'invalid'),
            ('bad record type', page(runs[:-1] + ['x']), 'invalid'),
            ('failed', page(replace_run(runs, 1, conclusion='failure')), 'failed'),
            ('failed beats pending', page(replace_run(replace_run(runs, 1, conclusion='failure'),
                                                      2, status='queued', conclusion=None)), 'failed'),
            ('pending', PENDING[1], 'pending'),
            ('missing required', page(runs[1:]), 'pending'),
            ('self only', page([check_run(SELF, run_id=1)]), 'pending'),
            ('self failed ignored', page(replace_run(runs, -1, status='completed',
                                                     conclusion='failure')), 'green'),
            ('extra optional ok', page(runs + [check_run('Extra', run_id=100)]), 'green'),
            ('optional skipped ok', page(runs + [check_run('Extra', conclusion='skipped', run_id=100)]), 'green'),
            ('optional neutral ok', page(runs + [check_run('Extra', conclusion='neutral', run_id=100)]), 'green'),
            ('external optional ok', page(runs + [check_run('Codecov', slug='codecov', run_id=100)]), 'green'),
            ('external pending', page(runs + [check_run('Codecov', 'queued', None, slug='codecov', run_id=100)]),
             'pending'),
            ('external failure', page(runs + [check_run('Codecov', conclusion='failure', slug='codecov',
                                                        run_id=100)]), 'failed'),
            ('external required spoof', page(runs + [check_run('Integration suite', slug='evil-app', run_id=100)]),
             'invalid'),
            ('external self spoof', page(runs + [check_run(SELF, slug='evil-app', run_id=100)]), 'invalid'),
            ('external replaces required', page(replace_run(runs, integration, app={'slug': 'evil-app'})), 'invalid'),
            ('required skipped', page(replace_run(runs, integration, conclusion='skipped')), 'failed'),
            ('required neutral', page(replace_run(runs, integration, conclusion='neutral')), 'failed'),
            ('duplicate name distinct ids', page(runs + [check_run('Integration suite', run_id=100)]), 'green'),
            ('duplicate name aggregates skipped',
             page(runs + [check_run('Integration suite', conclusion='skipped', run_id=100)]), 'failed'),
            ('duplicate name aggregates failure',
             page(runs + [check_run('Integration suite', conclusion='failure', run_id=100)]), 'failed'),
            ('duplicate id', page(replace_run(runs, 1, id=runs[0]['id'])), 'invalid'),
            ('duplicate id with self', page(replace_run(runs, -1, id=runs[0]['id'])), 'invalid'),
            ('duplicate id beats failed', page(replace_run(runs, 1, id=runs[0]['id'], conclusion='failure')), 'invalid'),
            ('missing id', page(without_id(runs, 0)), 'invalid'),
            ('missing self id', page(without_id(runs, -1)), 'invalid'),
            ('null id', page(replace_run(runs, 0, id=None)), 'invalid'),
            ('bool id', page(replace_run(runs, 0, id=True)), 'invalid'),
            ('zero id', page(replace_run(runs, 0, id=0)), 'invalid'),
            ('negative id', page(replace_run(runs, 0, id=-3)), 'invalid'),
            ('string id', page(replace_run(runs, 0, id='7')), 'invalid'),
            ('float id', page(replace_run(runs, 0, id=7.0)), 'invalid'),
        ]
        for label, data, expected in cases:
            with self.subTest(label):
                self.assertEqual(self.h.evaluate(data, SHA), expected)


class GhReadTest(HelperCase):
    def test_invocation(self):
        calls = []
        out = json.dumps([page(green_runs())]).encode()
        kind, data = self.h.gh_read(REPO, SHA, 42.0, run=fake_run(stdout=out, calls=calls))
        self.assertEqual(kind, 'ok')
        self.assertEqual(data, page(green_runs()))
        argv, kwargs = calls[0]
        self.assertEqual(argv, GH_ARGV)
        self.assertEqual(kwargs, {'capture_output': True, 'timeout': 42.0, 'check': False})

    def test_exceptions(self):
        cases = [
            (subprocess.TimeoutExpired('gh', 1), 'transient'),
            (FileNotFoundError('gh'), 'fatal'),
            (OSError('boom'), 'fatal'),
            (ValueError('bad'), 'fatal'),
            (subprocess.SubprocessError('x'), 'fatal'),
        ]
        for exc, expected in cases:
            with self.subTest(exc=type(exc).__name__):
                result = self.h.gh_read(REPO, SHA, 1.0, run=fake_run(exc=exc))
                self.assertEqual(result, (expected, None))

    def test_nonzero_exit(self):
        cases = [
            (b'connection reset by peer', 'transient'),
            ('i/o timeout', 'transient'),
            (b'\xff HTTP 500 server error', 'fatal'),
            (b'gh: HTTP 401 Bad credentials', 'fatal'),
            (b'', 'fatal'),
            (None, 'fatal'),
        ]
        for stderr, expected in cases:
            with self.subTest(stderr=stderr):
                result = self.h.gh_read(REPO, SHA, 1.0, run=fake_run(1, b'[]', stderr))
                self.assertEqual(result, (expected, None))

    def test_bad_output(self):
        partial = json.dumps([page([check_run('a')], 2), page([check_run('b')], 3)]).encode()
        cases = [b'not json', b'\xff', None, b'{}', b'[]', b'[1]', partial]
        for stdout in cases:
            with self.subTest(stdout=stdout):
                result = self.h.gh_read(REPO, SHA, 1.0, run=fake_run(stdout=stdout))
                self.assertEqual(result, ('invalid', None))

    def test_partial_multi_page_is_not_green(self):
        runs = green_runs()
        pages = [page(runs[:5], len(runs) + 1), page(runs[5:], len(runs) + 1)]
        out = json.dumps(pages).encode()
        kind, data = self.h.gh_read(REPO, SHA, 1.0, run=fake_run(stdout=out))
        self.assertEqual(kind, 'ok')
        self.assertEqual(self.h.evaluate(data, SHA), 'invalid')

    def test_ids_across_pages(self):
        runs = green_runs()
        total = len(runs)
        cases = [
            ('unique', [page(runs[:5], total), page(runs[5:], total)], 'green'),
            ('duplicate', [page(runs[:5], total),
                           page(replace_run(runs[5:], 0, id=runs[0]['id']), total)], 'invalid'),
            ('missing', [page(runs[:5], total), page(without_id(runs[5:], 0), total)], 'invalid'),
        ]
        for label, pages, expected in cases:
            with self.subTest(label):
                out = json.dumps(pages).encode()
                kind, data = self.h.gh_read(REPO, SHA, 1.0, run=fake_run(stdout=out))
                self.assertEqual((kind, self.h.evaluate(data, SHA)), ('ok', expected))


class RetryAndWaitTest(HelperCase):
    def test_green_first_read(self):
        code, reader, clock = self.run_wait([GREEN])
        self.assertEqual((code, len(reader.timeouts), clock.sleeps), (0, 1, []))

    def test_transient_then_green_two_reads(self):
        code, reader, clock = self.run_wait([('transient', None), GREEN])
        self.assertEqual((code, len(reader.timeouts), clock.sleeps), (0, 2, [5.0]))

    def test_zero_budget_never_reads(self):
        code, reader, _ = self.run_wait([GREEN], budget=0)
        self.assertEqual((code, len(reader.timeouts)), (1, 0))

    def test_late_response_is_distrusted(self):
        code, reader, _ = self.run_wait([GREEN], cost=2000.0)
        self.assertEqual((code, len(reader.timeouts)), (1, 1))
        self.assertIn('class=deadline attempt=1', self.out.getvalue())

    def test_backoff_clamped_to_deadline(self):
        code, reader, clock = self.run_wait([('transient', None)], budget=3.0)
        self.assertEqual((code, len(reader.timeouts), clock.sleeps), (1, 1, [2.0]))

    def test_read_timeout_capped(self):
        _, reader, _ = self.run_wait([GREEN])
        self.assertEqual(reader.timeouts, [60.0])
        _, reader, _ = self.run_wait([GREEN], budget=10.0)
        self.assertEqual(reader.timeouts, [10.0])

    def test_deadline_crossed_during_validation(self):
        clock = Clock()
        reader = Reader(clock, [GREEN])

        def slow_evaluate(data, sha):
            clock.t = 5000.0
            return 'green'
        with mock.patch.object(self.h, 'evaluate', side_effect=slow_evaluate):
            code = self.h.wait(reader, SHA, clock=clock, sleep=clock.sleep)
        self.assertEqual(code, 1)
        self.assertIn('class=deadline elapsed', self.out.getvalue())

    def test_pending_without_time_for_next_poll(self):
        code, reader, clock = self.run_wait([PENDING], budget=10.0)
        self.assertEqual((code, len(reader.timeouts), clock.sleeps), (1, 1, []))

    def test_pending_takes_bounded_last_partial_poll(self):
        code, reader, clock = self.run_wait([PENDING], budget=20.0)
        self.assertEqual((code, reader.timeouts, clock.sleeps), (1, [20.0, 10.0], [9.0]))

    def test_main_rejects_bad_input(self):
        cases = [
            {},
            {'GITHUB_REPOSITORY': REPO},
            {'SHA': SHA},
            {'GITHUB_REPOSITORY': 5, 'SHA': SHA},
            {'GITHUB_REPOSITORY': REPO, 'SHA': None},
            {'GITHUB_REPOSITORY': 'noslash', 'SHA': SHA},
            {'GITHUB_REPOSITORY': '../x/y', 'SHA': SHA},
            {'GITHUB_REPOSITORY': 'a/b; rm -rf /', 'SHA': SHA},
            {'GITHUB_REPOSITORY': REPO, 'SHA': SHA.upper()},
            {'GITHUB_REPOSITORY': REPO, 'SHA': SHA[:-1]},
            {'GITHUB_REPOSITORY': REPO, 'SHA': SHA + '\n'},
        ]
        for environ in cases:
            with self.subTest(environ=environ):
                reader = mock.Mock()
                self.assertEqual(self.h.main(environ, reader), 1)
                reader.assert_not_called()
        self.assertIn('class=invalid-input', self.out.getvalue())

    def test_main_wires_reader(self):
        environ = {'GITHUB_REPOSITORY': REPO, 'SHA': SHA}
        for result, expected in ((GREEN, 0), (('fatal', None), 1)):
            with self.subTest(result=result[0]):
                reader = mock.Mock(return_value=result)
                self.assertEqual(self.h.main(environ, reader), expected)
                args = reader.call_args.args
                self.assertEqual(args[:2], (REPO, SHA))
                self.assertLessEqual(args[2], 60.0)


class Ac2NoDeployTest(HelperCase):
    def test_AC2_zero_would_deploy(self):
        runs = green_runs()
        cases = [
            ('nonretryable', [('fatal', None)]),
            ('invalid read', [('invalid', None)]),
            ('malformed', [('ok', page(replace_run(runs, 0, status=42)))]),
            ('bad record type', [('ok', page(runs + [None]))]),
            ('empty', [('ok', page([]))]),
            ('incomplete', [('ok', page(runs, len(runs) + 5))]),
            ('unexpected sha', [('ok', page(replace_run(runs, 0, head_sha=OTHER_SHA)))]),
            ('unexpected sha self', [('ok', page(replace_run(runs, -1, head_sha=OTHER_SHA)))]),
            ('wrong provenance', [('ok', page(replace_run(runs, 0, app={'slug': 'x'})))]),
            ('spoofed self', [('ok', page(replace_run(runs, -1, app={'slug': 'x'})))]),
            ('external failed', [('ok', page(runs + [check_run('Codecov', conclusion='failure', slug='codecov',
                                                               run_id=100)]))]),
            ('external pending deadline', [('ok', page(runs + [check_run('Codecov', 'queued', None, slug='codecov',
                                                                         run_id=100)]))]),
            ('failed', [('ok', page(replace_run(runs, 0, conclusion='failure')))]),
            ('stale data', [('ok', page(replace_run(runs, 0, conclusion='stale')))]),
            ('required skipped', [('ok', page(replace_run(
                runs, REQUIRED_NAMES.index('Integration suite'), conclusion='skipped')))]),
            ('required neutral', [('ok', page(replace_run(
                runs, REQUIRED_NAMES.index('Integration suite'), conclusion='neutral')))]),
            ('duplicate id', [('ok', page(replace_run(runs, 1, id=runs[0]['id'])))]),
            ('missing id', [('ok', page(without_id(runs, 0)))]),
            ('pending deadline', [PENDING]),
            ('never registered', [('ok', page(runs[1:]))]),
            ('fatal after transient', [('transient', None), ('fatal', None), GREEN]),
            ('persistent transient', [('transient', None)] * 3 + [GREEN]),
        ]
        for label, results in cases:
            with self.subTest(label):
                code, _, _ = self.run_wait(results)
                deploys = 1 if code == 0 else 0
                self.assertEqual((code, deploys), (1, 0))


class Ac3SafetyTest(HelperCase):
    def test_AC3_at_most_three_transient_reads(self):
        code, reader, clock = self.run_wait([('transient', None)])
        self.assertEqual((code, len(reader.timeouts)), (1, 3))
        self.assertEqual(clock.sleeps, [5.0, 15.0])
        self.assertNotIn('attempt=4', self.out.getvalue())

    def test_auth_error_precedes_transient(self):
        code, reader, clock = self.run_wait([('transient', None), ('fatal', None), GREEN])
        self.assertEqual((code, len(reader.timeouts), clock.sleeps), (1, 2, [5.0]))
        stderr = b'error connecting to api.github.com: HTTP 403 token rejected'
        result = self.h.gh_read(REPO, SHA, 1.0, run=fake_run(1, b'', stderr))
        self.assertEqual(result, ('fatal', None))

    def test_timeout_is_transient_and_bounded(self):
        calls = []
        run = fake_run(exc=subprocess.TimeoutExpired('gh', 60), calls=calls)
        clock = Clock()

        def read(timeout):
            clock.t += timeout
            return self.h.gh_read(REPO, SHA, timeout, run=run)
        code = self.h.wait(read, SHA, clock=clock, sleep=clock.sleep)
        self.assertEqual((code, len(calls)), (1, 3))
        self.assertTrue(all(kw['timeout'] <= 60.0 for _, kw in calls))

    def test_AC3_bounded_clock_when_pending_forever(self):
        code, reader, clock = self.run_wait([PENDING])
        self.assertEqual(code, 1)
        self.assertLessEqual(clock.t, self.h.BUDGET_SECONDS)
        self.assertLessEqual(len(reader.timeouts), self.h.BUDGET_SECONDS / 30 + 1)
        self.assertTrue(all(s == 30.0 for s in clock.sleeps[:-1]))
        self.assertTrue(0 < clock.sleeps[-1] <= 30.0)
        self.assertGreaterEqual(clock.t, self.h.BUDGET_SECONDS - self.h.POLL_SECONDS)

    def test_budget_fits_observed_ci_inside_30_minute_job(self):
        observed = (737, 1024, 841, 715, 901, 920, 917, 859, 717, 718)  # measured all-green sets, seconds
        text = DEPLOY_WF.read_text(encoding='utf-8')
        limits = [line.strip() for line in text.splitlines() if line.strip().startswith('timeout-minutes:')]
        self.assertEqual(limits, ['timeout-minutes: 30'])
        self.assertEqual(self.h.BUDGET_SECONDS, 1140.0)
        self.assertEqual(max(observed), 1024)
        self.assertGreater(self.h.BUDGET_SECONDS, max(observed))
        self.assertEqual(30 * 60.0 - self.h.BUDGET_SECONDS, 60.0 + 600.0)  # checkouts + deploy reserve

    def test_hard_deadline_with_slow_reads(self):
        clock = Clock()

        def read(timeout):
            clock.t += timeout
            return PENDING
        code = self.h.wait(read, SHA, clock=clock, sleep=clock.sleep)
        self.assertEqual(code, 1)
        self.assertLessEqual(clock.t, 1140.0)
        self.assertIn('class=deadline', self.out.getvalue())

    def test_does_not_skip_samples(self):
        results = [PENDING, ('transient', None), PENDING, GREEN]
        code, reader, clock = self.run_wait(results)
        self.assertEqual((code, len(reader.timeouts)), (0, 4))
        self.assertEqual(clock.sleeps, [30.0, 5.0, 30.0])
        self.assertEqual(self.out.getvalue().count('class=pending elapsed'), 2)

    def test_green_after_failure_never_trusted(self):
        failed = ('ok', page(replace_run(green_runs(), 0, conclusion='failure')))
        code, reader, _ = self.run_wait([failed, GREEN])
        self.assertEqual((code, len(reader.timeouts)), (1, 1))

    def test_AC3_no_secret_or_body_leak(self):
        secret_err = ('connection refused ' + TOKEN + ' SECRET-BODY').encode()
        bodies = [
            fake_run(1, b'', secret_err),
            fake_run(1, b'', ('HTTP 401 ' + TOKEN).encode()),
            fake_run(0, ('SECRET-BODY ' + TOKEN).encode()),
        ]
        for run in bodies:
            with self.subTest(run=run):
                clock = Clock()
                read = Reader(clock, [self.h.gh_read(REPO, SHA, 1.0, run=run)])
                self.h.wait(read, SHA, clock=clock, sleep=clock.sleep)
        logs = self.out.getvalue()
        self.assertNotIn(TOKEN, logs)
        self.assertNotIn('SECRET-BODY', logs)
        for line in logs.splitlines():
            with self.subTest(line=line):
                self.assertRegex(line, r'^wait-checks sha=[0-9a-f]{40} class=[a-z-]+( attempt=[1-3])? elapsed=[0-9]+s$')


class EntrypointTest(unittest.TestCase):
    """Runs the helper as __main__ with an isolated environment and in-memory gh."""

    def run_main(self, environ, returncode=0, stdout=b'', stderr=b''):
        calls = []
        run = fake_run(returncode, stdout, stderr, calls=calls)
        with mock.patch.dict(os.environ, environ, clear=True), \
                mock.patch('subprocess.run', run), \
                mock.patch('time.sleep'), \
                contextlib.redirect_stdout(io.StringIO()), \
                self.assertRaises(SystemExit) as ctx:
            runpy.run_path(str(HELPER), run_name='__main__')
        return ctx.exception.code, [argv for argv, _ in calls]

    def test_entrypoint_exit_codes(self):
        environ = {'GITHUB_REPOSITORY': REPO, 'SHA': SHA}
        green = json.dumps([page(green_runs())]).encode()
        cases = [
            ('green', environ, {'stdout': green}, 0, [GH_ARGV]),
            ('auth error', environ, {'returncode': 1, 'stderr': b'gh: HTTP 401 Bad credentials'}, 1, [GH_ARGV]),
            ('missing sha', {'GITHUB_REPOSITORY': REPO}, {'stdout': green}, 1, []),
            ('bad repository', {'GITHUB_REPOSITORY': '../x/y', 'SHA': SHA}, {'stdout': green}, 1, []),
        ]
        for label, env, gh, expected, argvs in cases:
            with self.subTest(label):
                self.assertEqual(self.run_main(env, **gh), (expected, argvs))


if __name__ == '__main__':
    unittest.main()
