# Your Bitwarden vault

foci can hold your Bitwarden or Vaultwarden account, so that it can use your logins, cards and
identities for you. Agents cannot read the vault. An agent you allow can use the vault in foci's
browser: log in, sign up, look up your address, and pay with a saved card. It never sees a password or a card
number.

It works on Linux and on macOS. The protection is weaker on macOS: see [On macOS](#on-macos).

## Set it up

1. On Linux, install the `bw` tool on the host: `npm install -g @bitwarden/cli`, so that `/usr/bin/bw` exists.
   It must be the npm version. The standalone binary does not work here. On macOS, [install the helper](#install-the-helper).
2. Set the address of your server: `server_url` under `[bitwarden]`, in the app's Settings or with
   `/config set bitwarden.server_url https://vault.example.com`. No restart is needed.
3. Send `/bitwarden setup`. The dialogs open in the foci app, whatever chat you use. Enter your email
   address, your master password and, if your account asks for one, the code from your authenticator
   app. A wrong value gives a message and another try. The app shows your fingerprint prompt: the device you
   do this on is the first that can approve.

After that the vault opens by itself, also after a restart. Two-step login works with an
authenticator app only, not with email codes, Duo or security keys.

- `/bitwarden status` opens the vault and says whether that worked.
- `/bitwarden logins` lists the logins agents may use without asking you. `/bitwarden forget <id>` ends one,
  and with it the site's kept sign-in.
- `/bitwarden devices` lists the devices that can approve, `/bitwarden register` adds the one you use now, and
  `/bitwarden unregister <id>` removes one. See [Devices that approve](#devices-that-approve).
- `/bitwarden remove` asks in the app, then deletes your master password and the vault copy from the
  host. Your Bitwarden server still lists foci as a device until you remove it there.

You must run the set-up again when the server ends foci's login: after a change of the master password,
after "deauthorize sessions", or when the host was off for 30 days. An error then says so.

You do it on a device that can approve.

## Devices that approve

Your approval is a signature. The app makes it with a key in the secure hardware of the device, and the hardware
asks for your fingerprint each time. The part of foci that holds the vault checks the signature. So an agent that
pretends to be your app, or to be foci, gets nothing.

- **Which devices:** an Android phone with a fingerprint reader (or another strong biometric), and the macOS app on a Mac
  with Touch ID. Each works without the other. A device that cannot do it says so and cannot approve; a PIN or a
  password is not enough.
- **Add a device:** send `/bitwarden register` on it. The app asks for your master password and your fingerprint. The
  password stays on the device: the app only proves that it is the one foci has. After five wrong ones, wait an hour.
- **New fingerprint on the device:** that ends its key. Register it again; the new key takes the place of the old one.
- **Remove a device:** `/bitwarden unregister <id>`, on any device that can approve. Remembered logins it had signed then ask
  again, until you send `/bitwarden confirm` on another one.
- **All devices lost:** register a new one with the master password foci has. If you do not know that either, delete the files in
  `/var/lib/foci-bitwarden` (macOS: `/private/var/db/foci-bitwarden`) as root, and set up again.

**After the update that brought this:** your vault is still set up, but no device can approve yet. Update the app, then send
`/bitwarden register` on your phone, once. The app then shows the logins you had remembered; one more fingerprint keeps
them. An app that is too old gets no request: foci says that it must be updated.

## Logging in and signing up

Off by default. Switch it on with `logins = true` under `[browser]`, for every agent or for one
([CONFIG.md](CONFIG.md)); no restart is needed.

| The agent wants to | You are asked |
|---|---|
| Find a login, by site or by name | No. It sees names, usernames and sites only. |
| Log in with a saved login | Yes, in the foci app with your fingerprint, for each login. Tick the box to stop the question for this login, this site and this agent, and to keep the site signed in (on macOS only with [the protected gateway](#the-protected-gateway)). |
| Sign up on a site | No. It tells you afterwards. |
| Change the password of a saved login | Yes, every time. |
| Read your address | No. It is the starred identity in Bitwarden, without passport, licence and insurance numbers. With none or several starred, the agent asks you which. |
| Find a card | No. It sees the names of your cards only. |
| Fill in a card | Yes, every time. |

- **Site.** foci reads the site from the browser, not from the agent. It types a login only on a site that
  Bitwarden matches to that login. If the field is in a frame, the frame's site must match too.
- **One approval is one login:** the username, the password and the two-step code, once each, also when the
  site asks for them on separate pages, within half an hour.
- **Sign-up.** foci makes the password, saves the login, and only then types it. The login has a note that
  foci made it, for which agent, and when. The agent that made it can use it without asking, and change or delete it for an hour. If the site
  refuses the password's form, foci makes another for the same login. A failed sign-up moves only that login
  to the trash. A site you already have a login for is refused, unless the agent says that you asked for a
  second account.
- **What the agent sees.** Values that foci typed are replaced by `[hidden]` in everything the browser tool
  returns, and blanked in screenshots and PDFs, also on later pages. Every other foci tool, of every agent, hides
  the passwords, codes and cards that foci used since it started, as `[REDACTED]`: see
  [Where output is redacted](SECRETS.md#where-output-is-redacted). No script of the agent runs in a page
  that foci filled, and foci fills no page a script of the agent ran in, until it is loaded again.

### Staying signed in

Each browser starts empty and ends with nothing left, so an agent is signed out everywhere the next time, but for the
sites of its remembered logins: those you ticked, and those the agent signed up for itself. foci keeps what makes
the sign-in (the site's cookies and local storage) and puts it into the agent's next browser. Several browsers can use it
at the same time.

- It is for one agent and one site, sub-domains included. Another agent is not signed in. A form of two sites counts for
  both.
- It ends with `/bitwarden forget`, with the login (moved to the trash by foci), and with `/bitwarden remove`. A browser that
  is open then stays signed in until it closes. The site itself does not hear of it: to end the sign-in there, sign out.
- An agent that signs in with another login of the same site, not remembered, does not change what is kept.
- A site that holds its sign-in in another place (IndexedDB) asks again. So does one that has ended it.
- A browser started with `incognito` has none of this.

### Paying with a card

You approve each card in the foci app before foci types it. The dialog shows the shop's site (read from the
browser), the name of the card, the delivery address (as the agent gives it) and a picture of the page: check the
total there. Tap the picture to see it large. You can approve only once the picture is on the screen.

- One approval fills one card on one page, once. If the page changes to another before that, foci types nothing.
- foci does not place the order. The agent presses the shop's button after the card is filled, and your bank may
  still ask you.
- The picture shows the page before you approve. The agent could change the order between your approval and the
  button, so look at the shop's confirmation too.
- foci hides the card number, the expiry date and the code from the agent, as it does for passwords. The
  cardholder's name is not hidden.
- The app approves only if the picture is the one foci took. A picture swapped on the way is refused.

The browser takes commands only from foci, through a private connection: no port is open that another program could
use. But it runs as the foci user, like the agent, and a program of the same user can still:

- on Linux, read the key of the browser's virtual screen, and with it see the screen and type;
- ask the browser to open an address, or end it.

So on Linux an agent that attacks the browser from its shell could see what is on the screen, such as a card number while
it is filled in, and use the sites it is signed in to: the login or card in use and the agent's kept sites, not the rest
of the vault. What the sites store, their cookies included, is in no file: the browser keeps it in its memory. The memory of the browser is closed to it on Linux while `kernel.yama.ptrace_scope` is 1 or more, and on
macOS with Google Chrome, which is signed with the hardened runtime. The Chromium that foci downloads by itself is not.

## Who can read what

A helper, `foci-bitwarden`, runs as its own system user (`bitwarden`). It alone runs `bw`, and it alone
has the vault key. Agents run as the foci user, and a process can read the memory and environment of
its own user's processes: so the gateway must not hold the key.

This table is for Linux. For macOS, see [On macOS](#on-macos).

| What | Who can read it |
|---|---|
| Master password, vault copy (`/var/lib/foci-bitwarden`, 0700) | root and the `bitwarden` user |
| The list of logins agents may use without asking, the kept sign-ins of their sites, and the devices that can approve (same directory) | root and the `bitwarden` user |
| The key a device approves with | nobody: it does not leave the device's secure hardware |
| Vault key, running `bw` (its environment and memory) | root and the `bitwarden` user |
| The helper's socket (`/run/foci-bitwarden.sock`, 0660) | root and the `foci-secrets` group |

The gateway is in `foci-secrets` and drops that group from every process it starts, as for
`secrets.toml` ([SECRETS.md](SECRETS.md)). An agent's shell therefore cannot connect.

- The command line of `bw` holds no argument, because every user of a host can read command lines.
- What you type in the dialogs is encrypted by the app for the helper. The gateway passes it on and cannot read it.
- Each fetch and each write leaves one line in the foci log: agent, item, site, purpose. No value.
- Anyone who gets root on the host gets the whole vault.

## On macOS

The helper is the same, and so is its separation: it runs as a system user of its own, `_foci_bitwarden`. An agent cannot read the
master password, the vault copy or the vault key, and it gets no saved login and no card that you did not approve.

**Install [the protected gateway](#the-protected-gateway) with it.** On Linux an agent cannot talk to the helper: only a group may open its
socket, and foci takes that group away from the agents it starts. macOS has no such group for one program of a user. There foci and its
agents run as you. So the helper needs another way to tell foci from an agent, and that needs a foci that only root can change:

| | With the protected gateway | With the helper alone |
|---|---|---|
| Who the helper answers | the running foci-gw, and no other program | every program of yours |
| Can a login be remembered? | yes, as on Linux | no: foci asks each time, and the app shows no box to tick |

With the helper alone your signature is the only guard. An agent that attacks it from its shell can:

- take a login or a card at the moment you approve it, before foci does. It can also change foci itself, whose files are yours;
- take a login that an agent made in a sign-up, and the kept sign-in of its site, at any time;
- ask in the name of another agent, or with a wrong site or picture;
- list the names, usernames and sites of your logins, and read your name and address.

On every Mac an agent can show a Touch ID prompt or a password field with its own text. Approve only what you expect, in the foci window.

### Known limit: Chrome's settings

This was accepted on 30 December 2026; nothing in foci closes it.

Chrome on a Mac also takes settings from the preferences of your user, and an agent runs as your user. One of these settings adds a
certificate authority that Chrome then trusts, with no dialog. It holds for foci's own copy of Chrome too, because macOS keeps these
preferences for the user and not for the program. (Tested on 30 December 2026 with Chrome for Testing 159, which reads them with the
same code.)

**So a hostile agent that also finds a way to send the browser's traffic through itself can read a password while foci types it.** The
setting alone does not do that: the same preferences could not redirect the traffic in the test. The limit counts for every login and card
used in the browser, remembered or approved. The master password and the rest of the vault are not in the browser.

### Install everything at once

This installs the helper, the protected gateway and foci's copy of Chrome. It needs Google Chrome in `/Applications`. In the foci
checkout, in a terminal and not from an agent:

```bash
make install LOGINS=https://vault.example.com             # as you: the address of your Bitwarden server
```

It asks for an administrator once, for one root step, and restarts foci once. Then send `/bitwarden setup`, [as above](#set-it-up).
The root step runs files of the checkout, which agents can change: look at `git status` before it. If it fails, foci goes on as before;
run the same command again.

You can also install the two parts one at a time, in either order, as the next two sections say. The last one to come tells the helper to serve the protected
gateway alone and to remember logins. No file needs an edit.

### Install the helper

foci itself needs no administrator on a Mac, unless you want [the protected gateway](#the-protected-gateway). The helper does, once and for each update of it, because no agent may be able to
change what it runs. In the foci checkout:

```bash
make foci-bitwarden                                       # as you
sudo scripts/macos-bitwarden.sh install "$(id -un)"
```

Then set `server_url` and send `/bitwarden setup`, [as above](#set-it-up). Do it at once: until then, whoever asks first can set
it up. If that was not you, uninstall and begin again. (With the protected gateway only foci can ask.)

- The script makes the user and a LaunchDaemon, and downloads `node` and `bw` in versions whose hashes are in the checkout. It does not use
  Homebrew's, which an agent could change. You need neither `node` nor `bw` for it yourself.
- `make install` says when the installed helper is older than the checkout. Install it again then; the vault stays set up.
- The root step runs files of the checkout, which agents can change too. Look at `git status` before it.
- To remove it all, with the vault copy: `sudo scripts/macos-bitwarden.sh uninstall`.

| What | Where | Who can change or read it |
|---|---|---|
| The helper, `node` and `bw` | `/Library/foci-bitwarden` | only root can change it |
| Master password, vault copy, devices | `/private/var/db/foci-bitwarden` (0700) | root and `_foci_bitwarden` |
| Socket | `/Library/foci-bitwarden/run/helper.sock` | it answers your user only, not other users of the Mac |
| Log | `/private/var/log/foci-bitwarden.log` | every user can read it; it has no secrets |

### The protected gateway

An option for a Mac: root installs `foci-gw` too. Then no other program can change it or put code into it, foci's browser is a
copy of Google Chrome that only root can change, and `browser.logins` and `bitwarden.server_url` come from a file that only root can
change. What `foci.toml` says about these and about `browser.executable_path` is not used, for any agent; an agent's own
`browser.logins = false` still counts. It needs Google Chrome in `/Applications`.

```bash
make install                                              # as you: builds foci
sudo scripts/macos-gateway.sh install bitwarden.server_url=https://vault.example.com browser.logins=true
make install                                              # in a terminal, not from an agent: foci now runs that one
```

- Each later `make install` with a changed `foci-gw` asks for root once. If you refuse, the old one keeps running.
- To change a protected setting: `sudo /Library/foci/bin/macos-gateway.sh set KEY=VALUE`, then restart foci. The app and `/config set`
  refuse these keys and say so.
- If the file is missing or wrong, browser logins are off.
- When the Chrome in `/Applications` has updated itself, foci asks for root to renew its copy. It asks when you have written to foci in
  the last 10 minutes. If you refuse, it does not ask again until the next version. If the request ends without your answer (it expired,
  you closed it, foci or sudo restarted), it comes back when you next write after a break of 10 minutes, or after a restart of foci.
  There is never more than one open, and foci goes on with the old copy meanwhile.
  To renew it yourself: `sudo /Library/foci/bin/macos-gateway.sh chrome`. No restart is needed, and a running browser is not disturbed.
- Root checks Google's signature on its own copy, not on the Chrome in `/Applications`, and never takes an older version than it has. The
  copy never updates itself. It shares its disk space with your Chrome until that updates; then it takes about 0.8 to 1.5 GB.
- To go back: `sudo scripts/macos-gateway.sh uninstall`, then `make install` in a terminal. The helper stays, answers every program of
  yours again, and asks for each login. The logins you had remembered are kept but not given out; they count again if you install the gateway again.
- The root step installs what the checkout holds, which agents can change. Look at `git status` before it.

The install also makes a marker group that nobody is in and makes `foci-gw` set-group-id to it. `foci-gw` holds that group only long enough
to register with the helper at startup; the helper reads `foci-gw`'s pid, pid-version and start time from the kernel and keeps them in a file of its own,
and then `foci-gw` sheds the group for good, so no agent it starts can get or regain it (#3597). The helper then serves only that one
process, found again by its pid and pid-version on each request — so a reused pid or a handed-off socket does not pass — and it keeps serving
it across the helper's own restart, from the file, without a new registration. If the helper does not listen within 5 seconds of `foci-gw`'s
start, `foci-gw` starts without it and says so in the log: restart foci to have logins again.

If the helper is there, the install tells it to serve only that process and to remember logins, always both. The helper refuses to start
with one of the two. An update of either part keeps this.

One gap stays: between the end of one foci and the start of the next, an agent can start `foci-gw` by hand, and that one then registers. It
is the genuine program, but with the agent's own configuration. The real foci is then refused and says in its log that it could not
register: end the other `foci-gw`, then restart foci.

## Signed approvals

An agent runs as the same user as the gateway. It can read the token of your paired phone and act as it. So the helper believes
neither the gateway nor the app connection, only a signature:

1. The gateway asks the helper for an action: agent, site, item. The helper reads the item's name from the vault, writes a
   *statement* with a random number in it, and keeps a copy.
2. Your app shows what the statement says, and nothing else that came with it. It refuses a statement with a part it does not know.
3. You approve, the hardware checks your fingerprint and signs the statement together with the box you ticked.
4. The helper checks the signature against its copy. The statement is then used up.

| What the helper is asked for | What it demands |
|---|---|
| Status, a search, the list of remembered logins, your address | nothing; none gives a password, a code, a card or the number of a document |
| Password and code of a login | an approval for this agent, login and site: each once, within 30 minutes. Or a remembered login: its signature is checked at every use. Or that the agent made the login |
| A card | an approval, once |
| Save a new login | nothing |
| Change a password | an approval, for one change. The old password stays in the helper, for the undo. Or that the agent made the login in the last hour |
| Delete a login | that the agent made it in the last hour |
| Keep or give back a site's sign-in | a remembered login |
| Forget a remembered login | nothing |
| Set up for the first time | nothing |
| Set up again, remove, remove a device, keep old remembered logins | an approval |
| Register a device | the master password ([SPAKE2](https://www.rfc-editor.org/rfc/rfc9382): nothing on the way can be used to guess it) |

What this does not cover:

- **The very first set-up.** Before it, the app cannot tell the helper from an agent that sits in between at that moment. Do it
  before you give agents work. A device that is registered already warns you about an unknown helper.
- **Site and agent** are what the gateway says. The page's address comes from the browser, not from the agent. On macOS without
  [the protected gateway](#the-protected-gateway) an agent can speak as the gateway.
- **A Touch ID prompt or a password field you did not expect.** On a Mac, a program of your user can show one with its own text. Approve
  only what you see in the foci window, and only when you expect it.

## Behaviour

- Every use first brings the vault copy up to date, so an edit in your Bitwarden app counts at the next
  use. If the server does not answer, the use fails with that reason. foci does not use an old copy.
- "No such item" is said only after the vault was read. A server or unlock failure is reported as such.
- One request takes 2 to 5 seconds. Requests run one at a time.
- The helper uses the login once a day, so that the server does not end it for lack of use.

A server with a private certificate authority: set `NODE_EXTRA_CA_CERTS` in a drop-in of
`foci-bitwarden.service`; on macOS, in the environment of `/Library/LaunchDaemons/com.github.richardtkemp.foci-bitwarden.plist`
(an install writes that file anew).
Helper messages: `journalctl -u foci-bitwarden`; on macOS `/private/var/log/foci-bitwarden.log`.
