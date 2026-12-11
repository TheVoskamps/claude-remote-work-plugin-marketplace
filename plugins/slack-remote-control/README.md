# slack-remote-control

Routes a repository, or a whole organization, to a Slack channel, so
work in that repository can post to the channel and receive the replies
people make in a thread there.

This version sets the connection up and proves it: its skill takes you
from nothing to a routed channel, and ends with a test message you
answer in Slack.

## Requirements

- **Node** at or above the `engines.node` floor in the plugin's
  `package.json`, a Node 26 release. The hub's locks use the built-in
  `node:sqlite`, and the plugin has no runtime dependencies to install.
- **`yq`**, mikefarah's, version 4 or later. `config.yml` and the
  tokens files are read through it, and the tokens files written
  through it.
- A Slack workspace where you may create and install an app.

Every script and the hub check Node and `yq` before doing anything else.
A failed check, like every other failure, is one line on stderr starting
`slack-remote-control:`.

## Your own Slack app, per workspace

Each person creates their own Slack app in each workspace they connect.
The app and its tokens are yours alone: nothing is shared with a
colleague who connects the same repository.

`slack-app-manifest.yaml` declares the app, named `Claude Code`. It asks
for the bot scopes to post messages, to read messages in the public and
private channels it is invited to, and to list channel names. It
subscribes to the message events of the channels it is invited to, and
turns on Socket Mode, so Slack delivers events over a connection your
machine opens and nothing needs to be reachable from the internet.

The app reads messages only in a channel it has been invited to. It can
list the name of every public channel in the workspace, and of the
private channels it has been invited to.

## Connect a repository

From a checkout of the repository to connect, run:

```text
/slack-remote-control:slack-connect
```

The skill asks for a short name for the Slack workspace and whether the
route is for this repository or its whole organization. It then walks
you through:

- creating the app from a link that carries the manifest;
- installing it to the workspace, and generating an app-level token
  with the scope `connections:write`;
- pasting the bot token and the app-level token into a form served on
  `127.0.0.1`, so neither token passes through the session;
- inviting the app to the channel;
- adding the workspace and the route to `config.yml`, which it shows
  you filled in and you save yourself;
- replying in Slack to the test message it posts in the channel.

When tokens are already stored for the workspace name and Slack still
accepts them, the skill reuses them and goes straight to the route.

The repository is read from the checkout's `origin` remote, which must
be `git@<host>:<owner>/<repo>`, `ssh://git@<host>/<owner>/<repo>` or
`https://<host>/<owner>/<repo>`, with or without a trailing `.git`.

## Configuration

The config directory is `$XDG_CONFIG_HOME/slack-remote-control/` when
`XDG_CONFIG_HOME` is set and non-empty, and
`~/.config/slack-remote-control/` otherwise.

### `config.yml`

You write `<config-dir>/config.yml` by hand. No script and no skill of
the plugin creates or changes it.

```yaml
schema-version: 1
thread-prefix: Sam
hub-idle-exit: 60
workspaces:
  acme:
    tokens: workspaces/acme.yml
routes:
  org:github.com/acme:
    workspace: acme
    channel: claude-sessions
  repo:github.com/acme/infra:
    workspace: acme
    channel: C0ZZZZZZZ
```

- `schema-version` is required, and is `1`.
- `workspaces` maps a workspace name to its tokens file. The name is a
  label you pick, of lowercase letters, digits and hyphens; Slack never
  sees it. `tokens` is a path relative to the config directory.
- `routes` maps a route key to a `workspace`, which names an entry under
  `workspaces`, and a `channel`.
- `hub-idle-exit` is optional.
- `thread-prefix` is optional, and nothing reads it in this version.
- A key the plugin does not know is ignored.
- A key that appears twice in one mapping is a failure naming the file
  and the key, since YAML would keep only the last one. A second
  `workspaces:` or `routes:` block is such a key: add each new entry
  under the block the file already has.

### Route keys

A route key is `repo:<host>/<owner>/<repo>` or `org:<host>/<owner>`.

A repository uses its own `repo:` entry when it has one, and its owner's
`org:` entry otherwise. The entry applies whole: a `repo:` entry takes
nothing from the `org:` entry it overrides. Host and owner match
ignoring ASCII case; the repository name must match exactly.

When neither entry exists, the failure names both keys that would
match.

### Channels

`channel` is a channel name or a channel ID. An ID, such as `C0ZZZZZZZ`,
is used as given. A name is looked up in the workspace's public and
private channels.

A name may carry one leading `#`, but quote it: an unquoted `#` starts a
YAML comment and leaves the channel empty. `general` and `'#general'`
name the same channel.

Quote a name YAML would read as anything other than text, such as
`2024_01`, `0123` or `true`. Unquoted, YAML turns it into a number or a
boolean, which names another channel, so the plugin refuses it with a
line saying to quote the value.

The hub keeps the ID it finds for a name for at most 10 minutes, and
forgets every name when it starts posting with a new bot token. When a
post to a kept ID fails because Slack says the channel is gone or
archived, the hub looks the name up again and posts once more to the ID
it then finds. Within those 10 minutes, a route by name can still post
to a channel that has since been renamed.

Invite the app to the channel before routing to it. The app posts only
in a channel it is a member of, so the test message to any other
channel fails with a line saying to invite the app.

### Tokens files

A tokens file holds the tokens of your app in one workspace:

```yaml
schema-version: 1
bot-token: xoxb-...
app-token: xapp-...
```

A workspace's tokens file is the one its `tokens` entry in `config.yml`
names. When `config.yml` is absent, or has no entry under `workspaces`
for the name, it is `<config-dir>/workspaces/<name>.yml`.

`slack-remote-control-tokens` writes that file, with mode 0600, and
with `--check` reads it. It reads `config.yml` to find the path, so a
`config.yml` that fails a check fails the script too. A tokens file
that group or others can read is refused, and so is one with a key
repeated in one mapping.

## Replace stored tokens

To replace the tokens stored for a workspace, after rotating them or
reinstalling the app, run:

```bash
slack-remote-control-tokens --workspace=<name>
```

The command is on `PATH` for the commands a Claude Code session runs
while the plugin is enabled, and in no other terminal. From one, run it
by its path, `bin/slack-remote-control-tokens` in the plugin's
directory. Claude Code keeps an installed plugin under its
configuration directory, `~/.claude` unless `CLAUDE_CONFIG_DIR` names
another:

```bash
~/.claude/plugins/cache/thevoskamps-remote-work/slack-remote-control/<version>/bin/slack-remote-control-tokens --workspace=<name>
```

It prints `form http://127.0.0.1:<port>/<path>`. Open that address,
paste both tokens and save. The script checks each token with Slack
before it stores anything; when Slack refuses one, the page says which
and stays open for another try. A successful save overwrites the
workspace's tokens file. The form closes after an hour without one.

A running hub needs no restart. It checks the tokens file once a second
and reads it when it changed, whether the form or an edit by hand
changed it. It posts with the new bot token from then on. For a new
app-level token it opens a Slack connection with that token before it
closes the one it has, and its programs stay connected throughout.

When the changed file fails a check, or Slack refuses the new app-level
token, the hub keeps the tokens and the connection it has, says why in
its log, and goes on trying a refused token.

To check the stored tokens without changing them, add `--check`.

## The hub

The hub is the one process that posts messages to Slack and receives
replies from it for a workspace. It holds the app's Socket Mode
connection, posts messages, and passes each human reply in a thread to
the programs that subscribed to that thread. Every other program of the
plugin posts and receives through it, so several sessions share one
connection. The exception is `slack-remote-control-tokens`, which
checks tokens with Slack directly.

A reply is human when a person wrote it, one that carries a file and a
`/me` message included. A bot's message is not passed on.

A request to Slack that gets no response within 30 seconds fails, with
an error naming the method and the timeout. A request Slack rate-limits
is made again after the wait Slack asks for, or 1 second when it names
none, and a channel lookup that is rate-limited continues from the page
it had reached.

One hub runs per workspace, per user, per machine. Nobody starts it by
hand: a program that finds no hub starts one, detached, and programs
that start one at the same moment end up on the same hub.

The state directory is `$XDG_STATE_HOME/slack-remote-control/` when
`XDG_STATE_HOME` is set and non-empty, and
`~/.local/state/slack-remote-control/` otherwise. Its `hub/`
subdirectory holds, per workspace:

- `<workspace>.sock`, the Unix socket the hub listens on. The whole
  path must be at most 103 bytes, the longest macOS binds; a state
  directory deep enough to exceed it is refused.
- `<workspace>.log`, the stderr of each hub a program started. A
  running hub whose request to Slack for a connection fails, or whose
  changed tokens file fails a check, says why there. When a hub exits
  with a failure while the program that started it waits for it, the
  program reports as its own the last line the log gained since it
  started that hub, when that is a failure line. During a replacement
  the line can be the older hub's. The log keeps the earlier ones.
- `<workspace>.sock.*.db`, the locks that keep two hubs off one socket.
  They are empty and stay in place between runs.

### Waiting for a hub

A program waits up to 5 seconds for a hub to answer, and up to 15 for a
hub it started to replace an older one. It keeps waiting past that for
as long as a running hub holds the claim on the workspace, since that
hub is still starting.

A hub that loses its Slack connection connects again, waiting 1 second
before the first retry and doubling up to 30 seconds. A connection that
stays silent counts as lost: Slack pings an open connection, and after
30 seconds without a ping the hub replaces it. That is what recovers a
connection that died unnoticed, as when the machine slept. An attempt
to connect that Slack leaves unanswered for 30 seconds fails the same
way.

A retry cannot help when Slack refuses the app-level token itself, as
it does a revoked one. While that leaves the hub without a connection,
a program waiting for a reply fails with Slack's error instead of
waiting for a reply that cannot arrive. The hub keeps running and keeps
trying, so it connects once the tokens are replaced. A failure that can
pass by itself, such as a network error, fails no program waiting for a
reply. It does fail a program that is replacing an older hub, once the
new hub has gone 15 seconds without opening its Slack connection.

### Replies while programs reconnect

When a hub exits or is replaced, its programs connect to the next hub
and subscribe to their threads again. For 30 seconds after a hub claims
the socket, it holds a reply in a thread with no subscriber, and hands
it to a program that subscribes within those 30 seconds. Once they are
up, a reply in a thread with no subscriber is dropped, a held one
included.

The exception is a thread a hub took over from the hub it replaced, one
that hub's programs had subscribed to or it was holding replies for. The
new hub holds replies in such a thread until a program subscribes, with
no 30-second limit.

### `hub-idle-exit`

`hub-idle-exit` in `config.yml` is a whole number of minutes. A hub
exits once that many minutes pass with no program connected to it. With
`0`, or without the key, a hub never exits for being idle.

The hub reads the value when it starts.

### A newer plugin version replaces a running hub

Each program tells the hub its plugin version. When that is higher than
the hub's own, the program starts a hub of the newer version, from the
newer plugin's files, to take over, so updating the plugin needs no
restart by hand.

While the old hub has a Slack connection, the new hub opens its own
before the old hub closes that one. The new hub takes over the old
hub's subscribed threads and the replies it was holding, so a reply
made during the change still reaches the program subscribed to its
thread.

It takes over the channel names the old hub had looked up only when
they were found with the bot token the old hub hands over. Each such
name is still kept for at most 10 minutes from when the old hub found
it.

It also takes over the tokens the old hub was connected with, and the
record of the replies the old hub had most recently passed on or held.
The tokens let it connect while the tokens file holds an app-level
token Slack refuses. The record keeps a reply Slack delivers a second
time from reaching a program twice.

A program of the same or an older version is served by the hub already
running.

## Development

Run the tests from the repository root with `pnpm test`, or from
anywhere with `plugins/slack-remote-control/test/run.sh`. They start
their own mock Slack and never call `slack.com`.

Two environment variables exist for the tests only:

- `SLACK_REMOTE_CONTROL_API_URL` replaces `https://slack.com/api/` as
  the address every Web API request goes to.
- `SLACK_REMOTE_CONTROL_TIME_SCALE` multiplies the plugin's long waits,
  such as the form's hour and the idle exit, so a test runs them in
  milliseconds.
