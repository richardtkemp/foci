# Your Bitwarden vault

foci can hold your Bitwarden or Vaultwarden account, so that it can use your logins, cards and
identities for you. Agents cannot read the vault. An agent you allow can use the vault in foci's
browser: log in, sign up, look up your address, and pay with a saved card. It never sees a password or a card
number.

Linux only. On macOS `/bitwarden` says that it is not available.

## Set it up

1. Install the `bw` tool on the host: `npm install -g @bitwarden/cli`, so that `/usr/bin/bw` exists.
   It must be the npm version. The standalone binary does not work here.
2. Set the address of your server: `server_url` under `[bitwarden]`, in the app's Settings or with
   `/config set bitwarden.server_url https://vault.example.com`. No restart is needed.
3. Send `/bitwarden setup`. The dialogs open in the foci app, whatever chat you use. Enter your email
   address, your master password and, if your account asks for one, the code from your authenticator
   app. A wrong value gives a message and another try.

After that the vault opens by itself, also after a restart. Two-step login works with an
authenticator app only, not with email codes, Duo or security keys.

- `/bitwarden status` opens the vault and says whether that worked.
- `/bitwarden logins` lists the logins agents may use without asking you. `/bitwarden forget <id>` ends one,
  and with it the site's kept sign-in.
- `/bitwarden remove` asks in the app, then deletes your master password and the vault copy from the
  host. Your Bitwarden server still lists foci as a device until you remove it there.

You must run the set-up again when the server ends foci's login: after a change of the master password,
after "deauthorize sessions", or when the host was off for 30 days. An error then says so.

## Logging in and signing up

Off by default. Switch it on with `logins = true` under `[browser]`, for every agent or for one
([CONFIG.md](CONFIG.md)); no restart is needed.

| The agent wants to | You are asked |
|---|---|
| Find a login, by site or by name | No. It sees names, usernames and sites only. |
| Log in with a saved login | Yes, in the foci app, for each login. Tick the box to stop the question for this login, this site and this agent, and to keep the site signed in. |
| Sign up on a site | No. It tells you afterwards. |
| Change the password of a saved login | Yes, every time. |
| Read your address | No. It is the starred identity in Bitwarden, without passport, licence and insurance numbers. With none or several starred, the agent asks you which. |
| Find a card | No. It sees the names of your cards only. |
| Fill in a card | Yes, every time. |

- **Site.** foci reads the site from the browser, not from the agent. It types a login only on a site that
  Bitwarden matches to that login. If the field is in a frame, the frame's site must match too.
- **One approval is one login:** the username, the password and the two-step code, once each, also when the
  site asks for them on separate pages.
- **Sign-up.** foci makes the password, saves the login, and only then types it. The login has a note that
  foci made it, for which agent, and when. The agent that made it can use it without asking. If the site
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
- The app must be new enough to show the picture. With only older ones, the agent gets an error and nothing is typed.

The browser takes commands only from foci, through a private connection: no port is open that another program could
use. But it runs as the foci user, like the agent, and a program of the same user can still:

- read the files of the browser's temporary profile, which hold the cookies of the sites it is signed in to;
- on Linux, read the key of the browser's virtual screen, and with it see the screen and type;
- ask the browser to open an address, or end it.

So an agent that attacks the browser from its shell could see what is on the screen, such as a card number while it is
filled in, and take over the sites it is signed in to: the login or card in use and the agent's kept sites, not the rest
of the vault. The memory of the browser is closed to it on Linux while `kernel.yama.ptrace_scope` is 1 or more, and on
macOS with Google Chrome, which is signed with the hardened runtime. The Chromium that foci downloads by itself is not.

## Who can read what

A helper, `foci-bitwarden`, runs as its own system user (`bitwarden`). It alone runs `bw`, and it alone
has the vault key. Agents run as the foci user, and a process can read the memory and environment of
its own user's processes: so the gateway must not hold the key.

| What | Who can read it |
|---|---|
| Master password, vault copy (`/var/lib/foci-bitwarden`, 0700) | root and the `bitwarden` user |
| The list of logins agents may use without asking, and the kept sign-ins of their sites (same directory) | root and the `bitwarden` user |
| Vault key, running `bw` (its environment and memory) | root and the `bitwarden` user |
| The helper's socket (`/run/foci-bitwarden.sock`, 0660) | root and the `foci-secrets` group |

The gateway is in `foci-secrets` and drops that group from every process it starts, as for
`secrets.toml` ([SECRETS.md](SECRETS.md)). An agent's shell therefore cannot connect.

- The command line of `bw` holds no argument, because every user of a host can read command lines.
- What you type in the dialogs goes from the app to the gateway to the helper. It is never in a chat,
  a log or an agent's context.
- Each fetch and each write leaves one line in the foci log: agent, item, site, purpose. No value.
- Anyone who gets root on the host gets the whole vault.

## Behaviour

- Every use first brings the vault copy up to date, so an edit in your Bitwarden app counts at the next
  use. If the server does not answer, the use fails with that reason. foci does not use an old copy.
- "No such item" is said only after the vault was read. A server or unlock failure is reported as such.
- One request takes 2 to 5 seconds. Requests run one at a time.
- The helper uses the login once a day, so that the server does not end it for lack of use.

A server with a private certificate authority: set `NODE_EXTRA_CA_CERTS` in a drop-in of
`foci-bitwarden.service`.
Helper messages: `journalctl -u foci-bitwarden`.
