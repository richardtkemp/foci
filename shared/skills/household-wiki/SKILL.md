---
name: household-wiki
description: "The install's wiki (a memory source of kind wiki, usually <foci home>/wiki): shared semantic memory, facts true now, for the agents on this install. Use to look up a durable fact, to correct or add one (a wrong fact is fixed at once), or to lint the vault (lint.py: footnote sources and structure)."
owner: foci
seeded: true
---

> **This `SKILL.md` is yours to customise** (seed-if-missing — override it, add your own sibling files). Changes to it survive a restart, but they live only on this install: to change the skill for every agent, edit it in the foci repo (`shared/skills/household-wiki/`). `lint.py` and `structure.py` are golden: a restart overwrites them.

# Wiki

The wiki is this install's **semantic memory**: one page per entity or topic, edited in place so it holds what is true now. Episodic memory stays in each agent's `memory/YYYY-MM-DD.md`; procedures stay in skills; rules of behaviour stay in character files.

**Install facts first.** If `local.md` exists beside this file, read it before anything else. It holds what is particular to this install: who shares the wiki, the scheduled passes that maintain it, and any local tools. foci does not ship it, so a restart never touches it.

**Where it is.** Your environment block's "Memory & Search" section lists the wiki as an indexed source with its path. By default it is `<foci home>/wiki`, beside `<foci home>/shared/` and the agents' workspaces. Below, `<vault>` is that path.

**The format is defined in `<vault>/_meta/FORMAT.md`. Read it before you edit a page.** This skill does not restate it, so the two cannot drift.

## Look something up

- Start at `<vault>/index.md` (every page, one line each), or `grep -ril <word> <vault> --include='*.md'`.
- A large topic is a category: a folder with an overview page of the same name and subpages.
- Each `##` section stands alone. Facts that can change carry "(as of DATE)": treat an old date as a hypothesis and recheck before you act on it.
- Footnotes (`[^n]`, defined at the end of the section) name the source: `agent:path § heading`, relative to that agent's workspace (the directory of that name beside the vault).

## A wiki fact turned out wrong: fix it now

Correct a wrong wiki fact immediately. The moment you hold the contradicting evidence (a command's output, a newer file, the user's word) is the moment to edit, while the evidence is in hand. Do it before you go on with your task; it takes one edit and one commit.

- Change the fact in place; the old value goes to `## History` only if a reader may still meet it in old logs.
- Footnote the evidence: "<Agent> observation, <date> (`<command>`)", "<User>'s ruling to <agent>, <date>", or the file and heading.
- Commit message: `fix: <page>: <old> -> <new>`. The git log is the record; no memory note is needed.
- Grep the wiki for the same subject before you finish: a newer fact can sit beside the old one, or on another page after a split. Fix every copy; keep one, link the rest.
- Not sure it is wrong (stale-looking, cannot check now)? Do not guess: add `(unverified as of <date>: <why>)` after the fact.

## Correct or add a fact

1. Find the page (index, grep, `aliases:`). Read it.
2. Edit in place; the newer source wins. Set `updated:` to the source's date. Footnote the source, and copy the file name and heading exactly. A ruling given in chat is cited as "<User>'s ruling to <agent>, DATE".
3. Write no ephemeral information. Test each line: will a reader still find this useful later? A present status that is true only at the time of writing fails ("not deployed yet", a ticket's status, a waiting state, "the backup is failing"): record the durable anchor instead (the commit hash, the ruling, the date). A dated record that stays useful passes (a list of failure dates and causes): write it dated, never as a present status. FORMAT.md "What stays out" has the full rule.
4. Make a new page only when none fits, and add it to `index.md`.
5. Run the lint (below), then commit: `git -C <vault> add -- '*.md' && git -C <vault> commit -m "..."`.

## Lint

```
python3 -I <this skill's dir>/lint.py [vault] [--root NAME=DIR ...]   # vault default: <foci home>/wiki
python3 -I <this skill's dir>/lint.py --selftest
```

It exits 1 on any ERROR, and 2 when the vault is not a directory or holds no pages. A clean run ends with `OK: N pages scanned in <vault path>`: check N and the path to confirm it linted the right directory.

Component 1, **footnote sources**. An `agent:` prefix resolves to the directory of that name beside the vault; `--root NAME=DIR` adds or overrides one.
- ERROR: a footnote cites a file that does not exist.
- WARN: the cited heading is not in the file. The hint names the sibling file that holds it (usually a date off by one).
- NOREF: a footnote with no `agent:path` and no chat ruling or dated observation.

A footnote with no file is valid when it cites a chat ruling ("<Name>'s ruling to <agent>, 2026-12-02") or a dated live check ("<Agent> observation, 2026-12-02 (`findmnt …`)").

Component 2, **structure** (`structure.py`): body over ~8k and `##` section over ~1.5k (WARN); footnote marker and definition pairing per section; duplicate footnote numbers; frontmatter (valid YAML, `title`, `updated`, no `sources:`); broken `[[links]]`; duplicate file names (ERROR). Without PyYAML it reads the frontmatter with a small fallback that cannot report YAML syntax errors.
