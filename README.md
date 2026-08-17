# constbot

A serverless Telegram channel admin "bot" — a single-binary Go CLI operated by an LLM agent.

No daemon, no webhooks, no hosting. Every command is one Bot API call. The idea: a broadcast
channel doesn't need to *receive* anything, so the "bot" reduces to a CLI — and the operator is
an AI agent (Claude Code) running in your terminal. You say *"post this"*, the agent drafts,
you approve, it publishes. The channel [@const_projects](https://t.me/const_projects) is run
exactly this way, including the posts about this very tool.

## Why not an existing tool

- Send-only CLIs (telegram-send, telegram.sh, apprise…) can't edit, delete, or pin, and keep
  no state.
- The Bot API **cannot read channel history**, so editing yesterday's post requires remembering
  its `message_id` yourself. constbot keeps an append-only journal (`data/journal.jsonl`) of
  everything it does — the agent's external memory.
- MTProto-based tools and MCP servers want your *user account* session; constbot needs only a
  bot token scoped to one channel. A single file of stdlib Go, zero dependencies.

## Quickstart

1. Create a bot with [@BotFather](https://t.me/BotFather), make it an **admin of your channel**
   (post/edit/delete/pin rights).
2. Configure and build:

```sh
git clone https://github.com/kotigor/constbot && cd constbot
cat > .env << 'EOF'
CONST_BOT_TOKEN=123456:your-token-here
CONST_CHANNEL=@your_channel
EOF
chmod 600 .env
go build -o bin/constbot .
bin/constbot info   # sanity check: bot, channel, subscriber count
```

## Usage

```sh
bin/constbot post "text with <b>HTML</b>"        # publish; prints message_id + t.me link
bin/constbot post - < drafts/post.html            # multiline text via stdin
bin/constbot post --photo pic.png "caption"       # media: --photo | --video | --doc
bin/constbot post --silent --pin "..."            # no notification; pin after posting
bin/constbot edit 42 "fixed text"                 # text-vs-caption resolved via the journal
bin/constbot delete 42
bin/constbot pin 42  /  unpin 42  /  unpin all
bin/constbot history 20                           # what has been posted, from the journal
bin/constbot raw <method> '<json>'                # escape hatch: any Bot API method
```

Rules the CLI enforces (they exist because the operator is an LLM in a shell): flags strictly
*before* the text, text as *one* argument or stdin, leading-dash text via stdin or `--`.
Limits (4096/1024 UTF-16 units) are checked locally on the *visible* text, HTML tags excluded.

## Design notes

- **Journal is sacred.** `data/journal.jsonl` is the only mapping of message_id → content;
  message-mutating `raw` calls (send*/edit*/delete*/pin*/forward*/copy*) are journaled
  automatically, and a network failure mid-send leaves an explicit "unconfirmed" entry
  instead of silently losing a post.
- **Agent ergonomics.** Error messages state what to do next (flood-wait says how long to wait;
  a typo'd file path won't be silently sent as a `file_id`), because the next reader is an LLM
  session with no memory of this one.
- **Claude skill included.** `.claude/skills/constbot/SKILL.md` teaches Claude Code how to
  operate the CLI — clone the repo, open Claude in it, and ask it to post something.
- **Cloud Bot API by default.** `CONST_API_ROOT` lets you point at a self-hosted
  [telegram-bot-api](https://github.com/tdlib/telegram-bot-api) server if you need >50 MB
  uploads (mind the cloud `logOut` dance when switching).
- Token never leaves `.env`: it is redacted from error output (Go's `url.Error` loves to print
  full URLs).

## License

MIT
