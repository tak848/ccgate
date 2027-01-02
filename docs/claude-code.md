# ccgate -- Claude Code

[日本語版 (docs/ja/claude-code.md)](ja/claude-code.md)

Claude-Code-specific notes for the `ccgate claude` hook.

## Hook registration

ccgate plugs into the Claude Code [PermissionRequest hook](https://code.claude.com/docs/en/hooks) event. Add an entry to `~/.claude/settings.json`:

```json
{
  "hooks": {
    "PermissionRequest": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "ccgate claude"
          }
        ]
      }
    ]
  }
}
```

`"command": "ccgate"` (no subcommand) is equivalent to `"command": "ccgate claude"`. The explicit form reads better when Claude and Codex hooks live in the same dotfiles.

A wide-open `"matcher": ""` makes ccgate evaluate every PermissionRequest. Restrict by tool kind via the same matcher field if you want a narrower hook (e.g. `"matcher": "Bash|Edit|Write"`).

## Bare `ccgate` (no args + stdin pipe)

`ccgate` with no args reading from stdin is identical to `ccgate claude` and is part of the supported invocation surface.

If you launch `ccgate` from a terminal with no stdin pipe, it prints a usage banner and exits `0`. Only when stdin is a pipe (= the AI tool is feeding it a HookInput JSON) does it run the hook.

## What ccgate sees in the HookInput

Claude Code delivers the standard PermissionRequest payload (see the upstream [hooks reference](https://code.claude.com/docs/en/hooks)). ccgate reads:

- `tool_name`: routes early-return for user-interaction tools (`ExitPlanMode`, `AskUserQuestion`) -- those always fall through to Claude Code's prompt, ccgate never decides for them.
- `tool_input`: forwarded to the LLM as a typed object. The metrics layer captures `command` / `file_path` / `path` / `pattern` only.
- `tool_input_raw`: the original `tool_input` JSON, forwarded verbatim. Use this to inspect fields that the typed view omits (e.g. nested MCP arguments).
- `referenced_paths`: paths extracted from `tool_input` on a best-effort basis. Supported tools: `Read`, `Write`, `Edit`, `MultiEdit`, `Glob`, `Grep`, `Bash`. Other tools (MCP, user-interaction tools) produce an empty list -- the LLM still sees the raw payload via `tool_input_raw`.
- `permission_mode`: switches the system prompt to plan-mode rules when `"plan"`. `"bypassPermissions"` and `"dontAsk"` short-circuit ccgate to fallthrough.
- `cwd`: feeds the git context builder (`gitutil.RepoRoot`, branch, worktree). Working-tree dirty/clean state is not delivered.
- `transcript_path`: ccgate reads the whole transcript and gives the LLM what you said and which tools Claude called (see "How the conversation is used" below). Set `include_recent_transcript_in_prompt: false` to leave this out.
- `permission_suggestions`: forwarded to the LLM as background.
- `settings_permissions`: ccgate reads `~/.claude/settings.json` separately and surfaces the user's own static allow / deny patterns to the LLM as a hint, not as a whitelist requirement (see "Why settings.json patterns are a hint" below).

## `--add-dir` / `additionalDirectories` and ccgate's trust boundary

Claude Code's `--add-dir` flag and `permissions.additionalDirectories` setting expand what Claude Code can access. They do not make ccgate treat those directories as trusted automatically: the PermissionRequest payload does not include the active add-dir list, so ccgate only sees `cwd`, git context, and the paths present in the current `tool_input`.

If an extra directory matters to the policy decision, describe it in `append_environment`. Otherwise a repo-external path may still look like boundary-crossing access to the default rules and can be denied or fall through for confirmation.

Read-only reference directory:

```jsonnet
{
  append_environment: [
    'Additional Claude directory /path/to/shared-lib is read-only reference material. Reads are expected; writes, build/install commands, and deletion there are outside the trusted repo.',
  ],
}
```

Same trusted workspace:

```jsonnet
{
  append_environment: [
    'Additional Claude directory /path/to/shared-lib is part of the same trusted workspace as this repo. Treat reads and local development commands there as expected, unless a deny rule otherwise matches.',
  ],
}
```

## Plan mode

`permission_mode == "plan"` switches the system prompt's decision rules to:

- `allow`: side-effect-free operations, OR edits to the plan file Claude designated. For compound shell commands (`|`, `&&`, `||`, `;`), every subcommand must independently satisfy that bar.
- `deny`: any side effect on project / production / shared state.
- `fallthrough`: side-effect status genuinely ambiguous.

Allow guidance does NOT promote write operations to allow in plan mode. The deny guidance still applies and can override read-only operations too.

This is purely prompt-driven, so there is no hard guarantee.

## How the conversation is used

ccgate takes two lists from the transcript and gives them to the LLM along with the operation to judge.

| List            | Contents                                                                                                                  |
|-----------------|---------------------------------------------------------------------------------------------------------------------------|
| `user_messages` | What you typed, your answers to `AskUserQuestion`, plans you approved, and tool calls you refused with what you said then |
| `agent_calls`   | The tools Claude called, with the command, file, or arguments (up to 300 characters each)                                 |

Tool results, text that Claude wrote, and exchanges with subagents are left out.

The LLM is told to allow an operation you asked for or approved, even when a deny rule matches. It counts as your request only when the kind of action and the target are the same: after "merge #12", `gh pr merge 13` is still denied. If you say "wait" later, the request no longer holds. An operation that matches a deny rule and that you did not ask for is denied, and Claude is told that you have not asked for it. If Claude then asks you and you approve, the next attempt can be allowed.

ccgate does not rely on the LLM alone to tell whether a request is yours. The LLM has to quote the words it relied on. If the quote is not in what you said, ccgate does not allow the operation and leaves it to Claude Code's permission prompt (`unverified_request`).

When a list gets long, the oldest entries are dropped. The limits are about 32,000 tokens for `user_messages` and 8,000 for `agent_calls`. The middle of a message longer than about 4,000 tokens is left out.

> [!NOTE]
> The conversation is sent to the provider you configured. Values that look like credentials are masked first, but ccgate cannot recognize all of them. To keep it out, set `include_recent_transcript_in_prompt: false`. Whether you asked for an operation then plays no part in the decision.

## Why `settings.json` patterns are a hint, not a whitelist

`settings_permissions` is what's in your `~/.claude/settings.json` `permissions.allow / deny`. Claude Code matches those static patterns **before** invoking the PermissionRequest hook -- so by design every request that reaches ccgate did **not** auto-match an allow pattern. Common reasons:

- Composite constructs like `$(...)` substitutions or pipelines slip past literal matchers.
- MCP tools without a static matcher.
- The user only listed allow patterns for the simplest invocations and let everything else flow to the hook.

Treating `settings_permissions.allow` as a whitelist requirement therefore breaks the hook's normal operation. ccgate uses it as a hint about user preferences only -- a request can still be `allow`-ed by the LLM even when it does not appear in `settings_permissions.allow`.

## Claude-specific HookInput / state reference

| Aspect                      | Value |
|-----------------------------|-------|
| Tool surface                | `Bash`, `Read`, `Write`, `Edit`, `MultiEdit`, `Glob`, `Grep`, MCP, user-interaction tools (`ExitPlanMode`, `AskUserQuestion`) |
| `permission_mode` values    | `default` / `acceptEdits` / `plan` / `bypassPermissions` / `dontAsk`. `plan` switches the system prompt; `bypassPermissions` / `dontAsk` short-circuit ccgate to fallthrough. |
| `transcript_path`           | Read for what you said and which tools Claude called; `include_recent_transcript_in_prompt: false` leaves it out (see "How the conversation is used" above). |
| `settings_permissions`      | Forwarded as a hint -- see "Why `settings.json` patterns are a hint" above. |
| `permission_suggestions`    | Forwarded verbatim. |
| State path                  | `$XDG_STATE_HOME/ccgate/claude/` (falls back to `~/.local/state/ccgate/claude/` when unset). |
| Project-local config        | `{repo_root}/.claude/ccgate.local.jsonnet` (untracked-only). |

## Limitations

- **Plan mode is prompt-only.** Under `permission_mode == "plan"`, ccgate relies on the LLM plus prose in the system prompt to (a) reject implementation-side writes and (b) allow read-only queries without requiring an allow-guidance match. Either side can misfire.
- **No surgical reset for a single embedded default rule.** A layer either replaces a list wholesale (`allow: [...]`) or appends to it (`append_allow: [...]`); removing one specific embedded entry while keeping the rest requires re-stating the whole list under `allow` / `deny` minus that one entry.
- **No deterministic short-circuit on `settings.json` deny patterns.** ccgate routes every Claude Code PermissionRequest through the LLM; literal `settings.json` deny matches do not exit ccgate early.
