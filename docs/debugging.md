# ccgate -- Finding out why

Three commands show what the hook did and why. They exist for each AI tool: replace `claude` with `codex` or `devin`. All of them print JSON with `--json`.

## Check the setup

```bash
ccgate claude check
```

It looks for the hook in the settings files, loads the config, counts the recent runs, and sends one harmless request (`git status`) to the LLM. If a step fails, it says what to do next and exits with `1`.

## Look at one request

```bash
ccgate claude log                  # the latest 20 requests
ccgate claude log --only deny      # allow, deny, ask, or error
ccgate claude log 7255426d         # one request in detail
```

When ccgate denies a request, the message to the AI tool ends with the command that shows the details, so the agent can look up the reason itself. The details have the reason, the words the LLM took as your request, and what you had said by then.

The requests come from the metrics file, so there are none with `metrics_disabled: true`. What you had said is read from the AI tool's transcript, for Claude Code only, and is gone once the transcript is deleted.

## Try other rules on it

```bash
cp ~/.claude/ccgate.jsonnet /tmp/try.jsonnet     # then edit the copy
ccgate claude log 7255426d --input | ccgate claude --dry-run --config /tmp/try.jsonnet
```

`--input` prints the request as the hook got it. `--dry-run` judges the request on stdin and prints the outcome. It answers nothing and records nothing. `--config` is used in place of the global config. The project-local config still applies.

Messages you sent after the original request do not count, so the outcome shows what the rules would have done at that time. The LLM does not always decide the same way, so run it a few times before you rely on the result.

If the transcript no longer has the request, `--input` uses what the metrics file recorded and says so. It fails when the record has only part of the input.
