---
name: constbot
description: Operate a Telegram channel through the constbot CLI — publish, edit, delete, and pin posts, and keep the local journal consistent. Use whenever the user asks to post something to the channel, fix or remove a published post, or check what has been posted.
---

# Operating a Telegram channel with constbot

constbot is a single-binary Go CLI in this repo. There is no daemon: every command is one
Telegram Bot API call, and **you are the bot's operator** — the user tells you what to publish,
you run the CLI.

## Setup (once per machine)

1. `.env` in the repo root (chmod 600, gitignored):
   - `CONST_BOT_TOKEN` — bot token from @BotFather; the bot must be an admin of the channel.
   - `CONST_CHANNEL` — target channel, e.g. `@my_channel` or `-100…` id.
   - `CONST_API_ROOT` — optional, defaults to `https://api.telegram.org`.
2. Build: `go build -o bin/constbot .` (rebuild after any change to `main.go`).

## The journal — the one invariant that matters

The Bot API **cannot read channel history**. `data/journal.jsonl` is the only record of which
message_id contains what, and editing or deleting an old post is impossible without it.

- The journal is **append-only**: never delete it or edit existing lines. Reading it directly
  (`grep` over `data/journal.jsonl`) is fine and is the way to find an old post by its text;
  `history N` shows the last N entries.
- Do everything through constbot commands — they journal themselves. `raw` auto-journals
  methods whose name starts with `send`/`edit`/`delete`/`pin`/`unpin`/`forward`/`copy`/`stop`;
  after any other mutating method, append an entry yourself.
- If something was done outside the CLI (e.g. by hand in the Telegram app), append a matching
  JSONL line manually.
- An entry marked `НЕ ПОДТВЕРЖДЁН` means a network error struck mid-send. Check the channel
  visually (the message link looks like `t.me/<channel>/<message_id>` — that's where the id
  comes from). If the post made it, append a normal `post` entry with the real message_id;
  if it didn't, append a note entry saying so, then retry. Don't edit the unconfirmed line.

## Commands

```sh
bin/constbot post "text with <b>HTML</b>"        # publish; prints message_id + link
bin/constbot post - < drafts/post.html            # multiline text — always via stdin
bin/constbot post --photo pic.png "caption"       # media: --photo | --video | --doc (file, URL, or file_id)
bin/constbot post --silent --pin "..."            # no subscriber notification; pin after posting
bin/constbot edit 42 - < drafts/fix.html          # edit a post; for media posts this edits the caption
                                                  # (text-vs-caption and plain/preview come from the journal)
bin/constbot delete 42
bin/constbot pin 42  /  unpin 42  /  unpin all
bin/constbot info                                 # bot, channel, subscriber count, journal path
bin/constbot history 20                           # last N journal entries
bin/constbot raw <method> '<json>'                # escape hatch: any Bot API method
```

`raw` does **not** substitute the channel automatically — always pass `chat_id` explicitly in
the JSON. It performs no limit or parse_mode handling either; you own the full request.

## Argument rules (the CLI enforces these)

- Flags go **before** the text; anything after the first positional argument is not parsed as a flag.
- Text is **one** argument (quoted) or stdin. Multiline text: write it to a draft file and pipe it.
- Text starting with `-` (bullet lists): use stdin, or put it after a `--` separator.
- A lone `-` as the text argument is the stdin marker, not text.

## Formatting and limits

- Posts are HTML parse mode: `<b> <i> <u> <s> <a href> <code> <pre> <blockquote> <tg-spoiler>`.
  Escape literal `<`, `>`, `&` as `&lt; &gt; &amp;`. `--plain` disables parsing.
- Link previews are off by default; `--preview` enables them.
- Limits (4096 for text, 1024 for captions, UTF-16 units of *visible* text, tags excluded)
  are checked locally before sending.

## Operator etiquette

- Draft first: save the post under `drafts/`, show it to the user, publish only after approval —
  unless they explicitly said to post right away. Publishing notifies subscribers instantly.
- When unsure, prefer `--silent`; a wrong loud post cannot be un-notified.
- On a flood-wait error the CLI says how many seconds to wait — wait, then retry the same command.
- On a network error during `post`, treat the post as possibly published (see the journal note above).
