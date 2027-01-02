<!-- td-agent-instructions:start -->
<!-- td-agent-instructions:version=4 -->

## Working with td

Start new contexts with `td usage --new-session --compact`.
Run `td usage -q` for details.

Use your judgment about tracking. For substantive work, run
`td create "title" --start` or `td start <id>`, then `td log "progress"`,
`td handoff <id> "summary"` and `td review <id>`.

Review before closing. Prefer independent review. `delegated` and `strict`
require it for non-minor work. Reviewers use their own `TD_CONTEXT_ID`
and run `td approve <id> --reason "..."`.
Switching sessions cannot make self-review independent.

In `trusted` mode (default), implementers can also approve.

- Credit only actual reviewers with `td approve <id> --reviewed-by "<who>"`.
- For your own review, use `td approve <id> --self-review --reason "..."`.

See `td usage` or `td <command> --help`.

<!-- td-agent-instructions:end -->
