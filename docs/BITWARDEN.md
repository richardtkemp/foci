# Your Bitwarden vault

foci can hold your Bitwarden or Vaultwarden account, so that it can use your logins, cards and
identities for you. Agents cannot read the vault. This part gives agents no action of their own yet.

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
- `/bitwarden remove` asks in the app, then deletes your master password and the vault copy from the
  host. Your Bitwarden server still lists foci as a device until you remove it there.

You must run the set-up again when the server ends foci's login: after a change of the master password,
after "deauthorize sessions", or when the host was off for 30 days. An error then says so.

## Who can read what

A helper, `foci-bitwarden`, runs as its own system user (`bitwarden`). It alone runs `bw`, and it alone
has the vault key. Agents run as the foci user, and a process can read the memory and environment of
its own user's processes: so the gateway must not hold the key.

| What | Who can read it |
|---|---|
| Master password, vault copy (`/var/lib/foci-bitwarden`, 0700) | root and the `bitwarden` user |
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
