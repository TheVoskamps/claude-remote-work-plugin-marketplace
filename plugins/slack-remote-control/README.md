# slack-remote-control

Routes a repository, or all of an organization's repositories, to a
Slack channel, and posts to that channel from a checkout.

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

It takes you through creating your Slack app, storing its tokens,
writing the route, and inviting the app to the channel, and ends by
posting a test message there. Only you can start it; Claude never runs
it on its own.

You type the tokens into a form the plugin serves on `127.0.0.1`, never
into the conversation, so they do not pass through the model. They are
stored in `tokens` in `$XDG_STATE_HOME/slack-remote-control/`
(`~/.local/state/slack-remote-control/` when that variable is unset),
readable by you alone.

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

Every Slack call goes through a hub, a background process the first
post starts. `idle-timeout` is how long the hub stays up with no
request open, as a Go duration such as `90s`, `5m` or `1h`. Unset, it
is `5m`. With `0` the hub exits as soon as its last request closes.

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

## Rebuilding the binaries

The binaries under `bin/` are committed, so installing the plugin
builds nothing. After a change to `src/`, commit it and run
`src/rebuild-binaries.sh`, which tests, vets and lints the source and
then replaces the binaries. It builds with exactly the Go release
`go.mod` names, downloading it when missing, so the same commit gives
the same bytes on any machine.
