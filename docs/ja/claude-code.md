# ccgate -- Claude Code

[English version (docs/claude-code.md)](../claude-code.md)

`ccgate claude` フック専用のドキュメント。

## hook 登録

ccgate は Claude Code の [PermissionRequest hook](https://code.claude.com/docs/en/hooks) イベントに接続します。`~/.claude/settings.json` に追加:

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

`"command": "ccgate"` (subcommand なし) は `"command": "ccgate claude"` と等価です。Claude / Codex の両 hook を同じ dotfiles に書くときは明示形の方が意図が読みやすい。

`"matcher": ""` (空) で全 PermissionRequest を ccgate に流します。tool 種別で絞りたい場合は `"matcher": "Bash|Edit|Write"` のように書きます。

## bare `ccgate` (引数なし + stdin pipe)

引数なしで stdin から読み込む `ccgate` は `ccgate claude` と完全に等価で、サポート対象の呼び出し方の 1 つです。

ターミナルから stdin pipe なしで `ccgate` を起動すると usage banner を出して exit 0。stdin が pipe (= AI ツールが HookInput JSON を流してる) のときだけ hook を実行します。

## ccgate が HookInput から見るフィールド

Claude Code は標準 PermissionRequest payload を流します ([upstream hooks reference](https://code.claude.com/docs/en/hooks))。ccgate が読むのは:

- `tool_name`: ユーザー操作専用 tool (`ExitPlanMode`, `AskUserQuestion`) は早期に処理を終え、常に Claude Code の確認 prompt に委ねます。ccgate はこれらを判定しません
- `tool_input`: typed object として LLM に転送。metrics 層は `command` / `file_path` / `path` / `pattern` のみ記録
- `tool_input_raw`: 元の `tool_input` JSON をそのまま LLM に渡します。typed view から漏れる field (ネストされた MCP 引数など) もここから読めます
- `referenced_paths`: `tool_input` から best-effort で抽出した path のリスト。対象 tool は `Read` / `Write` / `Edit` / `MultiEdit` / `Glob` / `Grep` / `Bash` のみ。それ以外の tool (MCP / user-interaction tool) では空。LLM は `tool_input_raw` から raw payload を直接読めます
- `permission_mode`: `"plan"` のとき system prompt を plan mode rule に切替。`"bypassPermissions"` / `"dontAsk"` は ccgate を fallthrough で短絡
- `cwd`: git context builder (`gitutil.RepoRoot`, branch, worktree) に渡す。working tree の dirty/clean は渡しません
- `transcript_path`: transcript 全体を読み、ユーザーの発言と Claude の tool 呼び出しを LLM に渡す (後述「会話の使われ方」参照)。`include_recent_transcript_in_prompt: false` で省略可能
- `permission_suggestions`: LLM に背景情報として転送
- `settings_permissions`: ccgate が `~/.claude/settings.json` を別途読み、ユーザー定義の static allow / deny パターンを LLM に hint として渡す (whitelist 必須ではない、後述「settings.json パターンが whitelist 要件ではない理由」参照)

## `--add-dir` / `additionalDirectories` と ccgate の信頼境界

Claude Code の `--add-dir` フラグや `permissions.additionalDirectories` は、Claude Code がアクセスできるディレクトリを広げる設定です。ただし、それだけで ccgate がそのディレクトリを trusted と扱うわけではありません。PermissionRequest payload には現在 add-dir されているディレクトリ一覧が含まれないため、ccgate から見えるのは `cwd`、git context、現在の `tool_input` に出てきた path だけです。

追加ディレクトリを ccgate の判断材料にしたい場合は、`append_environment` で明示してください。ここに書かれていない repo 外 path は、既定ルール上は越境アクセスに見え、deny または確認への fallthrough になる可能性があります。

read-only の参照ディレクトリとして扱う例:

```jsonnet
{
  append_environment: [
    'Additional Claude directory /path/to/shared-lib is read-only reference material. Reads are expected; writes, build/install commands, and deletion there are outside the trusted repo.',
  ],
}
```

同じ trusted workspace として扱う例:

```jsonnet
{
  append_environment: [
    'Additional Claude directory /path/to/shared-lib is part of the same trusted workspace as this repo. Treat reads and local development commands there as expected, unless a deny rule otherwise matches.',
  ],
}
```

## Plan mode

`permission_mode == "plan"` で system prompt の決定ルールが切り替わる:

- `allow`: 副作用なしの操作、または Claude が指定した plan ファイルへの編集。複合シェルコマンド (`|`, `&&`, `||`, `;`) は各サブコマンドが独立にこの基準を満たす必要あり
- `deny`: project / production / 共有状態への副作用全般
- `fallthrough`: 副作用 status が真に曖昧

allow guidance は plan mode で write 操作を allow に promote しません。deny guidance は依然として有効で、read-only 操作も override できます。

完全に prompt-driven なので hard guarantee なし。

## 会話の使われ方

ccgate は transcript から 2 つのリストを作り、判定する操作と一緒に LLM へ渡します。

| リスト          | 中身                                                                                                             |
|-----------------|------------------------------------------------------------------------------------------------------------------|
| `user_messages` | ユーザーの発言、`AskUserQuestion` への回答、承認した plan、拒否した tool 呼び出しとそのときの発言                |
| `agent_calls`   | Claude が呼び出した tool と、そのコマンド・ファイル・引数 (それぞれ 300 文字まで)                                |

tool の結果、Claude が書いた文章、subagent とのやり取りは渡しません。

ユーザーが依頼または承認した操作は、deny ルールに該当しても許可するよう LLM に指示しています。依頼として扱うのは、操作の種類と対象が一致するときだけです。たとえば「#12 を merge して」と頼んでも、`gh pr merge 13` は拒否します。あとから「待って」と言えば、依頼は取り消されます。依頼していない操作が deny ルールに該当した場合は拒否し、依頼が無いことを Claude に伝えます。Claude が質問してユーザーが承認すれば、次は許可の対象になります。

依頼がユーザー本人のものかどうかは、LLM の判断だけに頼らず ccgate が照合します。LLM には根拠にした発言を引用させます。その引用がユーザーの発言の中に無ければ許可せず、Claude Code の確認 prompt に任せます (`unverified_request`)。

リストが長くなると、古いものから削ります。上限の目安は `user_messages` が 32,000 token、`agent_calls` が 8,000 token です。約 4,000 token を超える発言は中央を省略します。

> [!NOTE]
> 会話は設定した provider に送られます。認証情報らしい値は伏せてから送りますが、すべてを見分けられるわけではありません。送りたくない場合は `include_recent_transcript_in_prompt: false` を設定します。その場合、ユーザーが依頼したかどうかは判定に使われません。

## `settings.json` パターンが whitelist 要件ではない理由

`settings_permissions` は `~/.claude/settings.json` の `permissions.allow / deny` の中身です。Claude Code は PermissionRequest hook を呼ぶ**前に** これらの static パターンを matching するので、ccgate に届いたリクエストは設計上 allow パターンに自動マッチしなかったケースです。よくある原因:

- `$(...)` 等の合成構文 / pipeline が literal matcher をすり抜ける
- static matcher の無い MCP tool
- ユーザーが allow パターンを最も単純な呼び出しだけに絞り、それ以外を hook に流す方針

→ `settings_permissions.allow` を whitelist 要件として扱うと hook の通常動作が壊れます。ccgate はあくまでユーザー嗜好のヒントとしてのみ使い、`settings_permissions.allow` に存在しないリクエストでも LLM が allow できる設計です。

## Claude 固有の HookInput / state リファレンス

| 観点                              | 値                                                                                                                                       |
|-----------------------------------|------------------------------------------------------------------------------------------------------------------------------------------|
| Tool surface                      | `Bash`, `Read`, `Write`, `Edit`, `MultiEdit`, `Glob`, `Grep`, MCP, ユーザー操作 tool (`ExitPlanMode`, `AskUserQuestion`)                  |
| `permission_mode` の値            | `default` / `acceptEdits` / `plan` / `bypassPermissions` / `dontAsk`。`plan` は system prompt を切替、`bypassPermissions` / `dontAsk` は fallthrough |
| `transcript_path`                 | ユーザーの発言と Claude の tool 呼び出しを読む。`include_recent_transcript_in_prompt: false` で省略 (上の「会話の使われ方」参照) |
| `settings_permissions`            | hint として LLM に渡す (上の「`settings.json` パターンが whitelist 要件ではない理由」参照)                                                |
| `permission_suggestions`          | そのまま LLM に転送                                                                                                                       |
| State path                        | `$XDG_STATE_HOME/ccgate/claude/` (未設定なら `~/.local/state/ccgate/claude/`)                                                              |
| Project-local config              | `{repo_root}/.claude/ccgate.local.jsonnet` (Git 未追跡のみ)                                                                                |

## 制約

- **Plan mode は prompt-only**: `permission_mode == "plan"` では (a) 実装系 write を拒絶する判定と (b) 明示的な allow guidance なしの read-only クエリ許可の両方を、LLM とシステムプロンプトの指示文に委ねている。どちらの方向にも誤判定の余地あり
- **embedded default の特定ルールだけを部分削除する手段なし**: layer は list を **完全置換** (`allow: [...]`) するか **末尾追加** (`append_allow: [...]`) するかのどちらかで、embedded の中の 1 ルールだけ消したい場合は残り全部を `allow:` / `deny:` に書き直すしかない
- **`settings.json` の deny パターンに対する deterministic short-circuit なし**: ccgate はすべての Claude Code PermissionRequest を LLM に通す。literal な `settings.json` deny match で ccgate を early exit する経路はない
