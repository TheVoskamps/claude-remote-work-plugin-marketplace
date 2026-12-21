# slack-remote-control

Routes a repository, or all of an organization's repositories, to a
Slack channel, posts to that channel from a checkout, and receives the
replies people make in a post's thread.

## Requirements

- macOS on Apple silicon, or Linux on x86-64 or arm64. The plugin ships
  its binary prebuilt for these, so it needs no language runtime.
- A Slack workspace where you may create and install an app.
- Claude Code 2.1.287 or later, to approve a channel. The approval is a
  dialog that an MCP server asks Claude Code to show, and an older
  version cannot show it.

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

## Configuration

`config.yml` lives in `$XDG_CONFIG_HOME/slack-remote-control/`, or
`~/.config/slack-remote-control/` when that variable is unset. You
write its routes by hand. An approval writes the approval keys into a
route, and nothing else writes the file.

```yaml
idle-timeout: 5m
routes:
  repo:github.com/thevoskamps/claude-remote-work-plugin-marketplace:
    workspace: T0XXXXXXX  # thevoskamps
    channel: C0XXXXXXX    # remote-work
    channel-approved-id: C0XXXXXXX
    channel-name: remote-work
    channel-visibility: private
    channel-approved: 2026-12-18T09:30:00Z
  org:github.com/fablegate:
    workspace: T0YYYYYYY  # fablegate
    channel: C0YYYYYYY
```

A key the plugin does not know is an error that names the key, so a
misspelled one never goes unnoticed.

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

You write `workspace` and `channel`, each on a line of its own. The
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
process that the first command to need one starts. `idle-timeout` is
how long the hub stays up with no request open, as a Go duration such
as `90s`, `5m` or `1h`. Unset, it is `5m`. With `0` the hub exits as
soon as its last request closes.

A wait for replies is an open request for as long as it lasts, so the
hub stays up while a command waits.

The hub reads the value when it starts, so an edit takes effect at the
next hub and not in one that is running.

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
command was waiting for replies, the hub posts one notice:

```text
Paused: this channel was renamed from `remote-work` to `rw-old`. Waiting for a yes or no at the session's terminal.
```

The notice means that the session no longer reads the thread and posts
nothing more to it, until the person at its terminal approves the
channel as it now is. A reply in Slack does not resume it, and the
dialog does not open by itself: that person asks Claude to open it. The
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
  written during the change are delivered when a session resumes.
- A change in the moment between the check and Slack taking a post.
  Slack has no call that does both.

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
workspace over Slack's Socket Mode when a command first waits for
replies there, and stays connected until it exits.

### Which replies are pushed

A reply is pushed when a person wrote it: a plain message, one that
shares a file, or one also sent to the channel. Edits, deletions and
bots' posts are not pushed, the app's own posts included, and neither
is the message that starts the thread.

A reply made while the hub or its Slack connection was down is not
lost. When the connection drops, the hub ends the waits of that
workspace instead of hiding the gap, and a command that waits again
gets what it missed from the thread's history, each reply once.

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
