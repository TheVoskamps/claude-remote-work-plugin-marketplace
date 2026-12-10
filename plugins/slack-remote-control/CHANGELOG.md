# Changelog

## 0.1.0 — 2026-12-09

First release: connect a repository, or a whole organization, to a
Slack channel.

- `/slack-remote-control:slack-connect` takes a person from nothing to
  a routed channel, and ends with a test message they answer in Slack.
- `slack-app-manifest.yaml` declares the Slack app each person creates
  in each workspace, and `slack-remote-control-app-link` prints the
  link that creates it.
- `slack-remote-control-tokens` stores a workspace's bot token and
  app-level token through a browser form on `127.0.0.1`, after checking
  both with Slack. With `--check` it verifies the stored ones.
- `config.yml`, written by hand, routes a repository or an organization
  to a channel given by name or ID.
- `slack-remote-control-test` posts a test message through the route of
  the repository it runs in and waits for a reply in its thread.
- The hub, one process per workspace, holds the Socket Mode connection
  and serves every other program over a Unix socket. It starts on
  demand, can exit when idle, and is replaced by the hub of a newer
  plugin version while its Slack connection stays open. A running hub
  picks up replaced tokens without a restart, and replaces a Slack
  connection that has gone silent.
