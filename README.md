# claude-remote-work-plugin-marketplace

A [Claude Code plugin marketplace](https://code.claude.com/docs/en/plugin-marketplaces)
for The Voskamps' plugins that let you work with a Claude Code session
while away from its terminal.

## Published plugins

- `slack-remote-control` — routes a repository or a whole organization
  to a Slack channel, and proves the route with a test message you
  answer in Slack.

## Add this marketplace

The marketplace is named `thevoskamps-remote-work`. Add it in Claude
Code, then install a plugin from it:

```text
/plugin marketplace add TheVoskamps/claude-remote-work-plugin-marketplace
/plugin install slack-remote-control@thevoskamps-remote-work
```

## Contributing

- **Fork** the repository and create a feature branch from the default
  branch.
- **Open a pull request** from your fork. PRs require code-owner review
  (`@evoskamp`).
- **File an issue** to report a bug or propose a change.
