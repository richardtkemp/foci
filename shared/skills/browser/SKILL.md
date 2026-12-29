---
name: browser
description: Drive a live browser via accessibility-tree snapshots — navigate, click, fill forms, select, press keys, screenshot. Use when a task needs interacting with a real web page (logins, JS-rendered content, multi-step flows), not a static read (that's web_fetch).
owner: foci
seeded: true
---

> **This `SKILL.md` is yours to customise** (seed-if-missing — override it, add your own sibling files). Changes to it survive a restart, but they live only on this install: to change the skill for every agent, edit it in the foci repo (`shared/skills/browser/`).

# Browser Tool Reference

Control a browser using accessibility tree snapshots and element refs.

Available on every backend: API-loop agents call the `browser` tool; delegated
backends (Claude Code, opencode, codex) call the `foci_browser` shell function,
e.g. `foci_browser navigate --url https://example.com`. Each session (main chat,
fork, branch, other chat) gets its own browser, stopped after 30 minutes idle. Each starts signed out
everywhere, but for the sites of your remembered logins (see Logins); `start` names those.

## Concept

The browser renders pages and captures an accessibility tree snapshot as YAML.
Each interactive element gets a ref like [ref=s1e5]. Use these refs to interact.

## Workflow

1. `navigate` to a URL → auto-returns snapshot
2. Read the snapshot to find element refs
3. Use `click`/`fill`/`select` with the ref to interact
4. Each action auto-returns a fresh snapshot

## Actions

| Action | Params | Notes |
|---|---|---|
| start | incognito | Explicitly start the browser. Its result says how it runs and where it is signed in. |
| snapshot | — | Capture current page accessibility tree |
| navigate | url | Go to URL. Auto-snapshot. |
| click | ref, element | Click element. Auto-snapshot. |
| fill | ref, element, value, submit | Fill single input. Auto-snapshot. |
| fill (multi) | fields [{ref,value},...], submit | Fill multiple fields. Single snapshot scoped to form context. |
| select | ref, element, values | Select option(s). Auto-snapshot. |
| press | key | Press keyboard key (Enter, Tab, Escape, etc.) |
| go_back | — | Browser back. Auto-snapshot. |
| go_forward | — | Browser forward. Auto-snapshot. |
| reload | — | Reload page. Auto-snapshot. |
| screenshot | fullPage, returnPath | Capture screenshot |
| pdf | — | Save page as PDF |
| evaluate | script | Run JavaScript in page context |
| wait | waitType: load or idle | Wait for page state |
| close | — | Close browser |
| find_login | site, name | Saved logins for a site or name (default: the open page). No passwords. |
| login | usernameRef, passwordRef, codeRef, item, submit | foci types a saved login. See below. |
| sign_up | username, passwordRef, confirmRef, usernameRef, length, symbols, newAccount, submit | foci makes, saves and types a password. |
| change_password | passwordRef, confirmRef, item, length, symbols, submit | A new password for a saved login. |
| undo_password | — | Take back the last sign_up or change_password. |
| address | item | The user's name, address, email and phone. |
| find_card | name | The user's saved cards. Names only. |
| fill_card | numberRef, expiryRef (or monthRef, yearRef), cvcRef, holderRef, deliverTo, item | foci types a saved card. See below. |

## Parameters

- **ref** — The `[ref=...]` value from the snapshot. This is the actual element locator.
- **element** — A human-readable description (e.g., "Login button"). For logging only.
- **value** — Text to fill into an input field.
- **fields** — Array of `{ref, value}` objects for filling multiple fields at once.
- **submit** — Boolean. Press Enter after filling.
- **key** — Key name to press (Enter, Tab, Escape, etc.).
- **script** — JavaScript to evaluate in the page context: one expression (`document.title`, `JSON.stringify(x)`, an IIFE) or a function expression (`() => …`). A function is called; promises are awaited. Wrap statements as `(() => { …; return x })()`.
- **waitType** — Either `load` (page load) or `idle` (network idle).
- **fullPage** — Boolean. Capture full scrollable page instead of viewport.
- **returnPath** — Boolean. Return file path instead of base64-encoded image.
- **incognito** — Boolean, for `start`. `true` opens the browser signed out everywhere, and keeps no site signed in after it. Default `false`; a later `start` in the session keeps the last choice. From the shell, pass JSON to turn it off (`foci_browser '{"action":"start","incognito":false}'`); the `--incognito` flag can only set it on.
- From the shell, pass `--returnPath` with `screenshot`, or the base64 image is printed into your output.

## Typing

`fill` presses the keys one by one, as a person does (over 2000 characters go in at once, like a paste). A page can hear of the finished text only when the field loses the
focus: if a button stays disabled after the last field, `press` Tab. A line break is put in as text and submits nothing.
Give date and time fields their value as `2027-03-04` and `13:45`.

A link that opens a new tab: you stay on the page you were on. To see the other, `navigate` to the link's address.

## Logins (the user's Bitwarden)

You never see a password: foci types it. Works when the user switched `[browser] logins` on.

- **A site that needs an account:** try `login` first. Make an account with `sign_up` only where no login is saved.
- **login:** give the refs of the fields on the page, e.g.
  `foci_browser login --usernameRef s1e5 --passwordRef s1e7 --submit`. The user is asked in the foci app, so the
  call returns at once and the outcome (with a snapshot) arrives as a later message. End your turn, and leave the
  page as it is. A login the user remembered, or that you signed up with, is typed at once.
- **"No device is registered", or the app is too old:** tell the user what the message says. Only the user can fix it.
- **Staying signed in:** a site whose login the user remembered, or that you signed up for, is still signed in in your next
  browser. Look at the page before you log in again.
- **Password or code on a later page:** call `login` again there with `passwordRef` or `codeRef`. The approval covers
  each once. For one box per digit, give the first box.
- **Several logins match:** ask the user which one, then pass its `item`.
- **sign_up:** `foci_browser sign_up --username <email> --usernameRef … --passwordRef … --confirmRef … --submit`.
  No approval, so **tell the user about the new account**. If the site refuses the password's form, call it again
  with `--length` or `--symbols '!-_'` (or `none`). If the sign-up fails, call `undo_password`. When a login for
  the site exists it is refused; pass `--newAccount` only when the user asked for another account.
- **The saved login is refused, or the site says the email has an account and none is saved:** stop and tell the user.
  Do not reset a password or make a second account on your own.
- **change_password** always asks the user. Use `login --passwordRef` for the form's current-password field first.
- **Emailed codes** are not in the vault: read the mailbox if you have access, else ask the user.
- `[hidden]` in an output is a value foci typed. `evaluate` is refused in a page foci filled (it works on the next
  page), and foci does not fill a page you ran `evaluate` in: `reload` it first.

## Paying with a saved card

You never see the card: foci types it. Same switch as logins.

- **First** put the order together completely: items, delivery, address. The user approves a picture of the page, so
  the page with the card fields must show the **total**. Then:
  `foci_browser fill_card --numberRef … --expiryRef … --cvcRef … --deliverTo "<name, address>"`.
  For two fields or lists for the date, give `--monthRef` and `--yearRef` instead of `--expiryRef`. `--holderRef` is the
  name on the card. Fields inside a payment form in a frame (Stripe, Shopify) work the same way.
- **deliverTo** is the delivery address on the shop's page, for the user to check. With no delivery, say that.
- The user is asked every time. The call returns at once and the outcome arrives as a later message: end your turn
  and leave the page as it is. After the approval change nothing in the order.
- **foci does not place the order.** After the fill, check the page, then click the shop's button yourself. If the
  bank asks for an approval, tell the user. Afterwards tell the user the total and the order number.
- **Several cards:** ask the user which one, then pass its `item`.
- **The shop refuses the card, or the fill failed:** stop and tell the user. Another try needs a new approval.
- Do not click a button that saves the card at the shop unless the user asked for that.

## Video and audio

Unless `[browser] executable_path` names Chrome or Chrome for Testing, the browser is an
open-source Chromium that cannot play H.264 or AAC. Most site video players then show their
own error ("Something went wrong"). That error does not mean the page has no video. The
`start` result and the snapshot of a page with a `<video>` or `<audio>` element say so when
the codecs are missing.
