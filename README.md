# claude-remote-work-plugin-marketplace

A [Claude Code plugin marketplace](https://code.claude.com/docs/en/plugin-marketplaces)
for The Voskamps' plugins that let you work with a Claude Code session
while away from its terminal.

## Published plugins

| Plugin | What it does |
| --- | --- |
| `slack-remote-control` | Routes a repository or an organization to a Slack channel, and holds a session's conversation and permission prompts in a thread of that channel |

## Add this marketplace

In a Claude Code session, run:

```text
/plugin marketplace add TheVoskamps/claude-remote-work-plugin-marketplace
```

Claude Code then knows the marketplace as `thevoskamps-remote-work`,
the name a plugin install refers to.

## Contributing

- **Fork** the repository and create a feature branch from the default
  branch.
- **Open a pull request** from your fork. PRs require code-owner review
  (`@evoskamp`).
- **File an issue** to report a bug or propose a change.
