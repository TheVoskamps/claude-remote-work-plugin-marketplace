# Changelog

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
