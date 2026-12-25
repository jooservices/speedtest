"""JOOST-280 regression suite for scripts/test-matrix.mjs. Offline; writes only to fresh temp dirs."""
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from collections import Counter
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
SCRIPT = REPO / 'scripts' / 'test-matrix.mjs'
SPEC = REPO / 'docs' / 'openapi.yaml'
PINNED_OPS = 106  # historical spec-106 floor; live count is derived from the YAML
# Extracted from 30705521:docs/openapi.yaml, retaining only method, path and operationId.
PIN_SPEC = REPO / 'tests' / 'lib' / 'fixtures' / 'openapi-30705521-operations.json'
SKIP_DIRS = {'node_modules', '.git', '.tmp', 'vendor'}
LOAD = 'const m = await import(process.argv[1]); console.log(JSON.stringify(m.loadOps(process.argv[2])));'
# Independent structural read: operationId of every HTTP-method entry under paths (null if absent).
SPEC_IDS = ("import YAML from 'yaml'; import { readFileSync } from 'node:fs';"
            " const verbs = ['get', 'put', 'post', 'delete', 'options', 'head', 'patch', 'trace'];"
            " const paths = YAML.parse(readFileSync(0, 'utf8')).paths ?? {};"
            " console.log(JSON.stringify(Object.values(paths).flatMap(item =>"
            " verbs.filter(v => item && v in item).map(v => item[v]?.operationId ?? null))));")


def run(root, *args):
    # Script stays in the repo so its yaml import resolves; --root selects the disposable tree.
    return subprocess.run(['node', str(SCRIPT), '--root', str(root), *args],
                          capture_output=True, text=True, timeout=120)


def load_ops(root):
    out = subprocess.run(['node', '--input-type=module', '-e', LOAD, SCRIPT.as_uri(), str(root)],
                         capture_output=True, text=True, timeout=60, check=True)
    return json.loads(out.stdout)


def counts(proc):
    m = re.search(r'operations (\d+), without a test (\d+)', proc.stdout)
    if not m:
        raise AssertionError(proc.stdout + proc.stderr)
    return int(m.group(1)), int(m.group(2))


def rows(root):
    table = {}
    for line in (Path(root) / 'docs' / 'test-matrix.md').read_text().splitlines():
        cells = [c.strip() for c in line.strip().strip('|').split('|')]
        if line.startswith('| ') and len(cells) == 4 and cells[0] != 'Operation':
            table[cells[0]] = re.findall(r'`([^`]+)`', cells[3])
    return table


def spec_op_ids(text):
    # cwd=REPO so the installed yaml package resolves wherever the suite is launched from.
    out = subprocess.run(['node', '--input-type=module', '-e', SPEC_IDS], input=text, cwd=REPO,
                         capture_output=True, text=True, timeout=60, check=True)
    return sorted(json.loads(out.stdout), key=str)


def concrete(path):
    return re.sub(r'\{[^}]+\}', 't1', path)


def tree(tmp, spec_text, files):
    root = Path(tmp)
    (root / 'docs').mkdir()
    (root / 'docs' / 'openapi.yaml').write_text(spec_text)
    for rel, text in files.items():
        p = root / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text)
    return root


class ApiMatrixTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.spec = SPEC.read_text()
        cls.ids = spec_op_ids(cls.spec)
        cls.total = len(cls.ids)
        cls.ops = load_ops(REPO)
        by_id = {o['id']: o for o in cls.ops}
        cls.export, cls.detail = by_id['exportFilteredCSV'], by_id['getResult']
        cls.export_url, cls.detail_url = concrete(cls.export['path']), concrete(cls.detail['path'])

    def witnesses(self):
        e, d = self.export_url, self.detail_url
        return {
            'tests/export.mjs': f"test('export', async () => {{ await fetch('{e}'); }});\n",
            'tests/detail.mjs': f"test('detail', async () => {{ await fetch('{d}'); }});\n",
            'tests/post.mjs': f"test('post', async () => {{ await postJSON('{e}', {{}}); await postJSON('{d}', {{}}); }});\n",
            'tests/fixture.mjs': f"const unused = ['{e}', '{d}'];\n",
        }

    def test_AC1_pinned_spec_controls_credit_nothing(self):
        bad = [i for i, n in Counter(self.ids).items() if n > 1 or not isinstance(i, str)]
        self.assertEqual(bad, [], 'duplicate or missing operationId')
        self.assertGreaterEqual(self.total, PINNED_OPS)
        self.assertEqual(sorted((o['id'] for o in self.ops), key=str), self.ids)
        self.controls_credit_nothing(self.spec, self.ops)

    def controls_credit_nothing(self, spec_text, ops):
        # Empty, comment-only and response-only trees must credit nothing against the given spec.
        comments = ''.join(f"// await fetch('{concrete(o['path'])}')\n/* postJSON('{concrete(o['path'])}', {{}}) */\n" for o in ops)
        by_id = {o['id']: o for o in ops}
        e = concrete(by_id.get('exportFilteredCSV', self.export)['path'])
        d = concrete(by_id.get('getResult', self.detail)['path'])
        mock = (f"const unusedExport = '{e}';\nconst unusedDetail = '{d}';\n"
                f"await page.route('**{e}', r => r.fulfill({{ body: '' }}));\n"
                f"await page.waitForResponse(r => r.url().includes('{e}'));\n"
                f"assert.ok(response('{d}'));\n")
        for name, files in [('empty', {}), ('comment', {'tests/comment.mjs': comments}), ('mock', {'tests/mock.mjs': mock})]:
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                proc = run(tree(tmp, spec_text, files), '--missing')
                self.assertEqual(proc.returncode, 1, proc.stderr)
                self.assertEqual(counts(proc), (len(ops), len(ops)))

    def test_AC1_pinned_30705521_controls_credit_nothing(self):
        # Jira pins 30705521 at 106 operations; the same empty, comment and response-only controls run against that spec.
        text = PIN_SPEC.read_text()
        self.assertEqual(len(spec_op_ids(text)), PINNED_OPS)
        with tempfile.TemporaryDirectory() as tmp:
            ops = load_ops(tree(tmp, text, {}))
        self.assertEqual(len(ops), PINNED_OPS)
        def identity(row):
            return row['method'], row['path'], row['id']

        self.assertFalse({identity(row) for row in ops} - {identity(row) for row in self.ops})
        self.controls_credit_nothing(text, ops)

    def test_AC1_pin_fixture_matches_commit_when_history_present(self):
        def git(*a):
            return subprocess.run(['git', '-C', str(REPO), *a], capture_output=True)
        if git('cat-file', '-e', '30705521^{commit}').returncode:
            self.skipTest('commit 30705521 is not in this checkout')
        historical = git('show', '30705521:docs/openapi.yaml')
        self.assertEqual(historical.returncode, 0, historical.stderr)
        with tempfile.TemporaryDirectory() as pinned, tempfile.TemporaryDirectory() as inventory:
            original = load_ops(tree(pinned, historical.stdout.decode(), {}))
            projected = load_ops(tree(inventory, PIN_SPEC.read_text(), {}))
        self.assertEqual(original, projected)

    def test_AC2_attribution_and_gap(self):
        self.assertEqual((self.export['method'], self.detail['method']), ('GET', 'GET'))
        with tempfile.TemporaryDirectory() as tmp:
            root = tree(tmp, self.spec, self.witnesses())
            run(root, '--write')
            table = rows(root)
            self.assertEqual(table['exportFilteredCSV'], ['tests/export.mjs'])
            self.assertEqual(table['getResult'], ['tests/detail.mjs'])
            for op_id, hits in table.items():
                self.assertNotIn('tests/fixture.mjs', hits)
                if op_id != 'exportFilteredCSV':
                    self.assertNotIn('tests/export.mjs', hits)
                if op_id != 'getResult':
                    self.assertNotIn('tests/detail.mjs', hits)
        spec = json.dumps({'openapi': '3.0.0', 'paths': {
            self.export['path']: {'get': {'operationId': 'exportFilteredCSV'}},
            self.detail['path']: {'get': {'operationId': 'getResult'}}}})
        with tempfile.TemporaryDirectory() as tmp:
            root = tree(tmp, spec, self.witnesses())
            self.assertEqual(run(root, '--missing').returncode, 0)
            (root / 'tests' / 'export.mjs').unlink()
            proc = run(root, '--missing')
            self.assertEqual(proc.returncode, 1)
            self.assertIn('MISSING GET ' + self.export['path'] + ' (exportFilteredCSV)', proc.stdout)
            self.assertNotIn('(getResult)', proc.stdout)

    def test_AC2_reviewer_false_credit_repros(self):
        e, d = self.export_url, self.detail_url
        spec = json.dumps({'openapi': '3.0.0', 'paths': {
            self.export['path']: {'get': {'operationId': 'exportFilteredCSV'}},
            self.detail['path']: {'get': {'operationId': 'getResult'}}}})
        repros = [
            ('tests/s.mjs', f"console.log('retry get({e})');\n"),
            ('tests/m.mjs', f"new Map().get('{d}');\n"),
            ('tests/h.mjs', f"await fetch('/api/health', {{ headers: {{ 'x-ref': '{e}' }} }});\n"),
            ('tests/q.mjs', f"await fetch('/api/login?next={e}');\n"),
            ('tests/b.mjs', f"const u = '/api/health', spare = '{e}';\nawait fetch(u);\n"),
            ('tests/p.mjs', f"const url = '{d}';\nconst hit = async url => fetch(url);\nawait hit('/api/health');\n"),
            ('tests/v.mjs', f"const method = 'POST';\nawait fetch('{e}', {{ method }});\n"),
            ('v_test.go', f'package v\nfunc TestV(t *testing.T) {{ do(h, tc.method, "{d}", `["GET","PUT"]`, nil) }}\n'),
            ('tests/k.mjs', f"test('x', {{ skip: true }}, async () => {{ await fetch('{e}'); }});\n"),
            ('y_test.go', f'package y\nfunc TestX(t *testing.T) {{\n\tt.Skip("later")\n\t_ = httptest.NewRequest("GET", "{e}", nil)\n}}\n'),
            ('u_test.go', f'package u\nfunc TestU(t *testing.T) {{\n\tu := srv.URL\n\tdo(h, http.MethodGet, u, `{{"next":"{e}"}}`, nil)\n}}\n'),
            ('tests/t.mjs', f"await get(target, {{ next: '{d}' }});\n"),
            ('tests/o.mjs', f"const opts = {{ method: 'DELETE' }};\nawait fetch('{d}', opts);\n"),
            ('tests/r.mjs', f"await fetch('{e}', {{ ...init }});\n"),
            ('tests/dk.mjs', f"await fetch('{e}', {{ method: 'GET', method: 'POST' }});\n"),
            ('tests/ck.mjs', f"await fetch('{e}', {{ ['method']: 'POST' }});\n"),
            ('g_test.go', f'package g\nfunc TestG(t *testing.T) {{ _ = store.Get(ctx, "{d}") }}\n'),
            ('j_test.go', f'package j\nfunc TestJ(t *testing.T) {{ dashboardGet(handler, target, `{{"next":"{d}"}}`) }}\n'),
            ('tests/sp.mjs', f"await get(t, opts, {{ ...body, next: '{e}' }});\n"),
        ]
        for rel, src in repros:
            with self.subTest(rel), tempfile.TemporaryDirectory() as tmp:
                proc = run(tree(tmp, spec, {rel: src}), '--missing')
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertEqual(counts(proc), (2, 2), proc.stdout)

    def test_AC2_bound_prefix_and_nested_template(self):
        # JOOST-280: base + '/leaf' credits only the joined route; template text, nested templates included, is never code.
        base, leaf = self.export['path'].rsplit('/', 1)
        base = concrete(base)
        nested = f"const label = `${{enabled ? `fetch('{self.detail_url}')` : ''}}`;\n"
        cases = [
            ('bound prefix', f"const base = '{base}';\nawait fetch(base + '/{leaf}');\n", {'exportFilteredCSV'}),
            ('unbound prefix', f"await fetch(other + '/{leaf}');\n", set()),
            ('opaque tail', f"const base = '{base}';\nawait fetch(base + stub());\n", set()),
            ('nested template only', nested, set()),
            ('nested template then real request', nested + f"await fetch('{self.export_url}');\n", {'exportFilteredCSV'}),
        ]
        for name, src, want in cases:
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                root = tree(tmp, self.spec, {'tests/c.mjs': src})
                run(root, '--write')
                self.assertEqual({op for op, hits in rows(root).items() if hits}, want)

    def test_AC2_helper_route_position_with_and_without_harness_args(self):
        e, d = self.export_url, self.detail_url
        spec = json.dumps({'openapi': '3.0.0', 'paths': {
            self.export['path']: {'get': {'operationId': 'exportFilteredCSV'}},
            self.detail['path']: {'get': {'operationId': 'getResult'}}}})
        files = {
            'w_test.go': (f'package w\nfunc TestW(t *testing.T) {{\n\tsession := login(t)\n'
                          f'\trec := dashboardGet(handler, session, "{d}?range=24h")\n'
                          f'\tif rec := dashboardGet(handler, "", srv.URL+"{e}"); rec.Code != 401 {{\n\t}}\n}}\n'),
            'tests/n.mjs': f"test('n', async () => {{ await get('{e}'); }});\n",
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = tree(tmp, spec, files)
            self.assertEqual(run(root, '--write').returncode, 0)
            table = rows(root)
            self.assertEqual(table['getResult'], ['w_test.go'])
            self.assertEqual(table['exportFilteredCSV'], ['tests/n.mjs', 'w_test.go'])

    def test_AC2_shadowing_composition_and_fixture_scope(self):
        # JOOST-280: each fixture runs alone against a one-operation spec; credited means getA is covered.
        spec = json.dumps({'openapi': '3.0.0', 'paths': {'/api/a/{id}': {'get': {'operationId': 'getA'}}}})
        go = 'package a\nfunc TestA(t *testing.T) {\n    %s\n}\n'
        cases = [
            ('identity arrow', 'tests/i.mjs', True,
             "const url = '/api/a/1';\nconst identity = url => url;\nawait fetch(url);\n"),
            ('identity block arrow', 'tests/ib.mjs', True,
             "const url = '/api/a/1';\nconst identity = (url) => {\n  return url;\n};\nawait fetch(url);\n"),
            ('outer call after block arrow', 'tests/ob.mjs', True,
             "const url = '/api/a/1';\nconst hit = (url) => {\n  return fetch(url);\n};\nawait hit('/api/health');\nawait fetch(url);\n"),
            ('shadowed expression arrow', 'tests/se.mjs', False,
             "const url = '/api/a/1';\nconst hit = url => fetch(url);\nawait hit('/api/health');\n"),
            ('shadowed block arrow', 'tests/sb.mjs', False,
             "const url = '/api/a/1';\nconst hit = async (url) => {\n  await fetch(url);\n};\nawait hit('/api/health');\n"),
            ('nested shadowed arrow', 'tests/sn.mjs', False,
             "const url = '/api/a/1';\nconst outer = () => {\n  const inner = url => fetch(url);\n  return inner('/api/health');\n};\nawait outer();\n"),
            ('call wraps literal', 'tests/cw.mjs', False,
             "import { stub } from './helpers.mjs';\nawait fetch(stub('/api/a/1'));\n"),
            ('bound concat with call', 'tests/cc.mjs', False,
             "import { stub } from './helpers.mjs';\nlet u = '/api/a/1' + stub();\nawait fetch(u);\n"),
            ('inline concatenation', 'tests/ic.mjs', True, "const id = 1;\nawait fetch('/api/a/' + id);\n"),
            ('bound concatenation', 'tests/bc.mjs', True, "const id = 1;\nconst u = '/api/a/' + id;\nawait fetch(u);\n"),
            ('template', 'tests/tp.mjs', True, "const id = 1;\nawait fetch(`/api/a/${id}`);\n"),
            ('local Map then fixture', 'tests/mf.mjs', True,
             "test('local', async () => {\n  const request = new Map();\n  request.set('k', 1);\n});\n"
             "test('fixture', async ({ request }) => {\n  await request.get('/api/a/1');\n});\n"),
            ('fixture then local Map', 'tests/fm.mjs', True,
             "test('fixture', async ({ request }) => {\n  await request.get('/api/a/1');\n});\n"
             "test('local', async () => {\n  const request = new Map();\n  request.set('k', 1);\n});\n"),
            ('local Map get', 'tests/lm.mjs', False,
             "test('local', async () => {\n  const request = new Map();\n  request.get('/api/a/1');\n});\n"),
            ('go inline concat', 'a_test.go', True, go % 'do(h, http.MethodGet, "/api/a/"+id, "", nil)'),
            ('go bound path', 'b_test.go', True, go % 'path := "/api/a/" + id\n    do(h, http.MethodGet, path, "", nil)'),
            ('go client verb', 'c_test.go', True, go % 'c.do(http.MethodGet, "/api/a/1", "")'),
            ('go dynamic verb', 'd_test.go', False, go % 'do(h, tc.method, "/api/a/"+id, "", nil)'),
            ('go comment', 'e_test.go', False, go % '// do(h, http.MethodGet, "/api/a/"+id, "", nil)'),
            ('newline expression arrow', 'tests/ne.mjs', False,
             "const url = '/api/a/1';\nconst hit = (url) =>\n  request\n    .get(url);\nawait hit('/api/health');\n"),
            ('outer call after newline expression arrow', 'tests/on.mjs', True,
             "const url = '/api/a/1';\nconst hit = (url) =>\n  request\n    .get(url);\nawait hit('/api/health');\nawait fetch(url);\n"),
            ('hook reassigns Map', 'tests/hm.mjs', False,
             "let request;\nbeforeEach(() => {\n  request = new Map();\n});\ntest('local', async () => {\n  request.get('/api/a/1');\n});\n"),
            ('slash then opaque call', 'tests/sc.mjs', False,
             "const other = () => '/api/health';\nawait fetch('/api/a/' + other());\n"),
            ('go strconv segment', 'f_test.go', True, go % 'do(h, http.MethodGet, "/api/a/"+strconv.Itoa(id), "", nil)'),
            ('prefix keyword ends line in concise arrow', 'tests/pk.mjs', False,
             "const url = '/api/a/1';\nconst hit = async (url) =>\n  await\n    fetch(url);\nawait hit('/api/health');\n"),
            ('regex comma in concise arrow', 'tests/rc.mjs', False,
             "const url = '/api/a/1';\nconst hit = url => /a,b/.test(url) && fetch(url);\nawait hit('/api/health');\n"),
            ('same-block request binding before declaration', 'tests/lb.mjs', False,
             "test('local', async () => {\n  const go = () => request.get('/api/a/1');\n  const request = new Map();\n  go();\n});\n"),
            ('regex ungrouped comma in concise arrow', 'tests/rg.mjs', False,
             "const url = '/api/a/1';\nconst hit = url => /health|,/.test(url) && fetch(url);\nawait hit('/api/health');\n"),
            ('await newline fetch in unparenthesised async arrow', 'tests/aw.mjs', False,
             "const url = '/api/a/1';\nconst hit = async url =>\n  await\n  fetch(url);\nawait hit('/api/health');\n"),
            ('later same-block const shadows outer url in closure', 'tests/ls.mjs', False,
             "const url = '/api/a/1';\nconst run = async () => {\n  const go = () => fetch(url);\n  const url = '/api/health';\n  await go();\n};\nawait run();\n"),
            ('later const shadows across nested block', 'tests/ln.mjs', False,
             "const url = '/api/a/1';\nconst run = async () => {\n  if (ok) {\n    await fetch(url);\n  }\n  const url = '/api/health';\n};\nawait run();\n"),
            ('later const of another name keeps binding', 'tests/lo.mjs', True,
             "const url = '/api/a/1';\nconst run = async () => {\n  await fetch(url);\n  const other = '/api/health';\n};\nawait run();\n"),
            ('later const in nested block keeps binding', 'tests/lk.mjs', True,
             "const url = '/api/a/1';\nconst run = async () => {\n  await fetch(url);\n  { const url = '/api/health'; }\n};\nawait run();\n"),
            ('postfix increment then division', 'tests/pi.mjs', True,
             "let n=1; n++ / fetch('/api/a/1') / 2;\n"),
            ('postfix decrement then division', 'tests/pd.mjs', True,
             "let n=1; n-- / fetch('/api/a/1') / 2;\n"),
            ('statement regex after if head', 'tests/sr.mjs', True,
             "if (true) /'/.test('');\nawait fetch('/api/a/1');\n"),
            ('statement regex after if head, route only in console.log', 'tests/sq.mjs', False,
             "if (true) /'/.test('');\nconsole.log('retry get(/api/a/1)');\n"),
            ('earlier quoted regex then console.log stays uncredited', 'tests/qr.mjs', False,
             "const re = /'/;\nconst m = 'x';\nconsole.log('retry get(/api/a/1)');\n"),
        ]
        for name, rel, credited, src in cases:
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                proc = run(tree(tmp, spec, {rel: src}), '--missing')
                out = proc.stdout + proc.stderr
                self.assertEqual(counts(proc), (1, 0 if credited else 1), out)
                self.assertEqual(proc.returncode, 0 if credited else 1, out)
                if credited:
                    self.assertNotIn('MISSING', proc.stdout)
                else:
                    self.assertIn('MISSING GET /api/a/{id} (getA)', proc.stdout)

    def test_AC3_real_tree_regenerates_and_detects_stale(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for dirpath, dirs, names in os.walk(REPO):
                dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS)
                for name in names:
                    rel = Path(dirpath, name).relative_to(REPO)
                    if (rel.as_posix() == 'docs/openapi.yaml' or name.endswith('_test.go')
                            or (rel.parts[0] == 'tests' and name.endswith(('.mjs', '.sql')))):
                        (root / rel).parent.mkdir(parents=True, exist_ok=True)
                        shutil.copyfile(REPO / rel, root / rel)
            doc = root / 'docs' / 'test-matrix.md'
            first = run(root, '--write')
            once = doc.read_bytes()
            second = run(root, '--write')
            self.assertEqual(once, doc.read_bytes())
            self.assertEqual(first.stdout, second.stdout)
            self.assertEqual(counts(first), (self.total, 0), first.stdout)
            self.assertEqual(first.returncode, 0)
            table = rows(root)
            self.assertEqual(sorted(table), self.ids)
            self.assertEqual([op for op, hits in table.items() if not hits], [])
            self.assertEqual(once, (REPO / 'docs' / 'test-matrix.md').read_bytes())
            self.assertEqual(run(root).returncode, 0)
            doc.write_bytes(once + b'stale\n')
            stale = run(root)
            self.assertEqual(stale.returncode, 1)
            self.assertIn('stale', stale.stderr)
            self.assertEqual(doc.read_bytes(), once + b'stale\n')


if __name__ == '__main__':
    unittest.main()
