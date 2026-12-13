#!/usr/bin/env python3
"""Wiki lint. Component 1: footnote sources. Component 2: structure
(structure.py: page/section size, footnote pairing, frontmatter, links, names).
GOLDEN: ships with foci (shared/skills/household-wiki/). Overwritten on restart.

Checks every wiki footnote points at a real source file (and heading).

Footnote form: [^n]: agent:path[.md] [§ heading][; agent:path ...]
An agent prefix resolves to the directory of that name beside the vault (the
foci home layout: <home>/wiki next to <home>/<agent>); --root NAME=DIR adds or
overrides one. Exit 1 if any cited file is missing. Exit 2 if the vault is not
a directory or holds no pages (a wrong directory must not read as a clean
pass). Missing headings are reported as warnings (headings get renamed; a missing file is a fabrication).
A heading counts as found if it matches a # line or appears anywhere in the
file (bold labels). The last line names the page count and the vault's absolute
path, as confirmation the right directory was linted.

Usage: lint.py [-h] [vault] [--root NAME=DIR ...] [--selftest]
  vault defaults to <foci home>/wiki, where <foci home> holds shared/skills/
  (this script's directory is <foci home>/shared/skills/household-wiki/).
"""
import re, sys, os, pathlib, tempfile


def default_vault():
    """<foci home>/wiki, found from this file's deployed location."""
    return str(pathlib.Path(os.path.abspath(__file__)).parents[3] / 'wiki')


def sibling_roots(vault):
    """Every directory beside the vault, by name: the agents' workspaces in a
    foci home (an unrelated sibling only matters if a footnote names it)."""
    parent = pathlib.Path(os.path.abspath(vault)).parent
    vname = pathlib.Path(os.path.abspath(vault)).name
    return {c.name: str(c) for c in parent.iterdir()
            if c.is_dir() and c.name != vname and re.fullmatch(r'[a-z]+', c.name)}


DEF = re.compile(r'^\[\^([^\]]+)\]:\s*(.*)$')
REF = re.compile(r'\b([a-z]+):([\w./-]+?\.(?:md|json|txt|py|toml|yaml|yml|sh))(?:\s*§\s*([^;(]+))?')

def norm(s):
    return re.sub(r'[^a-z0-9]+', ' ', s.lower()).strip()

_head_cache = {}
def headings(path):
    if path not in _head_cache:
        try:
            with open(path, encoding='utf-8', errors='replace') as f:
                _head_cache[path] = [norm(l.lstrip('#')) for l in f if l.startswith('#')]
        except OSError:
            _head_cache[path] = []
    return _head_cache[path]

def check(vault, roots=None):
    if roots is None:
        roots = sibling_roots(vault)
    errs, warns, nrefs, nodef = [], [], 0, []
    for p in sorted(pathlib.Path(vault).rglob('*.md')):
        if '_meta' in p.parts:
            continue
        rel = p.relative_to(vault)
        for i, line in enumerate(p.read_text(encoding='utf-8').splitlines(), 1):
            m = DEF.match(line)
            if not m:
                continue
            refs = list(REF.finditer(m.group(2)))
            refs = [r for r in refs if r.group(1) in roots]
            if not refs:
                if re.search(r"\b[A-Z][a-z]+('s)? (ruling|said|told)|\b[A-Z][a-z]+ observation, \d{4}-\d{2}-\d{2}", m.group(2)):
                    continue  # a chat ruling or a dated live observation is a valid source with no file
                nodef.append(f'{rel}:{i}: no agent:path ref: {m.group(2)[:100]}')
                continue
            for r in refs:
                nrefs += 1
                agent, path, head = r.group(1), r.group(2), r.group(3)
                if agent not in roots:
                    errs.append(f'{rel}:{i}: unknown/excluded source agent {agent!r}: {agent}:{path}')
                    continue
                full = os.path.join(roots[agent], path)
                if not os.path.isfile(full):
                    errs.append(f'{rel}:{i}: missing file {agent}:{path}')
                    continue
                if head:
                    h = norm(head)
                    if h and not any(h in x or x in h for x in headings(full) if x) \
                            and h not in norm(open(full, encoding='utf-8', errors='replace').read()):
                        hint = ''
                        for c in sorted(pathlib.Path(full).parent.glob('*.md')):
                            if str(c) != full and h in norm(c.read_text(encoding='utf-8', errors='replace')):
                                hint = f' (found in {agent}:{os.path.relpath(c, roots[agent])})'
                                break
                        warns.append(f'{rel}:{i}: heading not found in {agent}:{path}: § {head.strip()}{hint}')
    return errs, warns, nrefs, nodef

def selftest():
    with tempfile.TemporaryDirectory() as d:
        src = os.path.join(d, 'src'); os.makedirs(src + '/memory')
        open(src + '/memory/a.md', 'w').write('# Day\n## Real heading\nx\n')
        v = os.path.join(d, 'v'); os.makedirs(v)
        open(v + '/p.md', 'w').write(
            'x[^1][^2][^3]\n\n[^1]: t:memory/a.md § Real heading\n'
            '[^2]: t:memory/nope.md\n[^3]: t:memory/a.md § Fake heading\n')
        e, w, n, _ = check(v, {'t': src})
        assert n == 3 and len(e) == 1 and 'nope' in e[0] and len(w) == 1 and 'Fake' in w[0], (e, w, n)
        # No roots given: the prefix resolves to the directory beside the vault.
        open(v + '/p.md', 'w').write('x[^1][^2]\n\n[^1]: src:memory/a.md § Real heading\n[^2]: src:memory/nope.md\n')
        e, w, n, _ = check(v)
        assert n == 2 and len(e) == 1 and 'nope' in e[0] and not w, (e, w, n)
        # Exit codes and the page-count confirmation (#3356).
        import io, contextlib
        def run(argv):
            out, err = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                rc = main(argv)
            return rc, out.getvalue(), err.getvalue()
        empty = os.path.join(d, 'empty'); os.makedirs(empty + '/_meta')
        open(empty + '/_meta/FORMAT.md', 'w').write('# not a page\n')
        rc, out, err = run([empty])
        assert rc == 2 and 'no wiki pages' in err, (rc, out, err)
        rc, out, err = run([os.path.join(v, 'p.md')])
        assert rc == 2 and 'not a directory' in err, (rc, out, err)
        good = os.path.join(d, 'good'); os.makedirs(good)
        open(good + '/g.md', 'w').write('---\ntitle: G\nupdated: 2026-01-01\n---\nX.\n')
        rc, out, err = run([good])
        assert rc == 0 and f'1 pages scanned in {good}' in out, (rc, out, err)
    print('selftest ok: 1 missing file and 1 missing heading caught, real ref passed, sibling root resolved, '
          'empty vault and page path fail, page count confirmed')

def parse_args(argv):
    vault, roots = None, {}
    i = 0
    while i < len(argv):
        a = argv[i]
        if a == '--root':
            i += 1
            if i >= len(argv) or '=' not in argv[i]:
                sys.exit('lint.py: --root needs NAME=DIR')
            name, d = argv[i].split('=', 1)
            roots[name] = d
        elif a.startswith('--root='):
            name, _, d = a[len('--root='):].partition('=')
            if not d:
                sys.exit('lint.py: --root needs NAME=DIR')
            roots[name] = d
        elif not a.startswith('-'):
            vault = a
        i += 1
    return vault, roots


def main(argv):
    """Run both lint components on the vault named in argv; return the exit code."""
    import structure
    vault, extra = parse_args(argv)
    vault = vault or default_vault()
    if not os.path.isdir(vault):
        print(f'lint.py: vault {vault!r} is not a directory (pass the wiki directory, not a page)', file=sys.stderr)
        return 2
    roots = sibling_roots(vault)
    roots.update(extra)
    e, w, n, nd = check(vault, roots)
    se, sw, sn = structure.check(vault)
    if sn == 0:
        # A wrong directory reads as an empty vault: zero pages is never a clean pass.
        print(f'lint.py: no wiki pages (*.md outside _meta/) under {os.path.abspath(vault)!r}: '
              'wrong directory? pass the wiki directory', file=sys.stderr)
        return 2
    for x in e: print('ERROR', x)
    for x in w: print('WARN ', x)
    for x in nd: print('NOREF', x)
    print(f'{n} refs checked: {len(e)} missing files, {len(w)} missing headings, {len(nd)} footnotes with no parsable ref')
    for x in se: print('ERROR', x)
    for x in sw: print('WARN ', x)
    print(f'structure: {sn} pages, {len(se)} errors, {len(sw)} warnings')
    rc = 1 if (e or se) else 0
    print(f'{"FAIL" if rc else "OK"}: {sn} pages scanned in {os.path.abspath(vault)}')
    return rc


if __name__ == '__main__':
    if '-h' in sys.argv[1:] or '--help' in sys.argv[1:]:
        print(__doc__.strip()); sys.exit(0)
    sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
    import structure
    if '--selftest' in sys.argv:
        selftest(); structure.selftest(); sys.exit(0)
    sys.exit(main(sys.argv[1:]))
