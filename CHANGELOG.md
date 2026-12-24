# Changelog

## Unreleased

- `out` rows match the output of failed tool calls, which Claude Code sends to `PostToolUseFailure`.
  Existing installs need that hook added to `settings.json`; see Install in the README.
- A row can surface again after the conversation is compacted, since the summary can drop it.
- A row shown to a subagent no longer counts as shown to its parent or to other subagents.
- `because add` inserts a row above the `# resolved` line, validated by the parser `lint` uses and
  written atomically under a lock. Appending with `>>` put rows below that line, where they never
  match.
- `because lint` fails on live-looking rows below `# resolved`; `match` and `hook` warn about them.
- `review --apply` leaves the table unchanged if it was edited while the checks ran.

## v0.1.0

First tagged release.

- Hook for Claude Code that matches a table of known causes against tool output (`out`), tool input
  (`in`) and the agent's reply (`reply`), surfacing each matching row once per session.
- `because lint`, `review [--apply]`, `match` and `path` commands.
- Rows are retired under a `# resolved` line, never deleted; open rows are flagged when quiet (60
  days without a hit) or loud (more than 10 of the last 30 days).
- `#! skip-tools` and `#! skip-text` directives to keep documentation from matching its own rows.
