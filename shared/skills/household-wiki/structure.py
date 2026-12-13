#!/usr/bin/env python3
"""Wiki structure checker (component 2 of lint.py, which imports this module).
Run it through lint.py: python3 -I lint.py [vault] [--selftest]
GOLDEN: ships with foci (shared/skills/household-wiki/). Overwritten on restart.

Reports, per page: body over 8,000 chars; ## sections over 1,500 chars;
footnote markers without a definition in the same section, definitions
without a marker in the same section, footnote numbers defined twice on a
page; frontmatter that is not valid YAML, lacks title/updated, or has a
`sources:` key; [[links]] that resolve to no page or alias; duplicate file
names. Exit 1 if any ERROR (size findings are WARN only).
"""
import os, re, sys, glob, tempfile

try:
    import yaml
except ImportError:
    yaml = None


class _MiniYAML:
    """Fallback when PyYAML is absent (the work Mac's python3): reads the
    top-level keys and an aliases list ([a, b] or "- a" lines). It cannot
    report YAML syntax errors."""
    @staticmethod
    def safe_load(text):
        d, key = {}, None
        for line in text.splitlines():
            m = re.match(r'^([A-Za-z_][\w-]*):\s*(.*)$', line)
            if m:
                key, val = m.group(1), m.group(2).split(' #')[0].strip()
                if val.startswith('[') and val.endswith(']'):
                    d[key] = [x.strip().strip('"\'') for x in val[1:-1].split(',') if x.strip()]
                else:
                    d[key] = val.strip('"\'') if val else []
            elif key and re.match(r'^\s*-\s+', line) and isinstance(d.get(key), list):
                d[key].append(line.split('-', 1)[1].strip().strip('"\''))
        return d


if yaml is None:
    yaml = _MiniYAML

BODY_MAX, SECTION_MAX = 8000, 1500
MARK = re.compile(r'\[\^([^\]]+)\](?!:)')
DEF = re.compile(r'^\[\^([^\]]+)\]:', re.M)
LINK = re.compile(r'\[\[([^\]|#]+)(?:[#|][^\]]*)?\]\]')


def split_front(text):
    if not text.startswith('---\n'):
        return None, text
    end = text.find('\n---\n', 4)
    if end < 0:
        return None, text
    return text[4:end], text[end + 5:]


def sections(body):
    """Yield (heading, text) for the preamble and each ## section."""
    parts = re.split(r'^(## .*)$', body, flags=re.M)
    yield '(preamble)', parts[0]
    for i in range(1, len(parts), 2):
        yield parts[i][3:].strip(), parts[i] + parts[i + 1]


def check(root):
    errors, warns = [], []
    pages = [p for p in glob.glob(f'{root}/**/*.md', recursive=True)
             if '/_meta/' not in p and '/.git/' not in p]
    names, aliases = {}, set()
    for p in pages:
        n = os.path.basename(p)[:-3]
        if n in names:
            errors.append(f'{p}: duplicate file name (also {names[n]})')
        names[n] = p
    parsed = {}
    for p in pages:
        text = open(p, encoding='utf-8').read()
        fm, body = split_front(text)
        rel = os.path.relpath(p, root)
        if fm is None:
            errors.append(f'{rel}: no frontmatter')
            parsed[p] = body
            continue
        if yaml:
            try:
                d = yaml.safe_load(fm) or {}
            except Exception as e:
                errors.append(f'{rel}: frontmatter YAML error: {str(e).splitlines()[0]}')
                d = {}
            if 'sources' in d:
                errors.append(f'{rel}: frontmatter has sources:')
            if rel != 'index.md':
                for k in ('title', 'updated'):
                    if k not in d:
                        errors.append(f'{rel}: frontmatter lacks {k}')
            for a in d.get('aliases') or []:
                aliases.add(str(a).lower())
        parsed[p] = body
    targets = {n.lower() for n in names} | aliases
    for p, body in parsed.items():
        rel = os.path.relpath(p, root)
        if os.path.basename(p) != 'index.md' and len(body) > BODY_MAX:
            warns.append(f'{rel}: body {len(body)} chars > {BODY_MAX}')
        seen_defs = {}
        for head, sec in sections(body):
            if len(sec) > SECTION_MAX and head != '(preamble)' and os.path.basename(p) != 'index.md':
                warns.append(f'{rel} § {head}: {len(sec)} chars > {SECTION_MAX}')
            # ignore code spans/blocks when scanning markers
            clean = re.sub(r'```.*?```', '', sec, flags=re.S)
            clean = re.sub(r'`[^`\n]*`', '', clean)
            defs = DEF.findall(clean)
            marks = set(MARK.findall(clean))
            for d in defs:
                if d in seen_defs:
                    errors.append(f'{rel}: footnote [^{d}] defined twice ({seen_defs[d]} / {head})')
                seen_defs[d] = head
            for m in marks - set(defs):
                errors.append(f'{rel} § {head}: marker [^{m}] has no definition in this section')
            for d in set(defs) - marks:
                errors.append(f'{rel} § {head}: definition [^{d}] has no marker in this section')
        clean = re.sub(r'`[^`\n]*`', '', body)
        for l in LINK.findall(clean):
            if l.strip().lower() not in targets:
                errors.append(f'{rel}: broken link [[{l}]]')
    return errors, warns, len(pages)


def selftest():
    with tempfile.TemporaryDirectory() as d:
        open(f'{d}/good.md', 'w').write('---\ntitle: G\nupdated: 2026-01-01\n---\nX.\n\n## A\n- fact.[^1]\n\n[^1]: s\n')
        e, w, _ = check(d)
        assert not e and not w, (e, w)
        open(f'{d}/bad.md', 'w').write('---\ntitle: B: c: d\nsources: [x]\n---\n## A\n- fact.[^1] see [[nope]]\n\n## B\n[^1]: s\n' + 'y' * 9000)
        e, w, _ = check(d)
        kinds = ' '.join(e + w)
        kinds_expected = ('YAML', 'no definition', 'no marker', 'broken link', 'body')
        if yaml is _MiniYAML:  # the fallback cannot see a syntax error
            kinds_expected = ('sources:', 'no definition', 'no marker', 'broken link', 'body')
        for k in kinds_expected:
            assert k in kinds, (k, e, w)
    print('selftest ok: clean page passes, planted bad page fails on every check')


if __name__ == '__main__':
    if '--selftest' in sys.argv:
        selftest()
        sys.exit(0)
    args = [a for a in sys.argv[1:] if not a.startswith('-')]
    if not args:
        sys.exit('usage: structure.py VAULT [--selftest] (or run lint.py, which finds the vault)')
    e, w, n = check(args[0])
    if n == 0:  # a wrong directory reads as an empty vault: never a clean pass (#3356)
        sys.exit(f'structure.py: no wiki pages (*.md outside _meta/) under {os.path.abspath(args[0])!r}: wrong directory?')
    for x in e:
        print('ERROR', x)
    for x in w:
        print('WARN ', x)
    print(f'{n} pages, {len(e)} errors, {len(w)} warnings')
    sys.exit(1 if e else 0)
