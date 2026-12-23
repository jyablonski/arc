# Local usage statistics

`arc` records a small local usage record for most commands so `arc stats` can show which workflows you use and how long they take.

Each record contains only:

- the command path, such as `update system`
- whether it succeeded
- how long it ran, and for `update system` how much of that was spent waiting for you
- for a failure, a coarse category such as `network`, `subprocess`, `missing tool`, or `aur`
- the timestamp

Arguments, flag values, environment variables, credentials, error messages, and command output are not recorded. Nothing is uploaded.

## View statistics

```bash
arc stats
arc stats --since 2026-12-01
arc stats --json
```

`median` and `p90` describe a typical and a slow run. `waiting` is the part of `total time` spent on an unanswered prompt; other commands show `—` because they do not measure it, as do runs recorded before arc did. Below the table, `runs by month` follows the five most-used commands over up to six months, and `failures by kind` groups failures by category. Failures recorded before categories existed appear as `unrecorded`.

The log is stored at:

- Linux: `$XDG_STATE_HOME/arc/invocations.jsonl`, or `~/.local/state/arc/invocations.jsonl` by default
- macOS: `~/Library/Application Support/arc/invocations.jsonl`

## Disable tracking

Set `ARC_NO_TRACK=1` in the environment before running `arc`:

```bash
ARC_NO_TRACK=1 arc update system
```

To disable it for every shell session, export the variable in your shell profile. `arc stats` does not record itself.
