# Changelog

## 0.6.0

- Changed: the relay level is now `decisions` when nothing sets one,
  where it was `turns`. A session then posts a turn that ends on a
  question, and every turn while an answer to a reply from the thread
  is owed. To bring back posting every turn, set `relay: turns` in
  `config.yml`.
- Changed: with sdlc 0.129.0 or earlier, the new default leaves out
  sdlc's decisions, which can end on a line without a question mark.
  Updating sdlc to 0.130.0 or later brings them back, and so does this
  pattern in `decision-patterns`:

  ```yaml
  decision-patterns:
    - '^(## )?Decision [0-9]+$'
  ```

## 0.5.0

- Changed: the relay level `decisions` now posts a turn that ends on a
  question, and every turn while an answer to a reply from the thread
  is owed. A turn ends on a question when its last line that is not
  blank ends with a question mark. Each reply handed to Claude Code
  owes one answer, and a turn that ends with no background work running
  pays one.
- Changed: `decision-patterns` is now empty unless `config.yml` sets
  it, where it was the one pattern `^(## )?Decision [0-9]+$`. For the
  questions of an sdlc version that still prints that header, put the
  pattern in `decision-patterns`:

  ```yaml
  decision-patterns:
    - '^(## )?Decision [0-9]+$'
  ```

## 0.4.0

- Added: a session's conversation and permission prompts now run in a
  Slack thread. A session started with `SLACK_REMOTE_CONTROL=1` gets a
  thread of its own in its repository's channel, which carries what
  Claude ends each turn with, people's replies as input to the session,
  and tool-use permission prompts.
- Added: a permission prompt in the thread has an Allow and a Deny
  button, and also takes a `yes <id>` or `no <id>` reply. Any human in
  the channel can answer it.
- Added: the relay levels `turns` and `decisions`, set with the key
  `relay` in `config.yml`, at the top level or in a route, and for one
  session with the `/slack-remote-control:slack-relay` skill. The key
  `decision-patterns` says which turns hold a decision.
- Added: the key `thread-prefix` in `config.yml`, a text put before the
  name of every session thread.
- Added: a session whose channel changed opens the approval dialog by
  itself, and drops the turns and replies from the pause.
- Added: the thread shows when a session ended, when contact with it
  was lost, and when it resumed. A resumed session continues in its
  thread, from the state in `sessions/<session ID>/session.yml`.
- Added: the hub serves sessions and commands of older plugin versions
  within the bound the key `older-clients` sets in `config.yml`, and
  gives way to one of a newer version, which it records in the file
  `min-hub-version`.
- Added: the app manifest turns interactivity on, which the buttons
  need. An app created before this version gets it under
  **App Manifest**.
- Changed: a wait for replies stays open when the hub's connection to
  Slack drops, unless Slack asked for the new connection.

## 0.3.0

- Changed: a route works only once a person has approved its channel in
  a dialog at the terminal. Every existing route needs that approval
  once: until then `slack-remote-control post` and
  `slack-remote-control test` fail on it, saying to ask Claude to open
  the approval dialog.
- Changed: the approval dialog needs Claude Code 2.1.287 or later.
- Added: the hub compares a channel's name and visibility with the
  approved ones before every post and every reply it delivers. On any
  difference it stops the channel both ways, and posts one notice in
  each thread a command was waiting on, until a person approves the
  channel again.
- Added: the route keys `channel-approved-id`, `channel-name`,
  `channel-visibility` and `channel-approved` in `config.yml`, which an
  approval writes. Replies written before an approval are not
  delivered.
- Added: the MCP server `slack`, one per session, with the tool
  `approve_channel`, which opens the approval dialog.
- Added: the `/slack-remote-control:slack-connect` skill asks for the
  approval before it posts its test message.
- Added: the app manifest's bot scopes `channels:read` and
  `groups:read`, which reading a channel's name and visibility needs.
  An app created before this version gets them under **App Manifest**
  and is installed again.

## 0.2.0

- Changed: `slack-remote-control app-link` now requires the app's name
  as its argument, of at most 35 characters, and fails without one.
- Changed: each machine now needs a Slack app of its own in a
  workspace. The `/slack-remote-control:slack-connect` skill asks for
  the app's name and uses it in the invite.
- Added: the hub delivers the replies people make in a thread, over
  Slack's Socket Mode, and reconnects when the connection drops. Edits,
  deletions and bots' posts are not delivered.
- Added: `slack-remote-control test`, which posts a message and prints
  the first reply a person makes in its thread.
- Added: the app manifest's bot scopes `channels:history` and
  `groups:history` and bot events `message.channels` and
  `message.groups`, which reading replies needs. An app created before
  this version gets them under **App Manifest** and is installed again.

## 0.1.0

### Added

- The `/slack-remote-control:slack-connect` skill, which takes a person
  from creating their Slack app to a test message in a channel.
- `slack-remote-control app-link`, which prints the link that creates
  the Slack app from the manifest the plugin ships.
- `slack-remote-control tokens`, which collects the app's two tokens
  through a form on `127.0.0.1`, checks them with Slack, and stores
  them.
- `slack-remote-control post`, which posts a message to the channel
  routed for a repository.
- Routes in `config.yml`, by repository or by organization, and an
  `idle-timeout` for the hub.
- The hub, a background process that makes the Slack calls of
  `slack-remote-control post`, waits out Slack's rate limits, and exits
  when idle.
- Prebuilt binaries for macOS on arm64 and Linux on amd64 and arm64.
