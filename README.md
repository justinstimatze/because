# because

`because` is a [Claude Code](https://docs.claude.com/en/docs/claude-code) hook for people who keep
notes on why things break. When text matching a symptom you wrote down shows up in a tool's output,
a command, or the agent's own reply, it hands the agent the known cause before the agent starts
investigating.

## Quick start

Requires Go 1.26 or later, on Linux or macOS.

    go install github.com/justinstimatze/because/cmd/because@latest

Make sure `$(go env GOPATH)/bin` is on your `PATH`. Then add one row and check that it matches:

    because add staging-down '(?i)staging.{0,80}502 Bad Gateway' out \
      'Staging is down for the database migration; prod is unaffected.' 2026-10-18 - \
      '! curl -sf https://staging.example.com/healthz' 'migration plan'
    because match out 'GET https://staging.example.com/api -> 502 Bad Gateway'

The eight arguments to `add`, in order:

1. `staging-down` is the id, unique in the table.
2. `(?i)staging.{0,80}502 Bad Gateway` is the match, a regex for the symptom text.
3. `out` is where to look for it: `out` is a tool's output (`in` is a tool's input, `reply` the
   agent's reply).
4. The sentence is the cause the agent is told.
5. `2026-10-18` is since, the day you learned the cause.
6. `-` is until, the day the row stops matching; `-` means no end date.
7. The `curl` line is the check, a shell command whose exit 0 means the cause still holds. The
   leading `!` inverts it, so here the cause holds while the health check fails.
8. `migration plan` is the source, telling the agent where the cause came from.

`because match` prints:

    Matches: Treat each as a hypothesis until its check runs:
    - [staging-down] since 2026-10-18: Staging is down for the database migration; prod is unaffected. Confirm with: `! curl -sf https://staging.example.com/healthz` (exit 0 = still true). Source: migration plan.

The agent sees these same lines once the hook is registered: when a tool's output contains the
symptom, the hook adds them to its context under "That output matches a known cause."

`because add` creates the table, `~/.claude/because.tsv`, the first time you use it. Nothing so far
has touched your Claude Code settings: the hook does nothing until you register it
([Install](#install)).

## Why

Notes an agent keeps for itself only help when it thinks to look them up, and the miss happens when
it doesn't know it should: a 403 gets investigated as a mystery while the reason sits in a notes file
from last week. With `because`, each time you learn why a symptom happens, you add one row to a table,
keyed on the exact text the agent will next see. The hook then matches that row where the text
arrives:

| where   | hook        | matched against                                         | effect                                         |
| ------- | ----------- | ------------------------------------------------------- | ---------------------------------------------- |
| `out`   | PostToolUse, PostToolUseFailure | every string in the tool's JSON output, or a failed call's error text | adds the cause to the agent's context          |
| `in`    | PreToolUse  | the tool's input: the command, or the file content      | adds the cause to the agent's context          |
| `reply` | Stop        | the reply the agent just wrote, minus code spans/fences | blocks the reply once so the agent can revise  |

A row surfaces at most once per session, and may surface again after the conversation is compacted,
since the summary can drop it. A subagent has its own context, so it counts as its own session. A hit adds at most three rows. Each is framed as a hypothesis
with its check command; whether to run it is the agent's call. At session start the hook
stays quiet unless some row needs review (see [Staying relevant](#staying-relevant)), and then it
says so in one line.

## The table

The table lives at `~/.claude/because.tsv`, or at `$BECAUSE_FILE` if that is set; `because path`
prints which, and `because add` creates the file if it is missing. It holds one row per line,
eight tab-separated fields; blank lines and `#` comments are ignored:

    id  match  where  cause  since  until  check  source

- `id` is unique across the file.
- `match` is an RE2 regex (`(?i)` for case-insensitive).
- `where` is `in`, `out` or `reply`, from the table above.
- `since` is the `YYYY-MM-DD` date the cause was learned. It is required.
- `until` is `YYYY-MM-DD` for a hard end (the row stops matching after that day), `-` for open (no
  end date, flagged for review when it goes quiet or loud), or `never` (no end date, never flagged).
- `check` is a shell command whose exit 0 means the cause still holds, or `-` for none. It runs
  under `sh -c` from your home directory, so use absolute or `~` paths.
- `source` is free text telling the agent where the cause came from, or `-`.

### Adding a row

Add rows with `because add`, never by appending to the file with `>>`. Once the table has a
`# resolved` line, a row appended to the end lands below it, and a row there is history and never
matches. `because add` inserts the row above that line, checks it with the same parser `lint` uses,
refuses a malformed row or an id already in the table, and rewrites the file atomically. Give it the
eight fields as arguments (an empty `until`, `check` or `source` is written as `-`), or one
tab-separated row on stdin:

    because add ID MATCH WHERE CAUSE SINCE UNTIL CHECK SOURCE
    printf '%s\n' "$row" | because add

You can still edit the table by hand in an editor that keeps tab characters. `because lint` fails on
a live-looking row below `# resolved` (no resolved stamp, not past its until date) and names its
line; `match` and `hook` warn on stderr.

Rows are never deleted. `because review --apply` moves a row whose until date has passed, or whose
check exits non-zero, below a `# resolved` line and stamps its source with the date and reason. A
check that cannot run (timeout, missing binary) keeps its row. After a review the file ends like
this:

    # resolved
    old-proxy	407 Proxy Authentication	out	The corporate proxy needs a token.	2026-09-01	2026-10-01	-	setup notes · resolved 2026-10-02 (past until 2026-10-01)

### Staying relevant

An open row that has not surfaced in 60 days (counting from `since` if it never has) is quiet. It
keeps matching, because an old cause can still be the right one, but `lint`, `review` and the
session-start line list it until you give it an until date, mark it `never`, or move it under
`# resolved` yourself with ` · resolved <date> (<why>)` at the end of its source. That is the pressure that keeps the table relevant; nothing retires on age
alone.

The opposite signal is loud: a row that surfaced on more than 10 of the last 30 days
(parallel sessions on one day count once). That
usually means the match is wider than the cause, so `lint` and `review` list it for narrowing. A
row whose error genuinely keeps recurring can be marked `never`, which exempts it.

### Skipping documentation

A cause gets written down in tickets and notes, so reading those would match the row that
documents it. Two optional lines at the top of the table stop that:

    #! skip-tools ^mcp__linear
    #! skip-text notes\.md|/memory/

`skip-tools` is a regex over the tool name, here every tool of a Linear (issue tracker) MCP server; a matching call is not checked at all. `skip-text` is a
regex over the call's input, such as a command that greps a notes file. Each may appear once.

The hook records which rows a session has seen under `$BECAUSE_STATE_DIR` (default
`because/` in your user cache directory, `~/.cache/because` on Linux), and removes those records
after 14 days. Each time a row surfaces, a dated line goes in `hits.tsv` there; quiet and loud
are measured from it, and lines older than 30 days are dropped except each row's latest.

## Example

In the quick-start row, the check inverts `curl` with `!`, so it exits 0, meaning the cause still
holds, while the health check fails. Once staging is back, `because review --apply` sees the check
fail and moves the row under `# resolved`.

## Commands

    because hook              the hook entry point (reads the event JSON on stdin)
    because lint              parse the table and list rows with their expiry
    because review [--apply]  run checks; list or retire rows that no longer hold
    because match WHERE TEXT  show which rows TEXT would surface
    because add ID MATCH ...  insert a row above `# resolved` (or one TSV row on stdin)
    because path              print the table's path

`lint`, `review`, `match` and `add` work on the table directly and do not need the hook registered.

## Install

Install the binary as in the quick start, or run `make install` from a clone, which stamps the
version from the git tag. Then register the hook in `~/.claude/settings.json`, alongside any hooks
already there. The `mcp__.*` matcher covers output from every MCP server's tools.
Claude Code sends each result to one of two hooks: a failed call, such as a command that exits
non-zero, goes to `PostToolUseFailure`, and the rest go to `PostToolUse`. A few failures count as
results, such as `grep` finding nothing or a page that returns 404. An `out` row needs both hooks to
see everything:

```json
{
  "hooks": {
    "PreToolUse":   [{ "matcher": "Bash|Write|Edit",        "hooks": [{ "type": "command", "command": "because hook", "timeout": 5 }] }],
    "PostToolUse":  [{ "matcher": "Bash|mcp__.*|WebFetch",  "hooks": [{ "type": "command", "command": "because hook", "timeout": 5 }] }],
    "PostToolUseFailure": [{ "matcher": "Bash|mcp__.*|WebFetch", "hooks": [{ "type": "command", "command": "because hook", "timeout": 5 }] }],
    "Stop":         [{ "hooks": [{ "type": "command", "command": "because hook", "timeout": 5 }] }],
    "SessionStart": [{ "hooks": [{ "type": "command", "command": "because hook", "timeout": 5 }] }]
  }
}
```

Until `~/.claude/because.tsv` exists, the hook notes the missing file on stderr and lets every call
through. A table that fails to parse is reported at session start.

## Limits

Each hooked call reads and compiles the whole table, then checks every active row for that hook
against at most 64 KiB of text (the first and last 32 KiB of longer output). A row's regex runs only
when the text contains one of the literals any match would need, so a row costs a substring scan on
most calls. A whole `because hook` call on 64 KiB of build output takes about 2 ms with 30 rows
and about 30 ms with 1,000 (the average of 50 runs with similar synthetic rows, on an Intel Core
i7-1165G7 laptop running Linux). A hit injects at most three rows, cut to 9,000 characters so
Claude Code delivers it inline rather than moving it to a file. `because lint` warns past 500 active
rows or a row over 800 characters.

A command started in the background returns before it has printed anything, so its output is not
matched. A call you deny or interrupt reaches neither output hook.

## Security

`because review` runs each row's `check` with `sh -c`, so treat the table as code. See
[SECURITY.md](SECURITY.md).

## Prior art

The idea is an ITIL [known error database](https://en.wikipedia.org/wiki/Known_error): diagnosed
causes and their workarounds, looked up by symptom before anyone investigates. `because` moves the
lookup to the moment the symptom text appears, so nobody has to remember to search. The row schema follows [Alertmanager silences](https://prometheus.io/docs/alerting/latest/alertmanager/#silences):
matchers, a time window, a comment and a creator. Marking a row resolved instead of deleting it
follows [Nygard's architecture decision records](https://cognitect.com/blog/2011/11/15/documenting-architecture-decisions)
and the validity windows on facts in [Graphiti](https://github.com/getzep/graphiti).

## License

MIT
