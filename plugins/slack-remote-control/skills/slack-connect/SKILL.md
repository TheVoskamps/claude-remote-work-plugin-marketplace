---
name: slack-connect
description: Connect the repository in the working directory, or its whole organization, to a Slack channel — create the Slack app, store its tokens, route the repository to the channel, and prove it with a test message the person answers in Slack.
---

# Slack Connect

Run from a checkout of the repository to connect. Run each script by its
bare name; the plugin puts them on `PATH`.

## Ground rules

- Never read a tokens file, and never write `config.yml`. The person
  types the tokens into the form and writes `config.yml` by hand.
- When a script fails, relay its stderr verbatim and stop. The one
  exception is exit status 4 from `slack-remote-control-tokens --check`
  in step 1.

## Steps

1. Ask for a short name for the Slack workspace — lowercase letters,
   digits and hyphens — and whether the route is for this repository or
   its whole organization. Run:

   ```bash
   slack-remote-control-tokens --workspace=<name> --check
   ```

   - Exit 0: say the stored tokens are reused, and go to step 5.
   - Exit 4: no tokens are stored; go to step 2.
   - A failure whose line says `Slack refused the bot token` or
     `Slack refused the app-level token`: relay it, say that running
     `slack-remote-control-tokens --workspace=<name>` replaces the stored
     tokens, and stop.
   - Any other failure: relay it and stop.

2. Run `slack-remote-control-app-link` and send the person to the link it
   prints to create the app in that workspace.

3. Tell the person to install the app to the workspace, and to generate
   an app-level token with the scope `connections:write` under Basic
   Information.

4. Start `slack-remote-control-tokens --workspace=<name>` in the
   background. Give the person the address on its `form` line, and tell
   them where each token is shown: the bot token on the app's OAuth &
   Permissions page, the app-level token under Basic Information. Wait
   for the script to end.

5. Ask for the channel's name or ID, and tell the person to invite the
   app to that channel. Build the route key from
   `git remote get-url origin`, which reads `git@<host>:<owner>/<repo>`,
   `ssh://git@<host>/<owner>/<repo>` or `https://<host>/<owner>/<repo>`,
   each with an optional `.git` to drop: `repo:<host>/<owner>/<repo>` for
   this repository, `org:<host>/<owner>` for its organization. Show the
   YAML to add to `config.yml`, filled in, and where that file is:
   `$XDG_CONFIG_HOME/slack-remote-control/config.yml` when
   `XDG_CONFIG_HOME` is set, `~/.config/slack-remote-control/config.yml`
   otherwise. Read that file, when it exists, to see whether it has an
   entry for `<name>` under `workspaces:`, and show the `workspaces`
   entry only when it has none, since a key that appears twice fails the
   file. A new file also needs `schema-version: 1` at the top. In a file
   that already has `workspaces:` or `routes:`, add each entry under the
   existing key, never as a second `workspaces:` or `routes:` block. Write
   the channel in single quotes, doubling any `'` inside it, so YAML reads
   it as the string the person gave — unquoted, a name such as
   `#general`, `2024_01`, `0123` or `true` loads as something else.

   ```yaml
   workspaces:
     <name>:
       tokens: workspaces/<name>.yml
   ```

   ```yaml
   routes:
     <route key>:
       workspace: <name>
       channel: '<channel name or ID>'
   ```

   Wait until the person says the file is saved.

6. Start `slack-remote-control-test` in the background, tell the person
   to reply in Slack to the test message in the thread it starts, and
   wait for the script to end.

7. Report the workspace, the route key and the channel.
