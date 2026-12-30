# slack-remote-control

Routes a repository, or all of an organization's repositories, to a
Slack channel, and holds a Claude Code session's conversation in a
thread of that channel: what Claude ends a turn with, for the turns
that ask something or answer a reply from the thread unless the session
is set to post every turn; the replies people make; and the tool-use
permission prompts. A command can also post to the channel from a
checkout and wait for a reply.

## Requirements

- macOS on Apple silicon, or Linux on x86-64 or arm64. The plugin ships
  its binary prebuilt for these, so it needs no language runtime.
- A Slack workspace where you may create and install an app.
- Claude Code 2.1.287 or later. The approval of a channel is a dialog
  that an MCP server asks Claude Code to show, and an older version
  cannot show it.

## Install

With the `thevoskamps-remote-work` marketplace added, run in a Claude
Code session:

```text
/plugin install slack-remote-control@thevoskamps-remote-work
```

## Connect a repository

In a session started in the repository's checkout, run:

```text
/slack-remote-control:slack-connect
```

It takes you through naming and creating your Slack app, storing its
tokens, writing the route, inviting the app to the channel, and
approving the channel in a dialog, and ends by posting a test message
there. When you answer no in the dialog, it stops before the test
message. Only you can start it; Claude never runs it on its own.

You type the tokens into a form the plugin serves on `127.0.0.1`, never
into the conversation, so they do not pass through the model. They are
stored in `tokens` in `$XDG_STATE_HOME/slack-remote-control/`
(`~/.local/state/slack-remote-control/` when that variable is unset),
readable by you alone.

### One Slack app per machine

Each machine needs a Slack app of its own in a workspace, with tokens
of its own. A machine is anything that runs its own hub, so a virtual
machine's guest is one, apart from its host.

Slack sends each event to only one of an app's open connections. When
two machines use one app's tokens, a reply can go to the machine that
is not waiting for it, and it is lost there without an error on either
machine. So never copy the `tokens` file to another machine, and never
give a second machine the tokens of an app that is already in use.

The app's name tells the machines apart in Slack. The skill suggests
`Claude Code (<host>)`, with the machine's short host name, and Slack
allows at most 35 characters.

### An app created by an earlier version

An app created before version 0.3.0 cannot read a channel's name and
visibility, so no channel can be approved with it: the approval fails
naming the scopes `channels:read` and `groups:read`. One created before
version 0.2.0 cannot read replies either. Add what the app lacks and
install it again:

1. Open the app at <https://api.slack.com/apps> and choose
   **App Manifest**.
2. Add the bot scopes `channels:read` and `groups:read` to the list at
   `oauth_config.scopes.bot`. For an app created before version 0.2.0,
   also add the bot scopes `channels:history` and `groups:history`
   there, and the bot events `message.channels` and `message.groups` to
   a list at `settings.event_subscriptions.bot_events`, a key that
   manifest does not have. Save the manifest.
3. Choose **Install App**, then **Reinstall to Workspace**, then
   **Allow**. Slack grants new scopes only when the app is installed
   again.

An app created before version 0.4.0 has interactivity off, so the Allow
and Deny buttons under a permission prompt do nothing. For the buttons
to work, the app's owner turns interactivity on in the app's settings:
under **App Manifest**, add this to `settings` and save the manifest.

```yaml
interactivity:
  is_enabled: true
```

Until then, a prompt is answered with a `yes <id>` or `no <id>` reply.

## Configuration

`config.yml` lives in `$XDG_CONFIG_HOME/slack-remote-control/`, or
`~/.config/slack-remote-control/` when that variable is unset. You
write its routes by hand. An approval writes the approval keys into a
route, and nothing else writes the file.

```yaml
idle-timeout: 5m
older-clients: 2
thread-prefix: laptop
relay: turns
decision-patterns:
  - '^Your call:'
routes:
  repo:github.com/thevoskamps/claude-remote-work-plugin-marketplace:
    workspace: T0XXXXXXX  # thevoskamps
    channel: C0XXXXXXX    # remote-work
    relay: decisions
    channel-approved-id: C0XXXXXXX
    channel-name: remote-work
    channel-visibility: private
    channel-approved: 2026-12-18T09:30:00Z
  org:github.com/fablegate:
    workspace: T0YYYYYYY  # fablegate
    channel: C0YYYYYYY
```

A key the plugin does not know is an error that names the key, so a
misspelled one never goes unnoticed. So is a value a key cannot take.
Either makes the whole file unusable, for every route, until it is
corrected.

`thread-prefix`, `relay` and `decision-patterns` shape the thread of a
session that runs in Slack.

### Routes

Each entry under `routes` sends a repository's posts to one channel.

- The key is `repo:<host>/<owner>/<repo>` for one repository, or
  `org:<host>/<owner>` for every repository of an owner. Case does not
  count.
- A `repo:` route applies over the `org:` route of its owner.
- `workspace` is the Slack team ID, which the token form's command
  prints when it stores your tokens.
- `channel` is the channel ID, which Slack shows at the bottom of the
  channel's details, under **About**. It stays an ID: a channel's name
  can pass to another channel, and its ID cannot.

Slack's IDs say nothing to a reader, so put the workspace's and the
channel's name in a YAML comment.

You write `workspace` and `channel`, each on a line of its own, and
`relay` when the route's sessions need a relay level of their own. The
other keys of a route are the record of an approval, and only an
approval writes them:

- `channel-approved-id` is the ID of the channel you said yes to.
- `channel-name` is the channel's name at that moment.
- `channel-visibility` is its visibility at that moment: `private` or
  `public`, followed after a space by `external-shared` when the
  channel is shared with another organization, and then by `org-shared`
  when it is shared within the organization, as in
  `private external-shared org-shared`.
- `channel-approved` is the time of the approval in UTC, by Slack's
  clock and not the machine's.

An approval keeps every other key and every comment in the file. A
route that lacks one of these keys, or whose `channel-approved-id` is
not its `channel`, is not approved, so editing `channel` asks for a new
approval. The second route above is not approved yet.

### Idle timeout

Every post and every wait for replies goes through a hub, a background
process that the first command or session to need one starts.
`idle-timeout` is how long the hub stays up with no request open, as a
Go duration such as `90s`, `5m` or `1h`. Unset, it is `5m`. With `0`
the hub exits as soon as its last request closes.

A wait for replies is an open request for as long as it lasts, so the
hub stays up while a command waits, and for as long as a session runs
in Slack.

The end of a session's wait keeps the hub up a little longer, with any
`idle-timeout`, `0` included, unless the session waits again sooner:

- for up to 10 seconds after the session's connection to the hub
  closed, which is how long the hub gives a session to come back, and
  then until it has posted in the thread that the contact is lost, or
  failed to, which takes longer when Slack limits the rate;
- for up to 2 minutes after the hub itself ended the wait, in which it
  keeps the button clicks made in the thread for the session's next
  wait.

The hub reads the value when it starts, so an edit takes effect at the
next hub and not in one that is running.

### Older plugin versions

One hub serves every session on the machine, and each session keeps the
plugin version it started with. After an update of the plugin, the hub
and some of its sessions therefore differ in version.

`older-clients` says how far below its own version the hub still serves
a session or a command: a whole number of minor versions, or
`same-major` for every lower version with the hub's major version.
Unset, it is `2`. A lower patch version of the hub's own minor version
is always served, and another major version never is.

The hub refuses a session outside that bound and keeps running. The
session shows the refusal once in its terminal, the hub posts it once
in the session's thread, and the session sends nothing more to the hub:

```text
This session runs slack-remote-control 0.4.0, and the hub runs 0.7.0. Remote work over Slack is suspended for this session until it runs slack-remote-control 0.5.0 or later.
```

A session or command of a higher version than the hub's makes the hub
give way. The hub finishes what it has open and exits, and the newer
one starts a hub of its own version. The sessions of older versions
then wait for replies at the new hub, which serves those within its
bound.

A hub that gives way writes the higher version to the file
`min-hub-version` in `$XDG_STATE_HOME/slack-remote-control/`. A hub of
a lower version than the file names exits as soon as it starts, so the
hub never goes back to an older version by itself. Nothing deletes the
file. To run an older plugin version, delete `min-hub-version` by hand.

## Channel approval

Who can read and write in a channel is the only access control the
plugin has. So nothing is posted to a channel, and nothing is delivered
from one, until you have approved it, and both stop as soon as the
channel is no longer what you approved.

### Approving a channel

You approve by answering yes in a dialog at the terminal of a Claude
Code session. The dialog names the channel, its visibility and the
route. Claude can open the dialog and cannot answer it. Nothing in
Slack can answer it either, because whoever gained access through a
change could then approve themselves.

A yes records the channel's ID, its name and visibility as the dialog
showed them, and the time, in the route. A no records nothing.

A route written before version 0.3.0 has no approval, so each such
route needs one before it works again.

To open the dialog, also again after a no, ask Claude in a session
started in the repository's checkout, such as "open the Slack approval
dialog". Claude then calls the plugin's tool `approve_channel`. For
another repository, name it as `<host>/<owner>/<repo>`. When the
channel is already approved and unchanged, the tool says so and asks
nothing.

An approval takes effect at the next post or wait, without a restart of
the hub.

### When a channel changes

Before every post and before every reply it delivers, the hub asks
Slack for the channel's name and visibility and compares them with the
record. Any difference stops the channel both ways, for threads old and
new: a rename, a change from private to public or from public to
private, and the start or end of sharing with another organization or
within the organization. A change to private counts too, since a
private channel can have members you never approved. The channel also
stops while Slack does not answer the question.

It stays stopped until a person answers yes at the terminal. The dialog
then says what changed and what did not, and a yes records the channel
as it is now.

A command that meets a changed channel fails with one line naming the
approved and the current name or visibility. In each thread where a
command or a session was waiting for replies, the hub posts one notice:

```text
Paused: this channel was renamed from `remote-work` to `rw-old`. Waiting for a yes or no at the session's terminal.
```

The notice means that the session no longer reads the thread and posts
nothing more to it, until the person at its terminal approves the
channel as it now is. A reply in Slack does not resume it. A session
that runs in Slack opens the dialog at its terminal by itself, once.
For a command, and after a no, that person asks Claude to open it. The
notice holds nothing from the session.

Replies written before an approval are never delivered. That covers
what people wrote while the channel was stopped: they write it again
after the approval.

The hub never moves to another channel because it took the approved
name: the ID decides which channel a route means.

### What the check does not see

- New members. The check reads a channel's name and visibility, never
  who is in it. In a public channel, anyone who can join can write.
- A change that was undone while no session was listening. The check
  compares the record with the channel as it is now, so a channel that
  is back to its approved name and visibility passes, and replies
  written during the change are delivered when a session resumes. A
  session that had stopped for the change before it exited is the
  exception: it drops them when it resumes.
- A change in the moment between the check and Slack taking a post.
  Slack has no call that does both.

## A session in Slack

A session that opts in gets a thread of its own in its repository's
channel. The thread carries the session's conversation, so a person
away from the terminal reads what Claude said, answers it, and allows
or denies tool use there.

### Starting a session

```bash
SLACK_REMOTE_CONTROL=1 claude --dangerously-load-development-channels plugin:slack-remote-control@thevoskamps-remote-work
```

- A session opts in through `SLACK_REMOTE_CONTROL=1` in the environment
  `claude` starts with. Unset, or with any other value, the plugin does
  nothing in that session but open the approval dialog when asked.
- A session needs
  `--dangerously-load-development-channels plugin:slack-remote-control@thevoskamps-remote-work`
  for Claude Code to take input from the plugin. Instead of typing it,
  use the `cr` wrapper from cc-tools in
  TheVoskamps/claude-plugins-marketplace.
- The repository is the one the `origin` remote of the session's
  starting directory names, and it needs a route.

Folder trust, MCP server consent and the development-channels warning
stay in the terminal: Claude Code asks them there when the session
starts, and nothing in Slack answers them.

When the session cannot reach Slack, such as for a missing route or an
error in `config.yml`, the terminal shows one line that starts with
`slack-remote-control:` and names the cause. The line is not repeated
while the cause stays the same, and the session tries again at its next
turn.

### What appears in the thread

The thread starts at the session's first turn. Its first message is the
thread's name in bold, and under it the name of the session's directory
and of the machine. The name is the session's title, or the name of its
directory while it has no title, and follows a later change of the
title.

`thread-prefix`, a text at the top level of `config.yml`, is put before
every thread's name with a colon, as in `laptop: fix the login test`.
It tells one machine's threads from another's in a shared channel.

The thread then holds:

- What Claude ends a turn with, for each turn the relay level posts, in
  Slack's formatting. A long text arrives as several messages. One that
  ends with
  `Still working: 2 in the background.` comes from a turn that left
  work running.
- The replies people make.
- The permission prompts.
- Lines about the session itself: its relay level, a held reply, a
  pause for a changed channel, and its end or resume.

### Which turns are posted

The relay level decides which turns reach the thread. It is `decisions`
when nothing sets one.

- `turns` posts what Claude ends every turn with.
- `decisions` posts a turn only when any of these holds:
  - the turn ends on a question;
  - an answer to a reply from the thread is owed;
  - one of the turn's lines matches a pattern in `decision-patterns`.

Permission prompts and the lines about the session itself are posted
under both.

Set the level in `config.yml` with `relay` at the top level, where
`relay: turns` posts every turn, and for one route with `relay` in that
route, which applies over the top-level one. Set it for one session with
`/slack-remote-control:slack-relay decisions`, or by asking Claude for
it, at the terminal or in the thread. The session's level applies over
both, the thread shows it as `Relay: decisions.`, and a resumed session
keeps it.

#### A turn that ends on a question

A turn ends on a question when its last line that is not blank ends
with a question mark. Spaces, quotation marks, closing brackets and
Markdown's `*`, `_`, `~` and backticks after the question mark do not
count, so `**Merge it?**` ends on a question.

Only the end of the turn counts: a session that waits on a person ends
with what it asks, and a question mark earlier in the text is often no
question to the person.

#### The answer to a reply

Each reply from the thread that is handed to Claude Code owes one
answer, and a turn that ends with no background work running pays one.
While an answer is owed, every turn is posted, the one that pays the
last included.

- A turn that leaves background work running pays nothing. Claude can
  start background work to answer, and that turn then says only that it
  is working on it, while a later turn has the answer.
- Each reply owes an answer of its own, since two replies that were
  held can take two turns.
- Who or what started a turn makes no difference, and neither does
  whether the turn could be posted: posting a turn too many costs less
  than telling them apart. So background work that never ends, such as
  a server, keeps every turn posted after a reply.
- A resumed session starts with no answer owed.

#### The patterns

`decision-patterns`, at the top level of `config.yml`, is for turns
that wait on a person and do not end on a question mark. It is a list
of regular expressions in Go's RE2 syntax, which has no lookaround, and
a turn is posted when any pattern matches any one line of its text. The
list is empty unless `config.yml` sets it.

Version 0.129.0 and earlier of the sdlc plugin can end a decision on a
line without a question mark, under a header such as `Decision 3` or
`## Decision 3`. They need this pattern in `decision-patterns` for
their decisions to be posted at the level `decisions`:

```yaml
decision-patterns:
  - '^(## )?Decision [0-9]+$'
```

Version 0.130.0 and later of sdlc end a turn that asks something on a
question mark, and need no pattern.

### Answering in the thread

Any human in the channel can answer, and can approve tool use. There is
no list of allowed users: the channel's membership is the access
control.

A reply in the thread reaches the session as input, and Claude answers
it in a turn of its own.

A reply made while Claude is working is held until the turn ends: the
thread shows `Held until the current turn ends.`, and the held replies
are delivered in the order they were made, after the turn's own text
when that turn is posted. Only an idle session starts a turn for a
reply, and that turn is how the plugin knows Claude Code took the
reply, so one handed over during a turn would go unconfirmed.

This warning means that Claude Code started no turn within 10 seconds
of a reply, which happens in a session started without the flag:

```text
Reply not delivered: this session is not accepting Slack input. Launch it with --dangerously-load-development-channels plugin:slack-remote-control@thevoskamps-remote-work, or use the cr wrapper from cc-tools in TheVoskamps/claude-plugins-marketplace.
```

Each such reply gets the warning, and is not handed over again.

### Permission prompts

When Claude Code asks permission for a tool use, the thread gets a
message naming the tool, with a description, a preview of the tool's
input, and an Allow and a Deny button. Answer it with a button, or with
a reply of `yes <id>` or `no <id>`, where `<id>` is the five letters
the message gives. `y` and `n` work too, in either case.

The message then reads `Allowed by` or `Denied by`, the person and the
tool, and loses its buttons. A prompt stays answerable at the terminal.
One answered there reads `Answered at the terminal:` and the tool once
a turn has ended with no work left running.

A reply of that form whose id belongs to no open prompt is ordinary
input.

### When the channel changes

A change of the channel's name or visibility stops the session's thread
both ways: the session posts nothing and reads nothing until a person
answers yes at the terminal. The session opens the approval dialog
there by itself, once. After a no, or a dismissed dialog, the terminal
shows:

```text
slack-remote-control: Slack stays stopped for this session. To change that, ask Claude to open the approval dialog.
```

Turns and replies from the pause are dropped, and so are button clicks
and permission prompts. None is kept for later. A permission prompt
from the pause is answered at the terminal.

After a yes the thread shows
`Channel approved again. Turns and replies from the pause were dropped.`
and the session goes on in it. A yes given in another session ends the
pause at this session's next turn.

A session that starts on a route whose channel is not approved gets the
dialog at its first turn, and its thread after a yes.

A route edited to name another channel applies from the next session
on. A running session stays in its thread.

### Session end and resume

| The thread shows | It means |
| --- | --- |
| `Session ended.` | The session exited, or its Claude Code went on with another session, which gets a thread of its own. |
| `Contact with this session lost.` | The session's process stopped without exiting cleanly, and was not back within 10 seconds. |
| `Session resumed.` | The session was resumed after it had exited. |
| `Contact with this session reestablished.` | The session was resumed after its process had stopped without exiting cleanly. |

Nothing is posted when the machine is turned off or goes to sleep, when
Slack makes the hub connect again, when the hub restarts, when the
plugin is updated, or while Slack's rate limit holds a post back. So a
quiet thread does not show that its session is alive, and a reply in a
thread whose session is gone gets no answer.

A resumed session, as with `claude --resume`, continues in its thread
and gets the replies made while it was away, unless it had stopped for
a changed channel before it exited. It starts a new thread when its
route names another channel by then.

Session state lives in `sessions/<session ID>/session.yml` under
`$XDG_STATE_HOME/slack-remote-control/`, readable by you alone. It
names the thread, the last reply the session took and the session's
relay level. Without the file, a resumed session starts a new thread.

When the hub loses its connection to Slack other than at Slack's
request, the terminal shows
`slack-remote-control: Contact with Slack lost.`, and
`slack-remote-control: Contact with Slack reestablished.` once it is
back. The thread shows neither.

## Posting

```bash
slack-remote-control post "Build finished."
slack-remote-control post --repo=github.com/thevoskamps/example "Build finished."
```

Without `--repo`, the repository is the one the checkout's `origin`
remote names. The command prints `posted <channel ID> <ts>`.

When Slack rate-limits the app, the post waits in the hub and goes out
once Slack allows it. Posts to one channel go out in the order they
were made.

The command fails, and posts nothing, when the route's channel is not
approved, or when its name or visibility changed since the approval.
Either failure says to ask Claude to open the approval dialog.

## Receiving replies

The hub delivers the replies people make in a thread. It connects to a
workspace over Slack's Socket Mode when a command or a session first
waits for replies there, and stays connected until it exits.

### Which replies are pushed

A reply is pushed when a person wrote it: a plain message, one that
shares a file, or one also sent to the channel. Edits, deletions and
bots' posts are not pushed, the app's own posts included, and neither
is the message that starts the thread.

A reply made while the hub or its Slack connection was down is not
lost. When Slack asks the hub to connect anew, the hub ends the waits
of that workspace instead of hiding the gap, and a command or session
that waits again gets what it missed from the thread's history, each
reply once. On any other drop the waits stay open, and the hub reads
the history itself once it is connected again.

### Testing the connection

```bash
slack-remote-control test
slack-remote-control test --repo=github.com/thevoskamps/example
```

`slack-remote-control test` checks both directions. It finds its
channel as `post` does and posts
`slack-remote-control test: reply to this message in its thread.`
there. It then waits, with no time limit, for the first reply a person
makes in that thread, prints the reply's text, and exits 0.

It fails with one line naming the cause when the route's channel is not
approved, when the post fails, when the hub refuses the wait, such as
for tokens Slack rejects or a channel the app is not in, when the
channel's name or visibility changes before or during the wait, or when
no hub can be reached.

## Rebuilding the binaries

The binaries under `bin/` are committed, so installing the plugin
builds nothing. After a change to `src/`, commit it and run
`src/rebuild-binaries.sh`, which tests, vets and lints the source and
then replaces the binaries. It builds with exactly the Go release
`go.mod` names, downloading it when missing, so the same commit gives
the same bytes on any machine.
