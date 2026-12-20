# slack-remote-control

Routes a repository, or all of an organization's repositories, to a
Slack channel, posts to that channel from a checkout, and receives the
replies people make in a post's thread.

## Requirements

- macOS on Apple silicon, or Linux on x86-64 or arm64. The plugin ships
  its binary prebuilt for these, so it needs no language runtime.
- A Slack workspace where you may create and install an app.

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
tokens, writing the route, and inviting the app to the channel, and
ends by posting a test message there. Only you can start it; Claude
never runs it on its own.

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

### An app created before version 0.2.0

Such an app can post but cannot read replies. Add what reading needs
and install the app again:

1. Open the app at <https://api.slack.com/apps> and choose
   **App Manifest**.
2. Add the bot scopes `channels:history` and `groups:history` to the
   list at `oauth_config.scopes.bot`, and the bot events
   `message.channels` and `message.groups` to a list at
   `settings.event_subscriptions.bot_events`, a key the older manifest
   does not have. Save the manifest.
3. Choose **Install App**, then **Reinstall to Workspace**, then
   **Allow**. Slack grants new scopes only when the app is installed
   again.

## Configuration

You write `config.yml` by hand; no command writes it. It lives in
`$XDG_CONFIG_HOME/slack-remote-control/`, or
`~/.config/slack-remote-control/` when that variable is unset.

```yaml
idle-timeout: 5m
routes:
  repo:github.com/thevoskamps/claude-remote-work-plugin-marketplace:
    workspace: T0XXXXXXX  # thevoskamps
    channel: C0XXXXXXX    # remote-work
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
  channel's details, under **About**.

Slack's IDs say nothing to a reader, so put the workspace's and the
channel's name in a YAML comment.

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

It fails with one line naming the cause when the post fails, when the
hub refuses the wait, such as for tokens Slack rejects or a channel the
app is not in, or when no hub can be reached.

## Rebuilding the binaries

The binaries under `bin/` are committed, so installing the plugin
builds nothing. After a change to `src/`, commit it and run
`src/rebuild-binaries.sh`, which tests, vets and lints the source and
then replaces the binaries. It builds with exactly the Go release
`go.mod` names, downloading it when missing, so the same commit gives
the same bytes on any machine.
