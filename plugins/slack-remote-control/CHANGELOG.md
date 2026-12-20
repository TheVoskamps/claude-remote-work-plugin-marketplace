# Changelog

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
