# ccgate -- 判定の理由を調べる

hook の判定とその理由は 3 つのコマンドで調べられます。Codex CLI と Devin では、`claude` を `codex` や `devin` に読み替えます。どのコマンドも `--json` を付けると JSON を出力します。

## 設定を確認する

```bash
ccgate claude check
```

hook の登録、config の読み込み、最近の実行回数を調べ、害のないリクエスト (`git status`) を 1 回 LLM に送ります。失敗した項目があれば、次にすることを表示して `1` で終了します。

## 1 件の判定を見る

```bash
ccgate claude log                  # 直近 20 件
ccgate claude log --only deny      # allow / deny / ask / error
ccgate claude log 7255426d         # 1 件の詳細
```

ccgate が拒否すると、AI ツールへのメッセージの最後に詳細を表示するコマンドが付くので、agent が自分で理由を調べられます。詳細で分かるのは、判定の理由、LLM が依頼とみなした発言、その時点までのユーザーの発言です。

記録はメトリクスのファイルから読むため、`metrics_disabled: true` のときは何も表示されません。ユーザーの発言は AI ツールの transcript から読みます。表示できるのは Claude Code だけで、transcript が削除されると見られなくなります。

## 別のルールで試す

```bash
cp ~/.claude/ccgate.jsonnet /tmp/try.jsonnet     # コピーを編集する
ccgate claude log 7255426d --input | ccgate claude --dry-run --config /tmp/try.jsonnet
```

`--input` は hook が受け取ったリクエストを出力します。`--dry-run` は stdin のリクエストを判定して結果を表示するだけで、AI ツールへの応答も記録もしません。`--config` のファイルはグローバル設定の代わりに使われ、プロジェクトローカル設定はそのまま適用されます。

元のリクエストより後の発言は判定に使いません。そのため、そのルールなら当時どう判定されたかが分かります。LLM の判定は毎回同じとは限らないので、結果を信頼する前に何度か実行します。

transcript にリクエストが残っていない場合、`--input` はメトリクスの記録を使い、そのことを表示します。記録に入力の一部しか残っていない場合は失敗します。
