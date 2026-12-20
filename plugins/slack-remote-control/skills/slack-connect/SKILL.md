---
name: slack-connect
description: Connect a repository to a Slack channel, from creating the Slack app to a test message in the channel.
disable-model-invocation: true
---

# Slack Connect

Take the person through these steps in order. Finish each one before you
start the next. When a `slack-remote-control` command fails, show the
person its error line and settle the cause before you go on.

Never read the tokens file, and never ask for a token in the
conversation. Never write `config.yml`: the person edits it.

## 1. Create the Slack app

Run this and give the person the link it prints:

```bash
slack-remote-control app-link
```

Ask them to open it, pick the workspace, and create the app. Then they
install it: **Install App** in the app's settings, **Install to
Workspace**, **Allow**. A workspace that already has their app needs no
second one; they open it at <https://api.slack.com/apps>.

## 2. Store the tokens

Start this with the Bash tool's `run_in_background`, since it runs until
the tokens are saved:

```bash
slack-remote-control tokens
```

Read its output until the line `form <address>` is there. Give the
person the address, to open in a browser on this machine, and tell them
where each token is in the app's settings:

- **Bot token**, starting with `xoxb-`: **OAuth & Permissions**, under
  **OAuth Tokens**.
- **App-level token**, starting with `xapp-`: **Basic Information**,
  under **App-Level Tokens**, **Generate Token and Scopes**. It needs
  the scope `connections:write`.

Wait for the command to end. With exit status 0 its output ends with
`workspace <team ID> <team name>`; keep both for the next step. With
status 3 nobody saved tokens within an hour: start this step again.

## 3. Add the route

Work out the route key from the repository's `origin` remote:
`repo:<host>/<owner>/<repo>`. Offer `org:<host>/<owner>` when the person
wants one channel for all of an owner's repositories; a `repo:` route
applies over it.

Ask for the channel and its ID, which Slack shows at the bottom of the
channel's details, under **About**.

Then ask the person to put the route in
`$XDG_CONFIG_HOME/slack-remote-control/config.yml`, or
`~/.config/slack-remote-control/config.yml` when that variable is unset.
Give them the full path and this text with the values filled in:

```yaml
routes:
  repo:<host>/<owner>/<repo>:
    workspace: <team ID>  # <team name>
    channel: <channel ID>  # <channel name>
```

When the file already has a `routes:` key, the new route goes under that
one. Wait until the person says the file is saved.

## 4. Invite the app

Ask the person to send `/invite @Claude Code` in the channel. The app
cannot post to a channel it is not in.

## 5. Post a test message

```bash
slack-remote-control post "Claude Code is connected to this channel."
```

For a repository other than the current checkout's, add
`--repo=<host>/<owner>/<repo>` before the text. The command prints
`posted <channel ID> <ts>`. Ask the person to confirm that the message is
in the channel.
