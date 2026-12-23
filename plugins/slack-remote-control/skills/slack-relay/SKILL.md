---
name: slack-relay
description: Set which turns of this session are posted in its Slack thread, all of them or only those that hold a decision. Use it when the person asks for either, in the terminal or in the thread.
argument-hint: turns|decisions
---

# Slack Relay

## Set the level

Call the tool `set_relay` of this plugin's MCP server `slack` with
`level` set to `$ARGUMENTS`. When that is empty, take the level from
what the person asked for: `turns` for every turn, `decisions` for only
the turns that hold a decision.

Report what the tool returned.
