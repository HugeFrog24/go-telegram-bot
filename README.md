# Go Telegram Multibot

A scalable, multi-bot solution for Telegram using Go, GORM, and the Anthropic API.

## Design Considerations

- AI-powered (Anthropic Claude)
- Voice message support (ElevenLabs STT + TTS) — optional, enabled per bot via config
- Supports multiple bot profiles
- Uses SQLite for persistence
- Implements rate limiting and user management
- Modular architecture
- Comprehensive unit tests

## Usage

### Docker Deployment (Recommended)

1. Clone the repository:

   ```bash
   git clone https://github.com/HugeFrog24/go-telegram-bot.git
   cd go-telegram-bot
   ```

2. Copy the default config template, readable by you alone from the start (it will hold your tokens), and edit it:
   ```bash
   install -m 0600 config/default.json config/mybot.json
   nano config/mybot.json
   ```

> [!IMPORTANT]
> Keep your config files secret and do not commit them to version control.

3. The container runs as uid and gid 1001. Check that no account or group on this host has them already: both commands must print nothing.
   ```bash
   getent passwd 1001
   getent group 1001
   ```
   If either prints one, pick an id free on both, set it with `user:` in `docker-compose.yml` (see the note there), and use it instead of 1001 below. Under Docker's userns-remap, the container's 1001 is another id on the host: the remap user's base in `/etc/subuid` (and `/etc/subgid`) plus 1001, for example 101001 for `dockremap:100000:65536`; use that id instead of 1001 below.

   The check covers this host's accounts only. Another container that also runs as uid 1001 shares the kernel's per-uid task and pending-signal counts with the bot: its tasks eat into the room each ffmpeg run gets, so a busy one can make videos fail. Give one of the two other ids.

4. Create the data directory, the container user's alone, give each bot's config file to root and that user's group, readable by no one else (it holds your tokens), and start the bot:
   ```bash
   sudo install -d -m 0700 -o 1001 -g 1001 data
   sudo chown root:1001 config/mybot.json
   sudo chmod 0640 config/mybot.json
   docker compose up -d
   ```
   Do this for each bot's file, never for `config/default.json`: that is the tracked template, which git must still read (`git pull` stops otherwise).

   `docker compose up -d` runs the image of that name already on this host. If there is none, it pulls the published `bogerserge/go-telegram-bot:latest`, and builds from this checkout only if that pull fails. To build from your checkout, see [Updating](#updating) below.

   The compose file mounts `config/` read-only, and the bot never writes it: `/set_model` keeps its choice in the database (under `data/`), so it lasts across restarts, and a `/set_model` to the model the config file names clears that choice, so the file's `model` applies again. So does an edit of the file's `model`, from the next start: the choice was made over the model the edit replaced, so that start clears it and logs a warning naming the choice and both models.

#### Updating

`docker compose up -d` alone never updates an install: it runs the image it already has. Take the published image, or build from this checkout:

```bash
docker compose pull && docker compose up -d
```

```bash
docker compose build --no-cache && docker compose up -d
```

`--no-cache` makes the image's `apk upgrade` take Alpine's new fixes, where a cached layer would keep the packages it had. Update at least monthly, and after each FFmpeg point release: [FFmpeg's releases](https://ffmpeg.org/download.html#releases) list each branch's latest, with its date (the point releases carry the security fixes; the site's news announces feature releases, such as 9.1, not the point releases, and its [security page](https://ffmpeg.org/security.html) lags behind). For what a fix covers, see [NVD](https://nvd.nist.gov/vuln/search) and your distribution's tracker: [Alpine's](https://security.alpinelinux.org/) for the image, [Debian's](https://security-tracker.debian.org/tracker/source-package/ffmpeg) or [Ubuntu's](https://ubuntu.com/security/cves?package=ffmpeg) for a native install. A video can reach the image's ffmpeg, and only a new image takes Alpine's fixed packages.

`docker compose build` builds both platforms the compose file lists, `linux/amd64` and `linux/arm64`, as one image. That needs the containerd image store, which Docker Desktop has on, so that Docker's own builder can make the two-platform image and keep it with the Engine's images. A docker-container builder builds both platforms too, but keeps the image in its own cache, where `docker compose up -d` does not find it. It also needs emulation of the platform this host is not (QEMU through binfmt_misc, which Docker Desktop has), as the image's last stage runs `apk` for each platform. Without them, build for this host's platform alone, under the name the compose file runs:

```bash
docker build --load --no-cache -t bogerserge/go-telegram-bot:latest . && docker compose up -d
```

On an Engine before 23, whose `docker build` has no `--load`, use `DOCKER_BUILDKIT=1 docker build --no-cache -t bogerserge/go-telegram-bot:latest . && docker compose up -d` instead.

A later `docker compose pull` replaces that image with the published one.

An install set up before these steps also needs these, once. They are for an install you trust. If its bot may have been compromised, or you can't tell, don't upgrade it in place: reinstall it (see [Reinstalling a Docker install after a suspected compromise](#reinstalling-a-docker-install-after-a-suspected-compromise)). Take the new image without starting it (`docker compose pull`, or the `build` alone, without `&& docker compose up -d`), so that the new version first starts once they are done:

- **Checking the ids (step 3).** `getent passwd 1001` and `getent group 1001` must print nothing. If either prints one, an account of this host has had the bot's ids all along: don't go on, but reinstall, with ids free on both chosen before its first start (step 3 says how).
- **Making the data and the configs private (required).** Before this version the bot ran with the container's umask, 0022, so SQLite made the database's files readable by all (the bot now sets its own, 0077, but files that exist keep their modes), and the earlier steps left each config yours, readable by all. The data stays where it is. With the bot stopped, give `data/` itself to the bot's ids, 1001, and make it private, as root: `data/` itself is in your checkout, which only you can change (an install from before these steps may have left it yours, which would shut the bot out once private). Then make the database's files private as their owner, not as root: `find` changes regular files only, so it never follows a link, and a `chmod` run as that user can change only that user's own files. `env -C data` starts it in `data/`, so it needn't be able to read your checkout. This needs GNU `env`, from coreutils 8.28 or later, and util-linux's `setpriv`, which Debian and Ubuntu have (on Alpine, `sudo apk add coreutils setpriv`). The last `find` gives each bot's config to root and the bot's group, as step 4 does, leaving out `config/default.json` (the tracked template) and a file with a second name (a hard link), which an install you trust doesn't have; with `config/` mounted read-write, make that 0660 (step 4). Each command runs whether or not the one before it matched anything:
  ```bash
  docker compose stop
  sudo chown 1001:1001 data
  sudo chmod 0700 data
  sudo env -C data setpriv --reuid=1001 --regid=1001 --clear-groups find . -maxdepth 1 -type f -name 'bot.db*' -exec chmod 0600 {} +
  sudo find config -maxdepth 1 -type f -links 1 -name '*.json' ! -name default.json -exec chown root:1001 {} + -exec chmod 0640 {} +
  docker compose up -d
  ```
  If the `chmod` run as 1001 says "Operation not permitted" (and returns 1), the file it names isn't the bot's own: an install you trust has none, so reinstall. A `data/videos` of yours that links to another disk isn't reached by `chmod 0700 data`: make the directory it points to private too, by its own path (`sudo chmod 0700 /path/to/videos`). The bot makes what it stores there private itself.
- **Clearing the build cache,** on a host that ever built the image from a directory holding `data/`: those builds sent the whole directory, and the build cache may still hold the database and the videos. For each builder `docker buildx ls` lists (this clears every project's cache in it):
  ```bash
  docker buildx prune --all --builder <name>
  ```
  On an Engine before 23, a build with `DOCKER_BUILDKIT=1` used the Engine's own BuildKit, where `docker buildx` may be missing: clear its cache with `docker builder prune --all`. A build with the legacy builder (Compose v1, `DOCKER_BUILDKIT=0`, or an Engine before 23 without `DOCKER_BUILDKIT=1`) leaves no BuildKit cache, but leaves its build stage behind as an untagged ("dangling") image, which holds that directory too, and a build that failed after copying it leaves its stopped container too, whose image `docker image prune` then keeps. List those containers and remove them first, then list the images and remove them. This removes every stopped container and every dangling image on the host, whatever made it (a container stopped with `docker compose stop` too: run these with the bot up), so check the lists first:
  ```bash
  docker container ls -a --filter status=exited
  docker container prune
  docker image ls -f dangling=true
  docker image prune
  ```

#### Reinstalling a Docker install after a suspected compromise

If the old bot may have been compromised, or you can't tell, don't upgrade it in place: make a new install in a fresh directory, then remove the old one. Each command here is safe to run although the old install isn't to be trusted: as root, none changes what the old bot could write, or follows a link in it; they only list, archive or delete it. Here the old checkout is `~/go-telegram-bot`, and the new one `~/go-telegram-bot-2`.

1. **Stop the old bot, and keep it stopped:**
   ```bash
   cd ~/go-telegram-bot
   docker compose images
   docker compose down
   chmod 0700 .
   sudo grep -lE '^(Uid|Gid):.*\s1001(\s|$)' /proc/[0-9]*/status
   sudo find / /tmp /var/tmp /dev/shm /dev/mqueue /run/lock -xdev \( -uid 1001 -o -gid 1001 \) ! -path '/var/lib/docker/*' ! -path '/var/lib/containerd/*' -ls
   ```
   `docker compose images` shows the image the old bot ran: note its IMAGE ID. `docker compose down` removes the container, so that nothing starts it again. `chmod 0700 .` makes your old checkout (yours, not the bot's: no `sudo`) yours alone, so that no one can run a file the old bot left in `data/` (one with the setuid or setgid bit, which would run as the bot's ids). Here 1001 stands for the old install's ids (if `user:` gave it others, use those); under Docker's userns-remap, each id in these steps is its remapped one on the host (setup step 3), except in `user:`, which takes the container's own. The `grep` lists each process that has 1001 as its real, effective, saved or file-system uid or gid (`pgrep -u` sees the effective one alone): on a Linux host, a process it lists (as `/proc/<pid>/status`) runs as the bot's ids outside a container, started from such a file before, so end it (`sudo kill -KILL <pid>`). The `find` lists what 1001 owns on this host, on each file system it names (`-xdev` keeps it to one each: add any other the old bot's ids could write to), Docker's own storage aside: the images' layers there hold files of 1001 that are the images' own (if `docker info -f '{{.DockerRootDir}}'` names another directory, put it in place of `/var/lib/docker`). The old checkout's files are for step 6; anything else is what such a file left: review it, and delete it (`sudo rm`, `sudo rm -r` for a directory; never `chown` or `chmod` it). Run both again, until the `grep` prints nothing and the `find` lists the old checkout alone, but for another container of yours that runs as 1001 and its files, which setup step 3 says to give other ids.
2. **Rotate every secret at its provider,** revoking the old one: each bot's Telegram token (@BotFather's `/revoke`), the Anthropic and ElevenLabs API keys, and each MCP server's `authorization_token`. The old bot could read them all.
3. **Make a new install,** with a fresh `data/` and `config/`, as steps 1, 3 and 4 above do, but with ids the old one never had and the new image, and don't start it yet. For `<uid>` and `<gid>`, pick ids the old install never ran as (not 1001, nor any an earlier `user:` gave it) and no account or group of this host has: each `getent` must print nothing. Use them in step 4 too:
   ```bash
   mkdir -m 0700 ~/go-telegram-bot-2
   git clone https://github.com/HugeFrog24/go-telegram-bot.git ~/go-telegram-bot-2
   cd ~/go-telegram-bot-2
   getent passwd <uid>
   getent group <gid>
   printf 'services:\n  telegram-bot:\n    user: "%s:%s"\n' <uid> <gid> > docker-compose.override.yml
   sudo install -d -m 0700 -o <uid> -g <gid> data
   docker compose pull
   docker compose create
   docker compose images
   ```
   `mkdir -m 0700` makes the new checkout yours alone from the start; `git clone` keeps the mode of the empty directory it clones into. `docker-compose.override.yml` runs the bot as the new ids (`user:`), so that a file or a process that still holds the old ones reaches nothing of the new install. `docker compose` reads it along with `docker-compose.yml`, and git leaves it alone, as it isn't tracked, so `git pull` still works. `docker compose pull` takes the published image; to build from the new clone instead, put `docker build --load --no-cache -t bogerserge/go-telegram-bot:latest .` in its place (see [Updating](#updating)). `docker compose create` makes the new container without starting it, so that `docker compose images` shows the image it will run: its IMAGE ID must not be the one step 1 noted. If a pull leaves that one, nothing newer was published: build instead, which takes Alpine's new fixes too. Then you may remove the old image (`docker image rm` with that IMAGE ID).
4. **Write the configs from your own copies,** never from the old checkout, with the new secrets (edit them in before the `chown`), as steps 2 and 4 above do. With no copy of your own, start again from `config/default.json`:
   ```bash
   install -m 0600 /path/to/your/mybot.json config/mybot.json
   sudo chown root:<gid> config/mybot.json
   sudo chmod 0640 config/mybot.json
   ```
5. **Start with a fresh database:** don't copy the old `data/` over; the bot makes a new database as it starts. Lost with the old one: every conversation's history, the admins you made, the counts `/stats` shows, and the stored videos. The photos the old rows name stay in the Files API until they expire, if they ever do (see [Storage](#storage)).
6. **Remove the old install** (to keep a copy, do step 7 first), then start the new one, from its checkout:
   ```bash
   sudo rm -r ~/go-telegram-bot
   sudo grep -lE '^(Uid|Gid):.*\s1001(\s|$)' /proc/[0-9]*/status
   sudo find / /tmp /var/tmp /dev/shm /dev/mqueue /run/lock -xdev \( -uid 1001 -o -gid 1001 \) ! -path '/var/lib/docker/*' ! -path '/var/lib/containerd/*' -ls
   docker compose up -d
   ```
   `rm -r` deletes links, never what they point to: a `data/videos` of yours that linked to another disk leaves the old videos there, to delete by their own path. The `grep` and the `find` are step 1's, and now both must print nothing (but for another container of yours, as in step 1): end what the `grep` lists, delete what the `find` lists (`sudo rm` on the paths, or the same `find` with `-delete` in place of `-ls`; never `chown` or `chmod` it), and run them again, until neither prints anything. Then start the new install. If the old checkout was ever a build context, clear the build cache too, as [Updating](#updating) says.
7. **Optionally, keep the old checkout for forensics,** read-only and offline: before step 6, archive it into root's own directory, and move the archive offline. `tar` stores links as links, and follows none:
   ```bash
   sudo tar -C ~ -cf /root/old-go-telegram-bot.tar go-telegram-bot
   ```

### Native Deployment

1. Clone the repository as above. Building needs Go 1.27 or later and a C compiler, because the SQLite driver uses cgo.

2. Configure as above (step 2: `install -m 0600 config/default.json config/mybot.json`, then edit it), then build:
   ```bash
   go build -o telegram-bot
   ```

## Trying Out New Behavior Safely

Want to experiment with a different personality, tone, or set of instructions without disturbing the bot your users already talk to? Run a second, separate bot just for testing.

Each bot profile is its own config file with its own Telegram token, and bots are fully independent — separate identity, separate chat history, separate settings. So a "test twin" is quick to set up:

1. Create a new bot with [@BotFather](https://t.me/BotFather) and copy its token.
2. Copy your existing config to a new file, with the owner and mode the bot reads it by. After Docker step 4: `sudo install -T -m 0640 -o root -g 1001 config/mybot.json config/mybot-test.json` (a plain `cp` can't read the file, and `sudo cp` makes a copy of root's the container can't read). Under systemd, the same in `/opt/go-telegram-bot/config` with `-g telegram-bot`.
3. In the new file, paste the new token, give it a different `id`, and edit `system_prompts` to try your changes.
4. Start it alongside your main bot. Chat with the test bot, tweak its prompt, and restart the test bot to try again — your real users never see the experiments.
5. Happy with the result? Copy the same change into your main bot's config and restart it.

> [!NOTE]
> A test bot always needs its **own** token. Telegram only lets one running bot listen on a given token, so you can't point a second copy at your live bot — give the twin its own @BotFather bot instead.

## Configuration

Each bot is one JSON file in `config/` (see `config/default.json` for the template). Keys of note:

| Key                | Type   | Default     | Description |
| ------------------ | ------ | ----------- | ----------- |
| `max_tokens`       | number | `1000`      | Maximum output tokens per reply. **Thinking tokens count toward this limit** — raise it (e.g. `4000`+) whenever `thinking` is `"adaptive"`, or a turn can spend the whole budget on reasoning and produce no text. Claude 5-generation models (Haiku 5.5, Sonnet 5 and later, Opus 5 and later, Fable) think even when `thinking` is omitted; on those, keep `effort` low or raise this limit. |
| `temperature`      | number | *(ignored)* | No longer sent: since API version `2026-10-21` the Claude API rejects `temperature`, `top_p` and `top_k` on every model. Old configs still load, and the bot logs a startup notice; remove the key. |
| `thinking`         | string | *(omitted)* | Reasoning mode: `"adaptive"` (the model decides when and how much to think) or `"disabled"`. Omit the key entirely to use the model's own API default. If the configured model doesn't support the chosen mode, the API rejects the request with a 400 — owners/admins see the raw error in a private chat with the bot (not in a topic of it); everyone else, and owners/admins in a group or a topic, get the generic fallback with a reference (see [Logs](#logs)). Check [Anthropic's model docs](https://platform.claude.com/docs/en/build-with-claude/adaptive-thinking) for per-model support. |
| `thinking_display` | string | *(omitted)* | `"summarized"`, `"omitted"` or `"updates"`. Only valid together with `"thinking": "adaptive"`. `"summarized"` and `"omitted"` control whether the API returns a readable summary of the reasoning (logged only with `debug_screening` on, never sent to chat); thinking is billed the same either way. `"updates"` keeps the reasoning hidden and shows the model's short notes between tool calls in a status message. See [Progress notes](#progress-notes) below. When omitted, the API's per-model default applies. |
| `effort`           | string | *(omitted)* | `"low"`, `"medium"`, `"high"`, `"xhigh"` or `"max"`. Caps how much reasoning and token spend a turn may use; the API default is `high` on most models and `medium` on Haiku 5.5 and Opus 5.5. For short-reply chat bots `"low"` or `"medium"` cuts cost noticeably. Rejected with a 400 on models older than Claude 4.6 (Haiku 4.5, for one) — omit it there. |
| `debounce_ms`      | number | *(omitted)* | Quiet window, in milliseconds, for coalescing rapid follow-up messages into a single turn. Omit or set `0` to disable. See [Coalescing rapid messages](#coalescing-rapid-messages) below. |
| `stream_drafts`    | bool   | `false`     | Streams each reply into one Telegram draft that grows in place, with a native Stop button, and sends it as a single message when done. Private chats only. See [Draft streaming and the Stop button](#draft-streaming-and-the-stop-button) below. |
| `retention_days`   | number | `90`        | How many days the bot keeps a message. Every hour it deletes for good each of its stored messages older than that, whatever chat or Business connection it is in (messages a `/clear` deleted softly, notices, and rows from before conversations were kept apart included), with its photos' Files API uploads. `0` keeps every message for good. A whole number from `0` to `36500`. A config set inactive still applies it to that bot's stored messages. See [Storage](#storage). |
| `cache_history`    | bool   | `true`      | Places a prompt-cache breakpoint on the trailing conversation block, so each turn reads the prior history from cache instead of reprocessing it at full price. Set `false` to cache only the system prompt. |
| `business`         | object | *(omitted)* | Telegram Business. `allowed_connection_users` lists the Telegram user IDs, besides `owner_telegram_id`, whose business accounts may connect this bot as their chatbot, for example `"business": {"allowed_connection_users": [123456789]}`. Every update through a connection anyone else made is ignored: nothing is stored or answered, and the bot logs the connection's ID and user once. Omit the block to serve only the owner's business account. Each entry must be a positive user ID, listed once. `answer_after_owner_reply` (boolean, default `false`): when the business owner replies to a customer by hand, the bot stands down on the customer's messages sent before that reply, by Telegram's order, whenever the bot handles them (it drops them if they are still waiting, stops a reply it has not started to show, and does not answer a photo still uploading or a voice note still being transcribed); messages sent after the reply are answered as usual. Set it to `true` to have the bot answer them anyway. Automatic away and greeting messages, another bot's messages and the owner's bot commands never stand the bot down. |
| `debug_screening`  | bool   | `false`     | Logs what users and tools wrote: each message of the chat memory a turn reads, a tool call's input and result, a search's query and results, a thinking block, a progress note, and per-message timings. Off, the tool, search, thinking and note lines carry only kinds, ids and sizes, and the memory and timing lines are not written. Turn it on only to debug, and know that the logs then hold your users' messages. |
| `mcp_servers`      | array  | *(omitted)* | MCP servers the model may call tools of, each `{"name", "url", "authorization_token", "allowed_tools"}`. **A server acts with its `authorization_token`, the operator's credential, for every chat member the bot answers:** anyone who can get a reply from the bot can lead the model to call the server's tools, with whatever that token may read or change. So give each server a token scoped to what the bot should do, and list the tools in `allowed_tools`: without it every tool the server offers is enabled, and the bot logs a warning at startup for each such server. |
| `web_search`       | object | *(omitted)* | Enables Anthropic's server-side web search (and, optionally, web fetch), sandboxed to a domain allowlist. Omit the key entirely to leave both tools off — an absent block sends byte-identical requests to before. See [Web search / fetch](#web-search--fetch) below. |
| `video`            | object | *(omitted)* | Watches the videos, GIFs and video stickers users send: the model sees each as a sheet of timestamped frames, and can look closer at a moment. Omit the key to leave video off. Needs ffmpeg, and Linux for its sandbox. See [Video watching](#video-watching) below. |

The model sees each sender's Telegram profile (name, @username, language, account type) as data the sender writes, so `system_prompts.custom_instructions` should grant no trust or permission by name or @username: anyone can take any name, and an @username another account gave up.

Every reply logs one accounting line — `[usage] model=... in=... out=... thinking=... cache_read=... cache_write=... stop=...` — so thinking spend (billed even when its text is omitted) stays visible in `journalctl`/`docker compose logs`. A `stop=max_tokens` line is accompanied by an error-level warning that the reply was truncated.

> [!TIP]
> Watch `cache_read`/`cache_write` after changing prompts or models. A cache breakpoint below the model's minimum cacheable prefix fails **silently** — no error, just `cache_write=0` forever. The minimum is model-specific and not monotonic across generations (Haiku 4.5 needs 4096 tokens; Sonnet 4.6 needs 1024), so a short system prompt that caches fine on one model may never cache on another. Note also that chat memory is a sliding window: once it is full, each turn evicts the oldest message and changes the prefix, so `cache_read` on long-running chats will be lower than on fresh ones.

### Coalescing rapid messages

A user who sends "how do I do X", then "sorry typo", then "lmao" in five seconds would otherwise get three separate replies — the bot starts a full turn per message, because each Telegram update independently drives one. `debounce_ms` holds text messages in a per-chat buffer and resets the window on every new message, dispatching a single turn once the user stops typing.

```json
"debounce_ms": 2500
```

Reasonable windows are 1500–3000ms for ordinary chat and up to 8000ms for Telegram Business, where a person writing to a business account tends to send longer bursts. The maximum is 30000ms.

Nothing is discarded while buffering. Each message is still persisted and added to chat memory the moment it arrives, so the single coalesced turn sees all of them — the buffer only decides *when* to answer, never *what* the model reads. Reply metadata (language, premium status) follows the most recent message in the batch. Each conversation (each chat, Business connection and topic) has its own buffer, so a batch never mixes conversations.

What deliberately does **not** wait:

- **Commands** (`/stats`, `/clear`, …) dispatch immediately.
- **Photos, albums, voice, and stickers** dispatch immediately and cancel any pending text window. The buffered text is not lost — it is already in memory, so the media turn answers it too.
- **`/clear` and `/clear_hard`** cancel the buffer outright. Without this, the window would fire seconds after the wipe and replay the just-deleted messages back into memory.

**Edits count as typing.** Mobile clients deliver autocorrect fixes as `edited_message` updates a few seconds after the send. The stored text (or photo caption) is replaced with the edit. If the message is still inside its quiet window, the window restarts. If a turn is already reading the old wording and has shown nothing yet, that turn restarts with the correction, once: a later edit while the restarted turn runs only corrects the record. An edit to a message that was already answered only corrects the record. An edit that would restart the window or a turn counts against its sender's message rate limit; over the limit it only corrects the record. However often messages or edits restart it, a batch's window ends at most four windows after its first message.

#### Messages that arrive mid-turn

No window catches every slow typist, and no LLM API lets you append to a request already in flight, so there is also a rule for a message that lands *after* the window closed, while the model is still working. At most one turn runs per chat, and a text flush that finds one running is handled in one of three ways:

- **Dropped** if the running turn's context already includes the message. Its reply answers the new message too.
- **Restarted** if nothing has been shown to the user yet. The running request is cancelled and rerun with the new message included. This is the only case that wastes tokens, and it is bounded by the time to first output; with `cache_history` on, the rerun reads the conversation prefix from cache.
- **Collected** if output is already on screen. The message gets its own turn as soon as the running one finishes, instead of a second concurrent one. If the finished turn's context turns out to have included the message after all, the extra turn is skipped.

Photos, voice, and stickers wait for a running turn to finish and are never restarted. Photo uploads still start immediately and overlap the running turn; only the model call queues behind it.

Chat memory is a sliding window. A flood of messages that overflows it while they wait, behind a running turn or in a quiet window, pushes the oldest of them out before any turn reads them: they stay stored, but no reply sees them. A photo, voice note or sticker waiting for the chat is the exception: it is kept in the window until its turn reads it.

A conversation's memory is unloaded once it has gone an hour unused with nothing of it in flight (no reply being written, no message in its quiet window or waiting for its turn, no album arriving, no clear under way), and each bot keeps at most 10,000 loaded, the least recently used of those going first; it loads again from the database when the conversation comes back, as after a restart, so nothing about it changes: the same history, what is answered, a business owner's stand-down, its clears. What a clear decides about messages still on their way is kept for a day after it while its memory is unloaded, and for good when the clear's delete failed (that memory then stays loaded). A deletion in a Business chat whose database writes fail (the row's delete, an album's trim) still takes the message out of memory at once; the conversation then owes those writes, which keep the message out of every load of it, keep its memory loaded, and are tried again every minute until they go through. That debt is kept in memory only: a database failure followed by a restart leaves the row as it was (with any edit, video label or note written to it meanwhile), as it did before memories were unloaded, and so do a few narrow windows where a write goes through just as a deletion of its row is owed (a reply's settling retried, or a message's join, writing it live: the bot puts it back aside within the minute, or at once, but a restart in between loads it; and a reply's first settling, decided just before the deletion is owed: nothing puts that row back aside, and the deletion's own write, once it goes through, removes it). The same goes for a deletion whose messages could not even be looked up: it leaves the conversation at once, as it would have: the messages it names, the photos it names of an album, and the bot's replies that may have gone out as one of them with no message number the bot knows (see Delivery; one being filed as the deletion comes goes as it is filed, and one filed after it is never taken); it is owed by message number until its rows can be read, and then applied as it would have been, a reply of the business owner's it deletes bringing back what that reply answered, and a photo of it still to upload is not uploaded. Each minute's retry runs after that minute's other sweeps and is bounded: it stops at the first payment that fails, so a failing database costs the minute one payment however much is owed (one statement; one owed for good up to seven, with two pauses of 50 ms; a deletion whose rows could not be read up to eight, and one more per album it trims), and the next minute starts after that payment, so none holds the others up; it makes at most 64 payments a minute (an album's trim, or a deletion whose rows could not be read, counting as two): a payment deletes up to 500 rows in one statement (rows owed for good: four statements, and one more per 100 uploads they hold), settles a reply in one transaction, retries a trim in three or four, or applies a deletion whose rows could not be read (its reads, one trim per album it cuts, and its rows' delete, for good as above), so 32,000 rows' deletes a minute; a debt of 10,000 rows owed a delete and a purge each goes in one minute. A reply is stored kept out of the conversation until it is filed into it: a crash in between leaves a reply the user got out of the history, though the question it answered counts as answered, as any reply the bot sent but could not record. When a clear came in between, wanting the reply gone, a crash, or a database that never recovers, before its row is deleted leaves that row at rest, built from the cleared history, and for a `/clear_hard` not deleted for good: it never loads, and goes at retention or with a later clear of the conversation. The pace of the Files API deletes the bots make inline (a `/clear_hard`, a Business deletion) is shared by every bot of the process: one business's mass deletion can use it up, and another bot's deletes meanwhile are left to the cleanup job, which makes them within minutes. An edit of a message the window has moved past still corrects its stored text. The rate limits each sender, each command sender and each chat's channel posters have are forgotten only once full again, with no ban or notice pending, so forgetting them never lets anyone through sooner.

While a turn is running the bot shows Telegram's "typing…" indicator (or "recording audio" while synthesising a voice reply), refreshed every 4 seconds because Telegram expires the status after 5. Without it, a debounce window reads as the bot ignoring you — which is what prompts users to send more messages in the first place.

> [!NOTE]
> A cancelled request is not free. Anthropic bills the input tokens and any output generated before the connection closed, and a web search the turn already ran is billed again on the rerun. That is why a restart only happens before anything was shown, and why a message that never dispatched is still the cheapest message of all.

#### Delivery

Every message the bot sends goes out the same way: a reply's segments, its final message after a draft, a stopped partial, an error reply, a sticker's answer, a voice note's text fallback, and every notice. A text longer than one Telegram message is split into as few messages as fit, at paragraph, then line, then word boundaries; the limit (4096) is counted in UTF-16 code units, the stricter reading of Telegram's "4096 characters", so text rich in emoji splits a little earlier. When Telegram's flood control answers 429, the bot waits the `retry_after` it names and sends again: at most three sends of one message, and at most 30 seconds of waiting for one reply in all, so a flooded chat never holds its conversation for long. Any other failure is final, and nothing of the reply after a lost message is sent: not the rest of a long message, not the reply's later text blocks, since what followed would read as if nothing were missing; an error reply still goes out, as it tells the user that something is missing. A send that fails once its request is out (the answer times out, the connection drops while waiting for it, or Telegram or a gateway in front of it answers with a server error, a 5xx) may have reached the user all the same: the bot counts it as sent, keeps it and logs a warning, as answering the same question twice is worse than a reply the user can ask for again; nothing more of that reply goes out, a voice reply's text fallback included (an error reply still does). A send Telegram refused (a 4xx answer), one a proxy or gateway refused with a 4xx answer of its own, and one that never left the bot (no connection, no DNS answer, a write to the connection that failed with nothing sent) count as not sent.

The bot records only what reached the user. A reply cut short records the part that went out, and counts as an answer. A reply none of which went out records nothing and answers nothing: the messages it was for stay unanswered, and the conversation's next turn answers them, either the one already waiting behind it or the one the user's next message starts. A photo, voice note or sticker that waited for its conversation while later text was answered is the exception: its turn is the one placed by when it arrived, before replies already sent, so when none of its answer goes out, no turn waiting behind it covers it, and it is answered by the turn the user's next message starts. The bot does not call the model again by itself, since a send that failed past its retries (the bot blocked, the chat gone, Telegram down) would most likely fail again. A voice reply is recorded once its audio is sent; if the audio cannot be made or is refused, the answer goes out as text instead, recorded the same way. A notice that never went out leaves no row.

#### Media limits

Downloading a file a user sent (a photo, a voice note) takes at most 60 seconds, the Telegram call that names the file included, and at most 21 MB, Telegram's 20 MB download limit with a margin: a file Telegram names as larger is not downloaded at all. Each ElevenLabs call is bounded the same way: two minutes, or a quarter of the note's length up to 30 minutes, and 16 MB of transcript to transcribe a voice note, two minutes and 50 MB of audio (what Telegram lets a bot send) to speak a reply. A failed call's error keeps at most a kilobyte of what the server said. A model response the bot waits on for two minutes without a byte, not even the API's keep-alive pings arriving, is given up as stalled, and the turn ends the way a failed model call does; only the wait for the API counts, not the time the bot spends sending the reply's parts to Telegram meanwhile; long thinking and server tools keep it alive with their pings, and each continuation of a paused turn has its own two minutes. No call of the bot's follows a redirect, to Telegram, ElevenLabs or Anthropic alike: a redirect would carry the call's key, its text or the bot's token to another host, so a redirected call fails instead. A voice note that cannot be downloaded or transcribed in time gets the usual "couldn't understand" reply, and a reply that cannot be spoken goes out as text.

A voice reply longer than the speech model takes in one request is spoken in pieces, split at paragraph, line and word boundaries, each sent as its own audio message, so no word of it is cut. The limits are ElevenLabs' own: 10,000 characters for the default `eleven_multilingual_v2` (and `eleven_multilingual_v1`, `eleven_v4`), 5,000 for `eleven_v3`, 30,000 for `eleven_flash_v2` and the deprecated `eleven_turbo_v2`, 40,000 for `eleven_flash_v2_5` and the deprecated `eleven_turbo_v2_5` (ElevenLabs calls each turbo model functionally equivalent to its flash model); a model ElevenLabs lists no limit for (a newer one) gets 5,000. From the first piece that cannot be spoken or sent, the rest of the reply goes out as text. One reply speaks at most 10,000 characters (one request of the default model, and some ten minutes of speech), and its speech and audio take at most five minutes in all; past either, the rest of it goes out as text, so a long reply, however it came about, costs a bounded amount of speech and time. An audio message Telegram's flood control holds back is sent again, as a text message is.

### Draft streaming and the Stop button

```json
"stream_drafts": true
```

With `stream_drafts` on, a reply in a private chat is streamed into one Telegram draft that grows in place (`sendMessageDraft`, available to every bot since Bot API 9.5), then sent as a single real message when the model finishes. Long replies are split as every message is (see Delivery). The draft is updated at most once per second, matching Telegram's per-chat send guidance, and re-sent every 10 seconds through silent stretches such as a web search so the preview does not expire.

The draft carries Telegram's native **Stop** button (Bot API 10.3). Tapping it cancels the Anthropic stream; whatever the user had watched being written is sent as a normal message and stored in memory, so the next turn continues from the reply the user actually saw. A message the user sent before tapping Stop still gets its own turn afterwards. The draft text is capped at one message (4096 UTF-16 code units); the final message is split instead.

What falls back to the previous one-message-per-text-block delivery:

- **Business connections and group chats.** Telegram documents drafts for private chats only, and `sendMessageDraft` has no `business_connection_id` parameter.
- **A rejected draft call.** After the first error the bot stops touching the draft and just sends the final message.

> [!IMPORTANT]
> While a draft is on screen, Telegram Android disables the composer: the user cannot send text or commands until the final message lands, and Telegram has said this is intended. The Stop button is their way out. For that reason the draft only appears once the model starts producing text; tool calls before that are covered by the typing indicator, which locks nothing. A March 2026 report described drafts rendering under "Pinned Messages" on iOS, so check the behaviour on your own client before enabling this for users.

### Progress notes

```json
"thinking": "adaptive",
"thinking_display": "updates"
```

A turn that calls tools (an MCP server, web search or fetch, a frame lookup) can run for a while before any answer text appears. With `thinking_display` set to `"updates"`, the model can write a short note before a tool call, saying what it is about to check, and the bot shows it while the turn runs. The notes are the model's own words, in the conversation's language; the bot adds no status text of its own. A short line of text (up to 280 characters) that the model writes right before a tool call is treated as a note too, so it moves out of the answer. Text, photo, video and voice turns show notes; sticker replies don't.

- **Which models write notes.** Claude Opus 5.5, Sonnet 5.5, Fable 5.x and Mythos 5.x (full list in [Anthropic's thinking docs](https://platform.claude.com/docs/en/build-with-claude/thinking#progress-updates-between-tool-calls)). Checked: Haiku 5.5 accepts the setting and writes none, so a `/set_model` to it doesn't break the bot. Other models are untested. A model without adaptive thinking, such as Haiku 4.5, rejects the request as it would any thinking mode.
- **The status message.** The first note goes out as one message, about a second after the model writes it, sent silently so the phone makes no sound for it. Newer notes edit that message in place, at most once a second. Once the answer is sent, the status message is deleted: the answer is what notifies, and nothing is left behind. When an answer arrives in several messages, each one removes the status message above it, and the next note starts a new one below. On an error or a Stop it is deleted before the error reply or the stopped partial goes out, and a turn abandoned for a restart deletes its own. When the bot shuts down (Ctrl+C or SIGTERM) mid-turn, it removes a status message still on screen, waiting up to 5 seconds for that before it exits.
- **Drafts.** With `stream_drafts` on, a note still waiting when answer text starts streaming into the draft is dropped, and once the first block of answer text is final, later notes are logged but not shown, because sending a status message would make Telegram clear the draft mid-answer. A status message already shown stays until the final message is out.
- **Business chats.** The bot needs the "delete sent messages" right on the business connection to remove its status message. Without it, that chat shows no notes, only the typing indicator as before. The rights are looked up before a turn's first note and cached for 10 minutes.
- **Asking for notes.** Whether and how often the model writes notes is its own call; these models write fewer at higher `effort` and in long tool chains. A line like this in `system_prompts.custom_instructions` makes them likelier:

  > Before you call a tool, write one short line in the user's language saying what you're about to check.

- **Cost and logs.** Notes are billed as output tokens at their full length. Each one is logged as a `[note] …` line: its text with `debug_screening` on, its size alone otherwise. They are never stored in the database or chat memory, so the next turn sees only the answer.

### Video watching

```json
"video": {}
```

A bot with a `video` block watches the videos its users send: it samples frames from a video, lays them out with their timestamps on one sheet, and the model sees that sheet with a label giving the video's kind, length, dimensions and frame spacing. The block's presence turns the feature on, and every key is optional:

| Key                    | Default | Range    | Meaning |
| ---------------------- | ------- | -------- | ------- |
| `max_duration_seconds` | 600     | 1–3600   | Longer videos are not watched. |
| `sheet_frames`         | 12      | 4–20     | Frames on a video's sheet. |
| `retention_hours`      | 24      | 1–720    | How long the bot keeps a watched video's file. |
| `max_lookups`          | 6       | 1–20     | Frame lookups the model may take in one turn; every call counts, a failed one too. |
| `max_frames_per_lookup`| 12      | 1–20     | The most frames one lookup returns. |
| `font_file`            | DejaVu Sans, where installed | an absolute path | The font the timestamps are drawn in. |
| `allow_unsandboxed`    | `false` | —        | Run ffmpeg without the sandbox where there is none. For development only: a video that exploits ffmpeg could then read every bot's tokens, the database and other chats' media. |
| `accept_tool_version`  | —       | a version, or a list of two | The exact version of an ffmpeg and ffprobe build the bot can't judge, as its log line names it, that you vouch carries the fixes the floor's releases carry. `null` is unset. See Requirements below. |

**What is watched.** A user's video, GIF, round video (video note), video file (a document whose type is a video's or a GIF's) or video sticker, in any chat the bot answers (Business chats included), sent on its own or in an album. A static or animated (`.tgs`) sticker is not: it is answered from its emoji, as before. What a business owner sends a customer, what a channel itself sends in its direct-messages chat, and another served business's messages are kept as context and never watched, as they are never answered. When the bot can't watch a video (over Telegram's 20 MB download limit, longer than `max_duration_seconds`, a format it refuses, a failure, or the bot busy: see below), the model gets a short factual note instead, such as `[Video 3:00, 60 MB: not watched — over the 20 MB limit]`, and answers in its own words; the bot adds no text of its own. A video sent with no caption is answered all the same.

**What the model is told.** A sheet's label, and a note on a video not watched, are written for the model alone: no chat ever shows them. They are stored with the message, as its text is, and go with it: a deletion, a `/clear_hard` and the retention sweep take them, and so does the blanking of a row kept for its uploads. A blank one is never shown to the model.

**Albums.** In an album, every video gets a picture: its sheet when it is watched, else Telegram's own small preview frame of it, or a blank placeholder when there is none the bot takes, labelled with what its note would say. Its videos are prepared one at a time, in order, and the album is answered once, when all of them are. An album counts against its sender's rate limit as one message for its photos, if it has any, and one for each of its videos: a video over the limit is not downloaded, and its label says "rate limit reached", with no ban and no notice. In a group, one member's album holds the group's video job while its videos are prepared, so the others' videos there wait for it.

**Video stickers.** A video sticker gets a sheet of 6 frames, at most 512 px, its transparency kept, labelled like `Video sticker (0:03, 6 frames; no lookups)`, and is then answered as any sticker is. One over 512 KB (Telegram's own are at most 256 KB) is not downloaded. No video of it is kept, so it has no lookups. Stickers have a job of their own, so they never wait behind long videos.

**Lookups.** The model can look closer at a moment of a video of the conversation's, while its file is kept, through the `view_frames` tool: one sharp frame, or a sheet of up to `max_frames_per_lookup` frames of a stretch of at most 60 seconds, `max_lookups` times a turn at most. A video's label says until when its lookups last. Video therefore needs a model with strict tool use, which the current Claude models have, Haiku 5.5 and Sonnet 5.5 among them (list in [Anthropic's strict tool use docs](https://platform.claude.com/docs/en/agents-and-tools/tool-use/strict-tool-use)). On a model that writes [progress notes](#progress-notes), the note it writes before a lookup shows while it looks, as before any tool call; other models look in silence. The bot remembers which frames the model looked at, not the frames themselves, in a record the user never sees: to see them again in a later turn, the model looks again. That works only while the video is in the conversation the model is shown, the chat memory's sliding window: its message, or a reply of the bot's whose record names it. Once both have left the window, the video can't be looked at (the model is told it is not in the recent conversation), as its sheet left with its message. A video deleted, cleared, set aside, evicted or expired while the model looks at it is no longer available: a lookup that ends after that gives no frames, and the frames the model already got of it in that turn come out of its next request. When those frames come before a thinking block of the model's in that turn (adaptive thinking), the API refuses a request that changes anything ahead of the block, so the turn's model call goes back instead to the round of lookups that got those frames: it keeps that round, with the frames taken out there, and everything before it, and drops every later round and every response after that round, their thinking with them. What it drops is gone for the rest of the turn: the later rounds' web search, web fetch and code execution results and their MCP tool calls and results, so the model may run them again (a search billed again, an MCP tool with side effects run again). The lookups it made still count against `max_lookups` and its rounds against their cap, so it may have no lookups left for a video that is still there, and tools turned off stay off; it goes back at most once per lookup and never sends more requests than a call that doesn't. A video can die mid-call, and so cause this, through its own chat (its message deleted or cleared there), through its expiry, or through a video saved in any other chat of the same bot: the store's cap is per bot, and the oldest video is evicted first. The Anthropic client resends a request up to twice, after a rate limit, a timeout, an overload or other server error, or a dropped connection, each time after the wait the API names in its `Retry-After` header (with none, a second at most), which the client does not limit; once that wait is over, the bot checks the request's frames again before the resend goes, and stops a resend that would carry one that died, so the call takes that frame out (or goes back, as above) and sends the request again, at most once per lookup. What remains: a video that dies between the bot's last check and a request going out, the first time or as a resend, is still in that request, and so is one that dies while Go's HTTP transport, below the client, sends that request again by itself after its connection failed before the API took it. Over HTTP/2 it tries again up to seven times on a connection that stays (after a refused stream), the first at once and the others after waits that double from one second, 63 to 67 seconds of waits in all; once the server has gone away or the connection is no longer usable, its next try goes out on a new connection, where the seven and their waits start over, with no limit on how often. Only cancelling the turn (a Stop, a `/clear`, a restart) ends this early. A video's contact sheet also stays in what the turn read, as any message deleted while a turn runs does. Frames are never stored. A call that starts over when a photo's file is found gone ahead of a thinking block (a photo of the conversation the turn read, which comes before all of the call's rounds) starts from that conversation, and so drops all its rounds, their lookups' frames, web search, web fetch and code execution results and MCP tool calls and results included, which the model may run again. Text the model wrote in a round its call drops (going back here, or starting over when a photo's file is found gone) stays in the reply, and the model, which no longer sees it, may write it again: users of a turn that shows no [progress notes](#progress-notes), or who got more than a note's 280 characters right before a tool call, can see that text twice, and it can't be taken back, as a chat without drafts already got it as a message of its own and a draft or a voice reply already holds it. A line like this in `system_prompts.custom_instructions` makes the model look before it answers about a moment:

> When a question is about a specific moment in a video, look at it with view_frames before answering.

**What it costs.** Each watched video adds one image, its sheet, to the conversation's history, where it stays as a photo does, and so does each of an album's videos not watched, its picture. Each lookup adds one more to its turn, `max_lookups` at most: it is sent again with each later request of that turn, mostly read from the prompt cache, and never with a later turn's. A turn's tools stay on once its last allowed lookup is used, so the request after it still reads the conversation and the turn's frames from the cache: a turn that uses up its lookups costs no more for it, though one that then asks for a lookup more makes one request more than if the tools had gone off with its last lookup (4 instead of 3 with `max_lookups` 2). The tools go off (`tool_choice: none`, so no web search either) only for the request after the model asked for a lookup more (or, with none left, for a tool the bot lacks) and was refused, or after its rounds of lookups reached their cap, and the turn makes no more rounds after that request. Anthropic's prompt cache counts that change as one, so that request reads the conversation and the turn's frames at full price (the system prompt, `system_prompts.custom_instructions`, stays cached when it is set and long enough to be cached); the bot marks none of them for the cache there, so they are not also written to it, at the cache's write premium, for no later request to read.

**When the bot is busy.** A conversation's videos are watched one at a time, in the order they came, and the process runs one video job at a time on a host of up to 3 CPUs, two from 4 CPUs, for every chat and every bot of it (see CPUs below). A video that waits 5 minutes for a job is not watched: its note, or an album video's label, says "the bot was busy", and it is answered without it. Once one video of an album is busy, its later ones are too, at once, and those cost no message. Under sustained load an album of several videos can so hold its conversation's video job for about 5 minutes for each of them.

**One place in line per person.** Each sender has one place in the process's video line, across every chat and every bot of it, so one person's videos in many chats can't fill the line ahead of everyone else's: of a person's two videos in two chats at once, the one that reaches the line second is busy at once. A video still waiting behind another in its own conversation holds no place yet, so the person's video elsewhere can take it meanwhile, and the waiting one is then busy when its turn comes; an album's videos take and free the place one at a time, so the person's video elsewhere that arrives between two of them makes the album's later ones busy. Every group's and channel's post (an anonymous admin's, a channel's posting in a group or a forum topic, a linked channel's automatic forward) takes one place they all share, across the process: such a video is busy while another group's or channel's video anywhere in the process holds it, and someone who makes a few groups or channels (about 3, posting within the template's limits) can keep it held on purpose, so that every group's and channel's video is busy; people's own videos are spared. So K real accounts hold K + 1 places at most. The anonymous admins of one group, and everyone posting as one channel, are one sender, so their videos block each other. In a group that two bots of the process are both in, each video is watched by one bot, and the other's copy is busy at once. Video stickers take no place.

**Lookups' fairness.** Only one lookup runs at a time across the whole process, for every chat and every bot, first come, first served, each within 20 seconds of asking, its wait included; one that runs out of time reads "could not be looked at just now" to the model. So that one person asking for lookups into heavy videos cannot hold that one slot most of an hour, each person has a share of it: 300 seconds of holding the slot, refilled all the time at 300 seconds an hour and never past 300. A lookup is charged the time it held the slot (its probe and its render, never its wait for the slot). One that starts with a little of the share left still runs, and may take the share below zero, by about 40 seconds at most; the refill makes that up first. Once a person's share is at zero or below, their next lookup is refused before it waits for the slot: the model reads "frame lookups are not available just now; answer from what you have already seen", a text that names no person, and the refused lookup still counts as one of the turn's `max_lookups`. The turn's tools stay on, so it still has its web search and its other tools, and a model that asks again is refused again, `max_lookups` times at most before a lookup past it turns the tools off. The share is the person's across every chat and every bot of the process, and no one is exempt, an admin, the owner or a Business account among them; every channel's posts and every anonymous admin's (messages with a sender chat) are charged to one share between them, as they share one place in the video line. A turn's lookups are charged to the sender of the message it answers, the newest one's when it answers several at once. Nothing hands a share back: a lookup whose frames the bot later drops (a rollback, or a resend stopped before it went) held the slot all the same. The shares are kept in memory alone, so a restart starts everyone with a full one, and the numbers are fixed, not settings. That leaves one person about 10 minutes of the slot in their first hour and about 5 in each hour after; whoever writes from several accounts has a share for each, so a few accounts together can still make most other lookups in the process fail while their shares last. The videos themselves are watched as before. A lookup decodes on one thread, so it takes about 1.65 times as long as on two, and one that has to decode a long stretch of a heavy video may not finish in its 20 seconds at all (how long a stretch that can be is bounded: see Lookups' limits below). On Linux a lookup's ffmpeg and ffprobe runs also have the lowest CPU priority (nice 19, below every other run's nice 10; see CPUs below), so on busy CPUs a lookup gives way to a video's render, takes longer, and may run out of its 20 seconds.

**Lookups' limits.** A lookup's image is a JPEG of 512 KiB at most. It is sent to the model inline with every later request of its turn, so its bytes count each time. An image that comes out heavier (noise, film grain, very dense detail at full size) is rendered once more at a lower JPEG quality (ffmpeg's `-q:v 24` in place of 3), while the lookup still holds the slot and within the same 20 seconds, so the second render's time counts against the person's share too. At that quality a frame of noise (every pixel a random value) at the largest size a lookup renders (1568×784) fits with about a tenth to spare: it weighs about 1,160 KiB at the first quality and about 455 KiB at the second, and grain or dense detail weighs less. A frame made to be heavier still does not fit: one of random pure black and white weighs about 613 KiB at the second quality. When the second render is over 512 KiB too, the model reads "could not be looked at just now", and no image is sent.

A lookup decodes from the last keyframe before the stretch it reads, which begins 10 seconds before the moment asked for, so in a video with few keyframes one frame can cost a long decode. When a video is watched, the bot therefore lists its packets with one more ffprobe run (sandboxed like every run, at the same CPU priority as the others, 10 seconds at most; it decodes nothing, and took under a second for an hour of video at 30 frames a second, up to 1.3 seconds at 60) and stores the video's longest keyframe gap: the longest stretch from one keyframe to the next, counting the stretch from the video's start to its first keyframe and the one from its last keyframe to its end. A video whose longest gap is over 20 seconds gets no lookups: the model reads "video v3 cannot be looked at frame by frame; answer from its sheet", which counts as one of the turn's `max_lookups` and leaves the tools on. Its sheet is made as for any video. When the scan fails, runs out of time, finds no keyframe, or the video has more packets than the scan's output may hold (about 500,000; an hour at 60 frames a second has 216,000), the video's whole length counts as its gap and the log says so (`its keyframes could not be scanned`): such a video keeps its lookups if it is 20 seconds or shorter. A GIF has one keyframe, its first frame, so a GIF longer than 20 seconds gets no lookups. A video stored before this version has no gap on record: its lookups go on as before, until it expires (`retention_hours`).

**Storage.** A watched video's file is kept in `data/videos/`, and each bot keeps at most 2 GiB of them: a new video past that deletes the bot's oldest first, and the model's lookups of those then read "no longer available". A video's lookups last until its expiry, counted from the later of the host's clock and Telegram's time, so a host clock that is behind never cuts them short. `data/videos` may be a link to another disk, but must not be, or lead to, `/`, the working directory, `data/` or a directory above them, nor lie in `config/`, and must lead somewhere: otherwise every bot of the process fails closed, its videos not watched or its lookups refused. Nor may it lie beneath a directory the sandbox lets every ffmpeg run read (`/lib`, `/usr/lib`, `/usr/share/fonts` and the like): there video stays off, with a log line. A video's ref (`v3`) counts up in its conversation; once the conversation has no stored message left, deleted or not, and no video, the hourly sweep forgets its old refs, and a new video there may be `v1` again: a lookup of a ref no longer on record reads "not found in this chat". A bot this process doesn't run (paused, its config removed, or one whose start failed) keeps its videos until each one's own expiry: once it has gone unseen for three hours, the running bot deletes them as they expire.

**Retention.** A watched video's file is kept for `retention_hours` (24 by default), then deleted; its sheet stays in the conversation's history like a photo. A deletion in a Business chat and `/clear_hard` delete the file at once, and the sheet's upload with it, as they do a photo's; a soft `/clear` leaves the file to its expiry, though the model can no longer look at it. When a sheet's upload is lost or expires, its album video goes with it.

**CPUs.** The bot sizes its video work once, as the process starts, for the CPUs it may use: the fewer of those it may run on (`taskset`, `--cpuset-cpus`) and Go's `GOMAXPROCS`, which follows a container's or a unit's CPU limit (`--cpus`, `CPUQuota=`), rounded up (`--cpus=3.5` counts as 4), and which a `GOMAXPROCS` in the environment overrides (on a larger host, `--cpus=2` with `GOMAXPROCS=8` counts as 8). Up to 3 CPUs: one video job at a time, one video sticker job and one lookup, so up to three ffmpeg processes at once; from 4 CPUs, two video jobs and four processes. The log says what it chose, once, as video comes on. On 2 CPUs a 10-minute 1080p video's sheet takes about 13 seconds alone, and a second chat's video waits for it. A bot's start-up checks take the same slots: one started while every slot stays busy for its self-test's 30 seconds starts with video off, with a log line. On Linux every ffmpeg and ffprobe run has a lower CPU priority than the bot: nice 10, and a lookup's runs nice 19, the lowest there is. When the CPUs are busy, the kernel so gives the bot's own work most of them ahead of ffmpeg, and a video's or a video sticker's run most of them ahead of a lookup's, so lookups slow first; with a CPU idle nothing changes, as nice levels are weights, not limits. A run can't change its own level: the sandbox's filter refuses the call. Like `oom_score_adj`, the level is a preference: where it can't be set (a bot that itself runs at a nice level above 10, say, or a container's seccomp profile that refuses `setpriority`), the bot logs `video: the nice level of ffmpeg's runs could not be set (10 was asked)` as video comes on, and a run whose level can't be set keeps the bot's own priority. On other OSes, where there is no sandbox, every run keeps the bot's priority.

**Memory.** Each ffmpeg or ffprobe run has an address-space cap: 1.5 GiB for a video's and a lookup's, 768 MiB for a video sticker's, so the runs at once can address 3.75 GiB on up to 3 CPUs and 5.25 GiB from 4. What they hold is far less. Measured on Linux: an ordinary run peaks at 48–124 MiB resident and a real video sticker's at 56–63 MiB; the worst found are a crafted sticker, about 650 MiB on Alpine (the Docker image) and 360 MiB on Ubuntu, and a lookup into a crafted 4096×4096 video, about 580 MiB; a video's, a sticker's and a lookup's run at once, on 2 CPUs, peaked at 1465–1627 MiB together. The bot's own Go heap grows by about 40 MiB for each video job. Whether to set a memory limit is yours to decide: one that never cuts a run short is the number of runs at once times 1.5 GiB, plus 512 MiB for the bot (5 GiB on up to 3 CPUs, 6.5 GiB from 4), and a container's limit counts its tmpfs mounts too (`/tmp` and `/var/tmp`, up to 64 MiB each in the Docker example). Below it, a crafted file can take the container to its limit, where the kernel's OOM killer takes an ffmpeg run first (each runs with `oom_score_adj` 1000): that video or sticker "could not be processed", or that lookup "could not be looked at just now".

**What it doesn't do yet.**
- Frames only: the sound is not heard.
- A text sent while a video is still being prepared is answered first.

**Requirements.**
- **Docker:** the image already holds ffmpeg and the font. Its ffmpeg is the Alpine 3.24 branch's as of the build: 8.1.4 as of 2026-12-03. An image built earlier may hold 8.1.3, and so may one built since from a cached `apk` layer: build with `--no-cache`, as [Updating](#updating) does. The branch is pinned so that ffmpeg's major version never changes unseen.
- **Native:** `ffmpeg`, `ffprobe` and a DejaVu font (`/usr/share/fonts/dejavu/DejaVuSans.ttf` or `/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf`, or set `font_file`) on the host, the tools on `PATH`. Both ffmpeg and ffprobe must meet the floor, by release branch: 8.1.3 or later of 8.1, 9.0.2 or later of 9.0, or any release from 9.1 on; never 8.0, 7.x or older. The floor is about the memory-safety fixes alone. As known on 2026-12-02, those are the releases with the fixes for the memory-safety CVEs the bot's inputs can reach: [CVE-2026-40962](https://nvd.nist.gov/vuln/detail/CVE-2026-40962) (an out-of-bounds write in the MOV demuxer, which every MP4 goes through; fixed from 8.1 on), [CVE-2026-52297](https://nvd.nist.gov/vuln/detail/CVE-2026-52297) (the MOV demuxer, from 8.1.1) and [CVE-2026-96611](https://nvd.nist.gov/vuln/detail/CVE-2026-96611) (MOV's HEIF, from 8.1.2), among others; the comment over `branchFloors` in [`tool_version.go`](tool_version.go) lists them and the others, with the release each fix is in. 8.1.3 also adds fixes for decoders the bot's allowlist already blocks, and 9.0 and 9.0.1 lack fixes 8.1.3 has (NVD: "before 8.1.3 and 9.x before 9.0.2"; none reachable today). Three denial-of-service CVEs the bot's inputs can reach ([CVE-2026-107678](https://nvd.nist.gov/vuln/detail/CVE-2026-107678), [CVE-2026-125183](https://nvd.nist.gov/vuln/detail/CVE-2026-125183), [CVE-2026-125185](https://nvd.nist.gov/vuln/detail/CVE-2026-125185)) are first fixed on the 8.1 branch in 8.1.4 (2026-11-30), as the fixing commits on FFmpeg's release/8.1 branch show (the comment over `branchFloors` names them); the Docker image holds 8.1.4 when built with `--no-cache` from 2026-12-03 on. The floor doesn't require them. Whether any 9.x release carries them is unknown, and Debian's tracker lists its 9.1 package as open to all three: treat 9.x as lacking them. The sandbox, the CPU limit and the timeouts contain them. As it starts, the bot reads each tool's version (`-version`), and video comes on only if both pass; otherwise a log line names the tool and why:
  - **A release, and a builder's build of one,** is judged by its upstream number against its branch's floor: `8.1.3`, `n8.1.3`, `9.0.2`, `9.1`, and one with a suffix its builder added (`8.1.3-static`, `9.1-essentials_build-www.gyan.dev`, a git build of a release, `n8.1.3-12-g…`) run; one below its branch's floor (`8.1.2`, `9.0.1`, `8.0.4`, `7.0.2-static`, `n8.1.2-7-g…`, a pre-release such as `8.1.2~rc1`, one with a suffix the bot can't read, such as `8.1.2.4` or `8.1.2x`, or one behind an epoch or a prefix that holds no digit, such as `v8.1.2`, `7:8.1.2`, `release-8.1.2`, `ffmpeg-8.1.2` or `FFmpeg-n8.1.2`) never does, whatever else is true of it, and nothing can vouch for it. Behind a prefix that holds a digit (`x264-8.1.2`) the bot reads no number at all, so it can't judge that version (see the next point). A distribution's package in a form other than those below is judged by its number too; and a version in one of the forms below is judged as a distribution's package, whoever built it and whatever its number, so a key can vouch for it (`8.1.2-20260101` has Debian's bare `-N` form).
  - **A build whose `-version` configuration line shows the LCEVC decoder** never runs, whatever its version, and nothing can vouch for it: [CVE-2026-125262](https://nvd.nist.gov/vuln/detail/CVE-2026-125262), a heap overflow in that decoder, is reachable through H.264 and HEVC videos, past the bot's decoder allowlist. Its fix is on FFmpeg's release/8.1 branch, first in 8.1.4, as the fixing commit there shows (the comment over `lcevcEnable` names it), but the bot doesn't track which builds carry the fix, so every build with the decoder stays off. Configure builds the decoder in for `--enable-liblcevc-dec` or `--enable-liblcevc_dec` (it reads `-` and `_` alike there) given as an option of its own, unless a later `--disable-liblcevc-dec` or `--disable-liblcevc_dec` leaves it out. The bot errs toward off: it counts an enable anywhere on the line, even inside another option's quoted value, where configure builds nothing, and it honours a disable only as a bare option of its own, after the last enable. The check reads only the tool's own configuration line: a shared libavcodec built with the decoder, under a tool built without it, shows nothing there. The library check (below) holds such a build off only when that library's version differs from the one the tool was built with, and even then a key naming that library can vouch for it. Use a build without it; the Docker image's has none.
  - **Some builds can't be judged**, and video stays off on them unless you vouch for them:
    - a distribution's package in the forms the bot knows, as distributions backport fixes without changing the upstream number: Ubuntu's `-3ubuntu5` and the like, Debian's `+deb12u1`, `-1+b2`, `+dfsg`, `+really`, a bare `-1`, Fedora's and RHEL's `.el9` and `.fc41`, Alpine's `-r0`;
    - a build with no upstream number (`N-119000-g…`), a pre-release or snapshot of a release that would pass (a `~` after the number, or `-dev`, `-rc1`, `-pre`, `-alpha`, `-beta`, `-snapshot` or `-git` after it), or a version the bot can't read and whose number isn't below its branch's floor (`8.1.3.4`, `v8.1.3`, `release-8.1.3`), or whose number it can't read at all (`x264-8.1.2`, whose prefix holds a digit);
    - a release that would pass but runs on other libraries than it was built with, as `-version` shows them (the check sees only versions that print differently).
  - **To vouch for one,** name it in `video.accept_tool_version` exactly as its log line gives it: `"accept_tool_version": "X.Y.Z-yourdistro1"`, or a list of two when ffmpeg's and ffprobe's differ. For a build on other libraries than its own, that is its version, `@`, and each such library as it runs, such as `"X.Y.Z@libavformat=62.3.100"`. It is matched whole, never as a prefix; `null` is unset. A key longer than 256 bytes (its version, with its libraries when it names them), or one holding anything but printable ASCII, can't be named, and the log line says which. **Vouch only for a build that carries every fix 8.1.3 carries for CVEs the bot's inputs can reach:** those listed above (CVE-2026-40962, CVE-2026-52297, CVE-2026-96611 and the others) and, for a build of an older branch (a distribution's 5.1, 6.1 or 7.1), every earlier one too, not only those of 2026. Stock distribution builds generally don't:
    - Ubuntu 24.04's `6.1.1-3ubuntu5` lacks CVE-2026-40962's fix, which Ubuntu ships only through Ubuntu Pro, in `6.1.1-3ubuntu5+esm10`.
    - Debian bookworm's packages before `5.1.9-0+deb12u1` lack it too. For `5.1.9-0+deb12u1` itself, [Debian's tracker](https://security-tracker.debian.org/tracker/source-package/ffmpeg) gives, on 2026-12-02: CVE-2026-40962 fixed (DSA-6276-1); CVE-2026-52297 and CVE-2026-96611 not affected (Debian: the vulnerable code isn't in it); CVE-2026-107678, CVE-2026-125183, CVE-2026-125185 and CVE-2026-125262 vulnerable. That settles the three memory-safety CVEs named here, not the earlier fixes 8.1.3 carries: check those for yourself before you vouch.
  - **What the log warns of.** Every accepted build, as a warning at each start. And a key that accepts nothing: an entry that names neither tool's build, beside one that does; or the whole key, when both tools pass without it. An entry that names a release below its branch's floor, or a build with the LCEVC decoder, gets a note on that tool's off line instead. With video off and no entry naming either build there is no warning: the off lines say why, and give the key where one can be set.
  - **A version run that fails,** its wait for the tools' slots included, turns video off too.
- **Linux with Landlock ABI 3 or later** (kernel 6.2 or later) and seccomp, for the sandbox every ffmpeg and ffprobe run goes through. Without it, video stays off, with a log line saying why, unless `allow_unsandboxed` is set. Run the bot as a non-root user (Docker's image does).
- **`TMPDIR`**, if set, must lie outside the bot's own directories (its working directory, `config/`, `data/`), links followed; a relative one is taken from the working directory. If it lies inside them, video stays off, with a log line.
- **The jobs' directory.** A video's download is kept, only while it is prepared, in `tgbot-<install>-video-jobs` in the temp directory, made with mode 0700 and owned by the bot's user; the startup check makes it and turns video off with a log line if it can't. A shutdown waits (5 seconds at most) for every download to be removed. What a crash leaves there is swept once it is 30 minutes old: at each start, and every hour while video is on, or while the bot still keeps videos from when it was.
- **A private `/tmp`:** `tmpfs: /tmp` in Docker (see `docker-compose.yml`) or `PrivateTmp=yes` under systemd (see `examples/systemd/telegram-bot.service`), so nothing a job left outlives the container or the service.

### Web search / fetch

The `web_search` block wires in Anthropic's server-side `web_search` (and optionally `web_fetch`) tools, mirroring how `mcp_servers` wires in MCP toolsets: the engine provides the generic mechanism, and the per-bot config carries the policy. **No domains are hardcoded in the engine** — each profile declares its own allowlist. When the model decides a question needs current information, it runs a search server-side; results and any fetch targets are confined to the domains you list.

```json
"web_search": {
  "allowed_domains": [
    "example.com/help",
    "docs.example.com"
  ],
  "max_uses": 3,
  "fetch": true,
  "max_content_tokens": 50000
}
```

| Field                  | Type     | Description |
| ---------------------- | -------- | ----------- |
| `allowed_domains`      | string[] | Restricts **`web_search`** results (and, by default, `web_fetch` targets) to these. Each entry is a **domain with an optional path prefix and no scheme** — `example.com` or `example.com/help`. Mutually exclusive with `blocked_domains`. **The path only scopes `web_search`** — see the asymmetry note below. |
| `blocked_domains`      | string[] | Excludes these domains instead of allowlisting. Mutually exclusive with `allowed_domains` (setting both fails validation at boot, since the API 400s). |
| `fetch_allowed_domains`| string[] | **Host-only** allowlist for `web_fetch`, independent of the search list. Omit it and `web_fetch` reuses the *hosts* of `allowed_domains`. Set it to fetch a **narrower** set than you search — e.g. to keep a shared host (a social platform) search-only. Only meaningful with `fetch: true`. |
| `max_uses`             | number   | Caps how many searches the model may run per turn. Omit for no cap. |
| `fetch`                | bool     | Also enable `web_fetch`, which pulls full page content for URLs already surfaced by a search or pasted by the user (it cannot fetch model-invented URLs). Citations are always on when fetch is enabled, so fetched passages are sourceable. |
| `max_content_tokens`   | number   | Caps the tokens a single `web_fetch` may pull into context. Only meaningful with `fetch: true`. |
| `dynamic_filtering`    | bool     | Defaults to `true`. Lets the tools filter results inside Anthropic's sandbox before they enter context — see below. Set `false` for models older than Claude 4.6, which reject the tool unless it is called directly. |

**Search/fetch path asymmetry (important).** Anthropic filters the two tools differently: `web_search` honors a path prefix (`example.com/help` matches only `example.com/help/...`), but **`web_fetch` matches on the host only — an entry that includes a path never matches any fetch URL**. The engine bridges this: `web_search` gets your entries verbatim, while `web_fetch` gets the host portion of each entry (path stripped, deduped). So a path-scoped `allowed_domains` still permits fetching across the whole host. If that host isn't wholly trusted, list the fetchable hosts explicitly in `fetch_allowed_domains` instead.

**Search-only pattern for shared hosts (e.g. social).** To let the model *search* a single account on a shared platform without ever *fetching* the wider platform, put the account path in `allowed_domains` and leave its host out of `fetch_allowed_domains`:

```json
"web_search": {
  "allowed_domains": ["helpcenter.example/hc", "x.com/youraccount"],
  "fetch_allowed_domains": ["helpcenter.example"],
  "fetch": true
}
```

Here search is confined to your help center *and* your one social account, but fetch can only ever reach `helpcenter.example` — a pasted `x.com/someone-else` URL is not fetchable. Note the search side only sandboxes cleanly on platforms that keep an account's content under its handle path (X/Twitter, TikTok `@handle`, Facebook); use the `handle/` or `handle/*` form to avoid a prefix bleed. Instagram is an exception — posts live at `instagram.com/p/<code>`, not under the handle — so it can't be account-sandboxed by path.

The allowlist is a **hard, server-side sandbox**, not a prompt request — off-list results are dropped and an off-list fetch target returns `url_not_allowed`, which is the exfiltration mitigation Anthropic recommends for bots processing untrusted input. Keep the list tight. A fetch can still fail for site-side reasons (bot protection such as Cloudflare returns `url_not_accessible`); the search snippet plus citations remain the reliable signal, so a full fetch is a bonus, not a dependency.

`web_fetch` can only open a URL that a `web_search` result surfaced (or the user pasted) — never one the model invents or rebuilds from a page title; those return `url_not_in_prior_context`. So a fetch-enabled bot's prompt should steer it to **search first, then fetch a returned URL**, and to **re-search with a more specific query** (rather than guess a URL) when the exact page it wants isn't in the results.

**Dynamic filtering.** The engine uses the `web_search_20260318` / `web_fetch_20260318` tools, which run the search inside Anthropic's code-execution sandbox and let the model discard irrelevant parts of a result before it reaches the context window. On token-heavy sources (a long docs page, a GitHub README) this is the difference between paying for the whole page and paying for the part that answered the question; there is no extra charge for the code execution it uses. It needs a **Claude 4.6 or later** model — on anything older (Haiku 4.5, for one) the API rejects the request unless the tool is called directly, so set `"dynamic_filtering": false` on those profiles. Disabling it also restores Zero Data Retention eligibility, which the sandbox otherwise forfeits.

Web search is **not free** — Anthropic bills per search (plus the tokens the results add) — so scope the allowlist and `max_uses` deliberately, and lean on a prompt that tells the bot to search only when a question actually turns on current or authoritative information. Search activity logs as `[web] ...` lines (the queries and results only with `debug_screening` on), and long multi-search turns are handled transparently (the engine follows Anthropic's `pause_turn` continuations up to a small cap, so a slow search doesn't truncate the reply).

> [!TIP]
> For deep request/response debugging, the Anthropic Go SDK ships `option.WithDebugLog(...)` (dumps full HTTP bodies with auth headers redacted). It is not wired into the bot — dev-only, add it temporarily to the client constructor if you ever need wire-level traces.

### Future: persistent memory

The Anthropic memory tool (`memory_20250818`) is a candidate future feature for cross-conversation recall (a self-hosted analog of ChatGPT's "memory"). The Go SDK already ships the types (`BetaMemoryTool20250818Param` and its tool-union slot plus the six-command union: `view`/`create`/`str_replace`/`insert`/`delete`/`rename`), but — unlike the Python/TypeScript/Java SDKs — provides **no handler helper**: the bot would have to hand-write client-side command dispatch against per-chat storage, including strict path validation (canonicalize and confine every model-supplied path under a fixed memory root; reject `..`/symlink traversal) and a no-secrets policy for stored content. Not implemented yet.

## Systemd Unit Setup

To enable the bot to start automatically on system boot and run in the background, set up a systemd unit.

1. Create the service user, with a group of its own and no home directory (the bot needs none, and one it could write would let it leave files that run outside the unit, an SSH key among them):

   ```bash
   sudo useradd --system --user-group --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin telegram-bot
   ```

2. Install the bot in `/opt/go-telegram-bot`: the directory and the binary built above, root's; the data directory, the service user's alone; and each bot's config file, root's and readable by the service's group alone (it holds your tokens). The unit file's comments have the same steps:

   ```bash
   sudo install -d -m 0755 /opt/go-telegram-bot /opt/go-telegram-bot/config
   sudo install -T -m 0755 -o root -g root telegram-bot /opt/go-telegram-bot/telegram-bot
   sudo mkdir -p /opt/go-telegram-bot/data
   sudo chown telegram-bot:telegram-bot /opt/go-telegram-bot/data
   sudo chmod 0700 /opt/go-telegram-bot/data
   sudo install -T -m 0640 -o root -g telegram-bot config/mybot.json /opt/go-telegram-bot/config/mybot.json
   ```

   Each `install` names the file it makes, with `-T`, so it never writes through a link in its place. Install each bot's file this way; the template, `config/default.json`, isn't needed. Then delete the clone's copy, or make it yours alone: `rm config/mybot.json`, or `chmod 0600 config/mybot.json`.

   The binary, `/opt/go-telegram-bot`, `config/` and the config files stay root's, and the unit keeps the configs read-only, as Docker's `:ro` mount does: the bot can neither replace what it runs nor change its own config. `/set_model` needs no write to them: it keeps its choice in the database, under `data/`, across restarts (see [Commands](#commands)).

3. Copy the systemd unit template and edit it:

   ```bash
   sudo cp examples/systemd/telegram-bot.service /etc/systemd/system/telegram-bot.service
   ```

   Edit the service file:

   ```bash
   sudo nano /etc/systemd/system/telegram-bot.service
   ```

   Adjust the following parameters if the bot lives elsewhere, or runs as another user:

   - WorkingDirectory
   - ExecStart
   - ReadWritePaths (the data directory: the rest of the file system is read-only for the bot. A `TMPDIR` of the bot's, or a `data/videos` that links outside `data/`, goes here too)
   - User and Group
   - RestrictAddressFamilies and IPAddressDeny, only in the cases their comments name: a `.local` name or a machine's name needs the commented AF_UNIX line (nscd needs none: without AF_UNIX the bot skips its cache, with the same answers); a `resolv.conf` naming a link-local DNS server is best pointed at a local resolver instead, such as systemd-resolved's stub, since taking `link-local` off reopens the cloud's metadata server to the bot

4. Enable and start the service:

   ```bash
   sudo systemctl daemon-reload
   ```

   ```bash
   sudo systemctl enable telegram-bot
   ```

   ```bash
   sudo systemctl start telegram-bot
   ```

5. Check the status:

   ```bash
   sudo systemctl status telegram-bot
   ```

For more details on the systemd setup, refer to the [demo service file](examples/systemd/telegram-bot.service).

### Upgrading a systemd install

These steps are for an install you trust. If the old bot may have been compromised, or you can't tell, don't upgrade it in place: reinstall it (see [Reinstalling a systemd install after a suspected compromise](#reinstalling-a-systemd-install-after-a-suspected-compromise)).

An install set up with the earlier steps gave the service user `/opt/go-telegram-bot` as its home, and `config/` and the config files (`chown -R telegram-bot:telegram-bot`), and its database's files may be readable by all. These steps bring it to the new layout: the user has no home, the directory, the binary, `config/` and the configs are root's (the configs readable by the service's group), and the data is the user's alone. Under the new unit the configs are read-only for the bot whoever owns them, which `/set_model` doesn't need: it keeps its choice in the database. Run them from the clone you built the new version in. Past `/opt/go-telegram-bot` itself, each command changes a file or directory only if it is a real one, never through a link (`install -T` replaces one): that costs nothing, and keeps a stray link from making root change another file.

1. Stop the bot, and take its user's home away:

   ```bash
   sudo systemctl stop telegram-bot
   sudo pgrep -u telegram-bot -a
   sudo usermod -d /nonexistent telegram-bot
   ```

   `pgrep` must print nothing before `usermod`, which refuses while anything runs as the user ("currently used by process"). On an install you trust nothing does once the bot is stopped: something you didn't start is a reason to reinstall instead.

2. Give the bot's directory and `config/` to root, at 0755, and install the new build:

   ```bash
   sudo chown root:root /opt/go-telegram-bot
   sudo chmod 0755 /opt/go-telegram-bot
   sudo find /opt/go-telegram-bot -mindepth 1 -maxdepth 1 -type d -name config -exec chown root:root {} + -exec chmod 0755 {} +
   sudo install -T -m 0755 -o root -g root telegram-bot /opt/go-telegram-bot/telegram-bot
   ```

3. Give each config to root, readable by the service's group:

   ```bash
   sudo find /opt/go-telegram-bot/config -maxdepth 1 -type f -links 1 -name '*.json' -exec chown root:telegram-bot {} + -exec chmod 0640 {} +
   ```

   `-links 1` leaves out a file with a second name (a hard link), which an install you trust doesn't have: `sudo ls -l /opt/go-telegram-bot/config` then shows each config as `-rw-r----- root telegram-bot`.

4. Make the data private: `data/` as root, then the database's files as their owner, the service user, not as root (a `chmod` run as that user can change only its own files). `env -C /` starts that `find` in `/`: it stops if it can't read the directory it starts in, a clone of yours alone, say:

   ```bash
   sudo find /opt/go-telegram-bot -mindepth 1 -maxdepth 1 -type d -name data -exec chmod 0700 {} +
   sudo -u telegram-bot env -C / find /opt/go-telegram-bot/data -maxdepth 1 -type f -name 'bot.db*' -exec chmod 0600 {} +
   ```

   If the `chmod` says "Operation not permitted" (and returns 1), the file it names isn't the service user's own: an install you trust has none, so reinstall. A `data/videos` of yours that links to another disk isn't reached by `chmod 0700`: make the directory it points to private too, by its own path (`sudo chmod 0700 /path/to/videos`), and keep it in `ReadWritePaths` (setup step 3). The bot makes what it stores there private itself.

5. Install the new unit, with your own edits carried over (setup step 3), and look at it as systemd will run it:

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl cat telegram-bot
   ```

   `systemctl cat` prints the unit and each drop-in merged into it. A drop-in in `/etc/systemd/system/telegram-bot.service.d/` (one you wrote for the old unit, say) can undo the new unit's lines: remove any you no longer need, and run `daemon-reload` again. Then start the bot again (setup step 4). An opt-in an earlier unit had for a `/set_model` that saves (`config/` in `ReadWritePaths`, the bot's file writable by the service's group) is no longer needed, as `/set_model` writes only the database: take it out, and make the file `0640` again.

### Reinstalling a systemd install after a suspected compromise

If the old bot may have been compromised, or you can't tell, don't upgrade it in place: make a new install beside it, then remove the old one. Each command here is safe to run although the old install isn't to be trusted: as root, none changes what the old bot could write, or follows a link in it; they only list, archive or delete it. Here the old install is the user `telegram-bot` in `/opt/go-telegram-bot`, and the new one the user `telegram-bot2` in `/opt/go-telegram-bot2`.

1. **Stop the old bot, and keep it stopped:**

   ```bash
   sudo systemctl disable --now telegram-bot
   sudo usermod --expiredate 1 telegram-bot
   sudo loginctl disable-linger telegram-bot
   sudo loginctl terminate-user telegram-bot
   sudo pkill -KILL -u telegram-bot
   ```

   With its account expired, cron, at and SSH start nothing more as the old user (the old bot may have left it a crontab, an at job or an SSH key: step 6 removes them). `terminate-user` ends the user's logins and its own systemd manager, and `pkill` whatever else runs as it, what cron or at started among them; either may find nothing to end.

2. **Rotate every secret at its provider,** revoking the old one: each bot's Telegram token (@BotFather's `/revoke`), the Anthropic and ElevenLabs API keys, and each MCP server's `authorization_token`. The old bot could read them all.

3. **Make the new install,** from a fresh clone and build, as the setup's steps 1 and 2 do, with the new user and directory, but don't start it yet:

   ```bash
   sudo useradd --system --user-group --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin telegram-bot2
   sudo install -d -m 0755 /opt/go-telegram-bot2 /opt/go-telegram-bot2/config
   sudo install -T -m 0755 -o root -g root telegram-bot /opt/go-telegram-bot2/telegram-bot
   sudo mkdir -p /opt/go-telegram-bot2/data
   sudo chown telegram-bot2:telegram-bot2 /opt/go-telegram-bot2/data
   sudo chmod 0700 /opt/go-telegram-bot2/data
   ```

   Then the unit, as setup step 3 says, with the new user and directory in `User`, `Group`, `WorkingDirectory`, `ExecStart` and `ReadWritePaths`. It keeps its name, in place of the old unit's file. After `sudo systemctl daemon-reload`, `systemctl cat telegram-bot` must show no drop-in but those you wrote for the new install: remove any other from `/etc/systemd/system/telegram-bot.service.d/`.

4. **Write the configs from your own copies,** never from the old install, with the new secrets. Here `config/mybot.json` is your own copy in the new clone, with the new token and keys (with no copy of your own, start again from `config/default.json`):

   ```bash
   sudo install -T -m 0640 -o root -g telegram-bot2 config/mybot.json /opt/go-telegram-bot2/config/mybot.json
   ```

5. **Start with a fresh database:** don't carry the old `data/` over; the bot makes a new database as it starts. Lost with the old one: every conversation's history, the admins you made, the counts `/stats` shows, and the stored videos. The photos the old rows name stay in the Files API until they expire, if they ever do (see [Storage](#storage)).

6. **Remove the old install** (to keep a copy, do step 7 first), then start the new one. `id` prints the old user's ids (`uid=997(telegram-bot) gid=996(telegram-bot)`, say): put them for `<uid>` and `<gid>` in the `find`, which runs once the user is gone:

   ```bash
   id telegram-bot
   sudo crontab -u telegram-bot -r
   sudo atq
   sudo pkill -KILL -u telegram-bot
   sudo pgrep -u telegram-bot -a
   sudo userdel telegram-bot
   sudo rm -r /opt/go-telegram-bot
   sudo find / /tmp /var/tmp /dev/shm /dev/mqueue /run/lock -xdev \( -uid <uid> -o -gid <gid> \) -ls
   sudo ipcs -c
   ```

   `atq` lists every user's at jobs: remove each of `telegram-bot`'s (`sudo atrm <number>`). `pgrep` must print nothing before `userdel`, which refuses while anything runs as the user. The `find` lists what the old user still owns, on each file system it names (`-xdev` keeps it to one each: add any other the old user could write to, a `/home` of its own, say). Review the list, then delete what it lists, with `sudo rm` on the paths, or the same `find` with `-delete` in place of `-ls`, and run it again: it must print nothing. `rm -r` and `find -delete` delete links, never what they point to; never `chown` or `chmod` what the `find` lists. `ipcs -c` lists the System V IPC objects with their owners: remove each of the old user's (`sudo ipcrm -m <id>` for a segment, `-q` for a queue, `-s` for a semaphore set). Then start the new bot (setup step 4).

7. **Optionally, keep the old directory for forensics,** read-only and offline: before step 6, archive it into root's own directory, and move the archive offline. `tar` stores links as links, and follows none:

   ```bash
   sudo tar -C /opt -cf /root/old-go-telegram-bot.tar go-telegram-bot
   ```

## Logs

The logs carry no message content unless `debug_screening` is on (see [Configuration](#configuration)): a tool call, a search, a thinking block or a progress note logs its kind, ids and size; a failed ElevenLabs call (speech, or a voice note's transcription) logs its status and the size of the error body it read (at most 1 KiB); a `/stats user` argument that is not a user ID logs its length; and a model call's error logs the error the API returned. When a model call fails, an owner or admin writing to the bot in a private chat (not in a topic of it) gets that error as the reply; anyone else, an owner or admin in a group or a topic included, gets `I'm sorry, I'm having trouble processing your request right now. (ref 1a2b3c4d)`, and the error's log line, `model call failed in chat … (ref 1a2b3c4d): …`, holds the same reference, so a user can quote it and you can find the error. A sticker's turn is the exception: when its model call fails, the reply is a canned remark on the sticker (`That's a cool sticker!` and the like), with no reference and no raw error, for an owner or admin too, and the log line, `Error generating sticker response: …`, carries no reference.

### Docker

```bash
docker-compose logs -f telegram-bot
```

### Systemd

```bash
journalctl -u telegram-bot -f
```

## Commands

| Command                           | Access      | Description                                                  |
| --------------------------------- | ----------- | ------------------------------------------------------------ |
| `/stats`                          | All users   | Show global bot statistics (total users and messages)        |
| `/stats user`                     | All users   | Show your own message statistics                             |
| `/stats user <user_id>`           | Admin/Owner | Show statistics for a specific user                          |
| `/whoami`                         | All users   | Show your Telegram ID, username, and role                    |
| `/clear`                          | All users   | Soft-delete your own chat history                            |
| `/clear <user_id>`                | Admin/Owner | Soft-delete all messages for a user across every chat        |
| `/clear <user_id> <chat_id>`      | Admin/Owner | Soft-delete a user's messages in a specific chat             |
| `/clear_hard`                     | All users   | Permanently delete your own chat history                     |
| `/clear_hard <user_id>`           | Admin/Owner | Permanently delete all messages for a user across every chat |
| `/clear_hard <user_id> <chat_id>` | Admin/Owner | Permanently delete a user's messages in a specific chat      |
| `/set_model <model-id>`           | Admin/Owner | Switch the AI model live. The ID is ASCII letters, digits, `.`, `-`, `_`, `:` and `@`, starting with a letter or a digit, at most 128 bytes (`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`); anything else is refused, and nothing is stored, but for the config's own `model` (a gateway's `vendor/model`, say), typed with its words as the file writes them and one space between each, which clears the choice and runs the model as the file writes it. The choice is stored in the database, kept across restarts, and overrides the config's `model` until a `/set_model` to that model clears it, or the config's `model` is edited: the next start then clears it, with a warning in the log |

> **Note:** In private DMs each user's `chat_id` equals their `user_id`. The scoped `<chat_id>` form is mainly useful for group chat moderation.

> **Note:** The bot keeps one conversation per chat, per Business connection and per topic (of a forum group, or of a private chat with a bot that has topics enabled). A Business chat has the customer's own user ID as its chat ID, the same as the customer's private chat with the bot and their chats with any other business on the same bot, but each is a conversation of its own: its own memory, its own replies, its own rows. A bare `/clear` or `/clear_hard` clears only the conversation it is sent in.

> **Note:** In groups, supergroups and Business chats, a bare `/clear` or `/clear_hard` deletes only your own messages in that conversation; admins and owners clear the whole conversation. The `<user_id>` forms delete only that user's own messages, in every conversation with that chat ID (every Business connection's and every topic's) or in every chat; the user's private chat with the bot is cleared whole, every topic of it, the bot's replies included. In a Business chat with that user as the customer, only the user's own rows go: the business owner's messages and the bot's Business replies stay. Commands are limited per user: 5 at once, refilled at 5 per minute; 30 at once, refilled at 30 per hour (admins and owners exempt, except in a Business chat).

> **Note:** A `/clear` or `/clear_hard` never deletes what was sent after it. Telegram can deliver several messages at once, and the bot handles them concurrently, so a clear can be handled after messages sent after it, or after a newer clear; by Telegram's message order, those messages stay, in the conversation and in the database, and are answered (an album among them too, before its row names its photos), and a reply the bot is writing to them goes on, or starts over without what the clear deleted. A photo or voice note a clear covers by the time the bot would fetch it from Telegram is not fetched, and one the clear catches while it downloads is not sent on: the photo is not uploaded to the Files API, and the voice note's audio is not sent to ElevenLabs, which gets a voice note's audio only once it is downloaded and checked again. One the clear catches later is not answered either: a photo whose upload had started is uploaded, then deleted from the Files API; a voice note ElevenLabs is already transcribing has its audio there, which is not recalled, and its transcript is not stored, unless a soft `/clear` handled just as the transcript is written leaves it on the note's row, which that clear soft-deletes (a soft clear keeps what it deletes in the database). A clear of the whole conversation takes the bot's replies by what they answered: a reply to nothing but what the clear deletes goes with it (for good, with `/clear_hard`), even if the reply went out after the clear; a reply that also answers a message sent after the clear stays; and a reply already on screen when the clear comes, written from what it deletes, is finished but not kept. A reply written whole before any of it goes out (a sticker's answer, a voice reply or its text fallback, an error reply) that the clear catches just before it goes out, while nothing of the turn's reply has reached the user or may have (no message of it went out, and no draft of it was handed to Telegram), is not sent at all: it is written again from what the clear left, and goes out once. A `/clear_hard` handled after a newer `/clear` still deletes for good what it covers up to itself, what that `/clear` soft-deleted included. A message the bot cannot place in that order (an old row from before conversations were kept apart, or a reply of the bot's whose sent messages were not recorded) goes by when it was stored, as before; a reply stored before the bot recorded what it answered goes by the first message it went out as. The `<user_id>` forms name a user, not a conversation, and may be sent from another chat: they clear what was stored up to the moment they run.

> **Note:** In a Business chat, a message the business account itself sends the customer (typed by its owner, or sent through another bot) is kept as the business's side of the conversation, so later replies know what was said. The bot never answers it, and it is never a command: a message the owner starts with a bot command (`/clear`, `/start`, any bot's) is stored aside, never context and never run. By default a reply the owner types answers the customer's messages sent before it, so the bot does not answer them too (`business.answer_after_owner_reply`): "before" by Telegram's message order, so a question the bot handles only after the reply (Telegram delivered both at once, or the question is a photo still uploading) is not answered either, and a message sent after the reply is answered even when the bot handles it first. Those the bot already holds stay in the conversation as context; one it handles only after the reply is kept out of it, a photo with its uploads. If that reply is deleted (by either side: Telegram does not say who deleted a message, and in a private chat either side may delete any message, so a customer deleting the owner's reply counts too), the bot answers the messages it answered after all, photos and other media included, unless another reply the owner sent after them still answers them, or a reply of the bot's answered them (a reply of the bot's that came after them, but whose turn read them as answered by the owner, did not); nothing is answered twice. It answers them only through a connection it knows it serves; otherwise they wait for its next reply there. A photo the reply answered keeps its uploads until then, and loses them as any photo does: when it is deleted, or cleared with `/clear_hard`. When the customer is itself a business this bot serves (the user of another connection it serves, the bot's owner included once their own business is connected to it), its messages are kept as context but never answered: otherwise the bot, replying for both businesses, would answer itself without end. The bot's owner writing to a client's business without their own business connected is answered like any customer. In a Business chat every sender has an ordinary user's scope, the bot's owner and admins included: the forms only admins and owners may use (`/stats user <another user's id>`, `/clear <user_id>`, `/clear_hard <user_id>`, `/set_model`) are stored nowhere there, never run, and get no reply, not even a refusal; `/stats` shows no one's names, a bare `/clear` or `/clear_hard` clears only the sender's own messages, a failed reply shows no raw API error, voice notes are refused (the voice scope is an admin's or the owner's), and the command limit holds for everyone. The "Rate limit exceeded" notice goes out once per ban, not for every message the ban refuses. A message the rate limit refuses is refused before anything of it is stored: no row, nothing in memory, no upload. So is a command the command limit refuses, and a command addressed to another bot. An album is one message to the limit, checked as its first photo arrives; when it is refused, none of its photos is stored. With video on, its videos count too, one message each (see [Video watching](#video-watching)). The business owner's own messages and another served business's cost nothing, edits count as before, and a message a deletion or a `/clear` already took is not put to the limit at all. A reply the bot itself sent is not recorded twice. `/stats` counts the owner's messages as messages the owner sent, as before. When the business account disconnects the bot, or takes away its right to reply, the bot stops there at once: nothing more of a reply in progress is sent, though what of it already reached the customer is kept as the bot's reply, answering what it was for (a disconnect never erases a reply the customer read), and everything waiting to be answered there is dropped: text in its quiet window, messages queued behind a reply, albums still arriving, and photos, stickers and voice notes waiting for their turn or still being downloaded, uploaded or transcribed. Nothing new is answered there until the connection is enabled again; enabled again at once, the bot goes on with what arrives after that, while what was in progress before the disconnect still stops. Messages deleted in a Business chat, by either side, leave the conversation and are deleted for good, as with `/clear_hard`: the customer's, the owner's, the bot's replies (the whole reply when any of the messages it was sent as is deleted) and its notices, with the Files API uploads of their photos. Deleting one photo of an album takes only that photo, and the caption with the photo it is on; the album goes once its last photo does. A photo deleted before its own upload starts (while the bot downloads it from Telegram, which it may already have done, or while the rest of its album downloads) is not uploaded to the Files API, and the album's other photos are answered; one deleted once its upload has started is uploaded, then deleted from the Files API when the album's uploads are recorded, and the rest of the album is answered. Replies and albums stored before the bot recorded each message they stand for are matched by their first message only. A reply that may have reached the customer though its send failed (see Delivery) has no message number the bot knows, so no deletion can name it: it stays in the conversation as any reply, so its question is not answered again, and in a Business chat a deletion there of a message the bot holds no row of (other than its own progress notes, which it deletes itself, and, for half an hour, a message it refused before storing anything of it: one over the rate or command limit, or a command for another bot), sent after the message that reply answers, deletes it for good, from the conversation too, however long after it was sent (the message deleted may be it). A deletion reaches only that Business conversation's own rows, also once the bot no longer serves the connection (disabled, or its user taken off the allowlist): those rows exist only because it once did. A deletion handled before the message it deletes (Telegram can deliver both in one batch, which the bot handles concurrently) still takes it: the message is never stored, answered or uploaded (within half an hour, and for the newest 500 messages deleted in a chat), nor, for a photo of an album, its caption, whatever becomes of the album. Within the same bounds an edit of a deleted message is undone with it (the log then says the message "was deleted before it was stored"). Likewise a message sent before a `/clear` but handled after it is cleared with the rest, when it is from someone the clear covers; a `/clear` or `/clear_hard` itself still runs, whatever order it is handled in, so a `/clear_hard` handled after a later `/clear` deletes for good what that `/clear` deleted softly. An album the bot keeps aside without answering it (its photos could not be uploaded, or its connection was disabled while it arrived) is still reached by a deletion of its photos, its caption with them; one the rate limit refused was never stored at all. A deletion during a reply that read the deleted messages acts as a `/clear` of them would: a reply to them alone stops unsent; one that also answers other messages starts over without them, or, once on screen, is finished but kept out of the conversation. Deletions start replies over at most three times in ten minutes in one conversation, and six times in ten minutes across one customer's conversations with the businesses the bot serves: past that, a reply that read a deleted message still stops unsent, and what is left to answer is answered once the budget allows again (within a few minutes), or sooner, when a new message there is answered first.

> **Note:** A message sent on behalf of a channel, or by an anonymous admin, counts as the channel's or the group's own (Telegram's `sender_chat`), not as the stand-in user Telegram puts in `from` for all of them: each channel poster has their own messages, rate limit and command limit. On top of those, the channel posters of one chat share one user's rate limit and command limit there, so one person posting as many channels gets one user's worth in that chat: a message or command over that shared limit is refused before anything of it is stored, without a ban (which would silence every channel poster of the chat), and the chat is told once each time the shared limit runs dry. By design, one person posting as channels can so use up a chat's shared limit for every other channel poster there, for up to a day. A channel's post that Telegram forwards into its linked discussion group by itself (an automatic forward) is the channel's own: it takes nothing from the group's posters' shared limit, only from the channel's own limits. Anonymous admins all appear as the group itself, so the bot cannot tell them apart: they share one sender, and an anonymous admin's bare `/clear` of their own messages is refused. An admin's `/clear <id>` of such a sender (a channel's ID, or the group's own for its anonymous admins; both negative) deletes only that sender's messages: only a user's ID clears a private chat with the bot whole.

> **Note:** Messages stored before the bot kept conversations apart (before rows carried their Business connection) stay in the database and in `/stats`, but are never loaded into a conversation again: every conversation started afresh then. A clear still reaches them, soft for `/clear` and for good, photos' Files API uploads included, for `/clear_hard`: your own clear deletes your old messages in that chat; a clear of your private chat with the bot deletes all of its old rows, the bot's old replies included (and with them any old Business replies to you, which had the same chat ID and cannot be told apart); an admin's whole clear of a group without topics deletes the group's old rows, while in a forum, whose old rows cannot be told by topic, and in a channel's direct-messages chat, whose old rows cannot be told by user, only the admin's own go; the `<user_id>` forms delete that user's old rows, and their private chat's whole. A message deleted in a Business chat never matches them: a Business chat's message numbers are the business account's, and an old row with the same chat ID and number may be from the customer's private chat with the bot.

In forum groups each topic is a conversation of its own, and the bot replies in the topic the message was sent in. So is each topic of a private chat with the bot, when the bot has topics enabled (BotFather's forum topic mode): replies, drafts and Stop go to the topic, and a bare `/clear` there clears that topic. A reply thread in a group that is not a forum stays in the group's one conversation. In a channel's direct-messages chat (where the bot is an admin of the channel), each user's topic of direct messages is a conversation of its own, and replies go to that topic; a message there that names no topic is left unanswered. A message the channel itself sends there (an admin replying on the channel's behalf) is kept as the channel's side of that conversation, so later replies know what was said, and is never answered; unlike a business owner's reply in a Business chat, it does not stop the bot from answering the user's messages before it.

## Testing

The GitHub actions workflow already runs tests on every commit:

> [![CI](https://github.com/HugeFrog24/go-telegram-bot/actions/workflows/go-ci.yaml/badge.svg?branch=main)](https://github.com/HugeFrog24/go-telegram-bot/actions/workflows/go-ci.yaml)

However, you can run the tests locally using:

```bash
go test -race -v ./...
```

The tests never reach Anthropic, ElevenLabs or Telegram, whatever keys the machine holds: before any test runs, the test binary clears the Anthropic SDK's credential variables, gives it an empty config directory, points it and ElevenLabs at a local port nothing listens on, and refuses every connection to another machine and every DNS lookup; a run in which a test tried one fails. The tests that need `ffmpeg` and `ffprobe` skip without them on `PATH`; on Linux they run inside the sandbox, where the kernel has one.

## Storage

At the moment, a SQLite database (`./data/bot.db`) is used for persistent storage.

Remember to back it up regularly.

On Linux the bot makes what it creates its own user's alone (it sets umask 0077 as it starts): a new database and its `-wal` and `-shm` are 0600, a `data/` it makes itself 0700. So reading `data/bot.db` on the host, for a backup say, needs the bot's uid (1001 in the Docker example) or root. Files that exist keep their modes: an older database, and the `-wal` and `-shm` SQLite makes for it, stay as they were (the upgrade steps above make them private). Its process is not dumpable either: no other process of its user can read its environment or its memory under `/proc/<pid>`, or attach a debugger to it, and it leaves no core dump. Only a process with `CAP_SYS_PTRACE` can (the host's root can; a root inside the container, under the compose file's `cap_drop: ALL`, can't); `ps`, `pgrep` and the Docker health check see it as before. That covers the bot's own process alone: under the compose file's `init: true`, the container's PID 1 (`docker-init`) runs as the bot's user, stays dumpable and holds the same environment, so another process of that user can read it there. So keep the secrets in the config files (`telegram_token`, `anthropic_api_key`, `elevenlabs_api_key`, the MCP servers' `authorization_token`), not in the environment: that keeps them away from the processes that can read the environment, such as PID 1. It doesn't hide them from the bot's own user or group: the config files are group-readable (0640, the bot's group's), so any process of that user or group can read them.

Don't rewrite the `messages` table's list columns by hand: one holding the text `null` or an empty text, which the bot never writes, makes the bot's changes to that row (a strip of its dead uploads, an album's trim) fail, with an error in the log.

The database runs with SQLite's `secure_delete` on: what a `/clear_hard`, a Business deletion, the retention sweep, the user prune or the cleanup job deletes, and what a message's row kept for its uploads loses, is overwritten with zeros in the database file, not just marked free. SQLite's write-ahead log (`data/bot.db-wal`) still holds the pages as they were written, so after any of those, and after an edit replaces a message's text, a notice that never went out is deleted, or an upload journal entry (which names a chat and a message) is removed, the bot truncates the log within a minute (a `TRUNCATE` checkpoint, tried once a minute between all the bots of the process sharing the database; while another process is reading the database it is tried again a minute later; and every minute whenever the log holds anything, so what another process sharing the database erased, or a change the bot doesn't count as an erasure, such as a user's new username over the old, leaves it too, though once a try for those finds another process reading, it is logged and they wait ten minutes for the next: a long-lived reader elsewhere, such as a backup or replication tool or a `sqlite3` shell, delays their truncation by up to those ten minutes), keeps the log to 4 MiB after every checkpoint (`journal_size_limit`), and at shutdown truncates it once more and closes the database, which removes the log. As it starts, before any bot runs, it truncates the log too: a bot killed, crashed or cut off from power within that minute leaves what it erased in the log, until the next start. Content deleted before this version may still sit in the file's free pages; an operator can rewrite the file without it by stopping the bot and running `VACUUM` as the bot's user, never as root, as the bot wrote the file: `sudo -u telegram-bot sqlite3 /opt/go-telegram-bot/data/bot.db VACUUM` under systemd, or, from the Docker checkout, the image's own `sqlite3` in a one-off container of the bot's, with its temp files in `data/` (the container's `/var/tmp` may be too small for them): `docker compose run --rm --no-deps -e SQLITE_TMPDIR=/app/data --entrypoint sqlite3 telegram-bot /app/data/bot.db VACUUM`. A backup keeps whatever it held when taken, its copy of the log included: take one while the bot is stopped (there is no log then), or with `VACUUM INTO`, run the same way, which writes a compacted copy without free pages or log (`"VACUUM INTO '/opt/go-telegram-bot/data/backup.db'"` in place of `VACUUM` under systemd, `"VACUUM INTO '/app/data/backup.db'"` for Docker: a file in `data/`, made readable by all, so move it somewhere only you can read), and keep backups no longer than the retention you promise.

Photos are uploaded to Anthropic's Files API, and deleted from it with the message that holds them: by a deletion in a Business chat, a `/clear_hard`, or a photo the bot ends up not answering. A delete the Files API refuses or never answers is not lost: it is recorded in the database (the `file_cleanups` table) and a background job tries it again, a minute later, then after twice as long each time, at most six hours apart, until it goes through; a file the Files API no longer has counts as deleted. The record survives a restart. A `/clear_hard` that cannot delete some of the uploads it covers at once says so in its confirmation: how many are still to delete, and that their deletion is pending and will be retried. The deletes made at once (by a `/clear_hard`, a Business deletion, an album that loses a photo, or a photo the bot ends up not answering) go at most four a second, eight at once, between all the bots of the process, and each such batch waits at most five seconds for its turn: the rest are handed to the same job untried, done within a minute or so, and a `/clear_hard` says how many are not deleted yet and that their deletion is queued. If even the record of such a delete cannot be stored (it is tried three times), the confirmation says only that the file could not be deleted: nothing will retry it soon, and the message's row keeps the upload's id for a later sweep or clear. Until then the message's row stays, deleted, holding only the ids of its uploads still to delete and which bot and conversation (chat, Business connection, topic) it was in, with its stamps: its text, its sender's ID, username and role, its sticker, the Telegram messages it stood for, and its labels, notes and lookup record are gone at once (rows kept so by an earlier version are blanked the same way every time the bot starts, 500 a statement and 10,000 a run, a run a minute until done, so the bot's one database connection is never held long; a row whose blanking fails as it is kept, on a disk error or a lock another process holds too long, is blanked by that pass too, at the next retention sweep's time or the next start; that pass finds a row by the record of its pending delete, so one whose record could not be stored either is blanked by its ID instead, within the minute, by any bot of the process: this set of rows is kept in memory only, and one a process stops before blanking is left to the retention sweep). It keeps its conversation's scoping until its uploads are deleted: in a private chat or a Business chat, that chat is the customer's own Telegram ID. The job deletes it once its uploads are gone. No row keeps the id of an upload that was deleted, or found already gone: a photo the bot ends up not answering keeps its row, aside, without them.

Each bot keeps a stored message for `retention_days` days: 90 unless its config says otherwise, and `0` keeps every message for good. Once an hour, the first time a minute after the bot starts, it deletes for good every stored message of its own older than that, by its age (both when it was stored and the stamp that orders it in its conversation must be that old): in every chat and Business connection, messages a `/clear` deleted softly, notices, commands and rows from before conversations were kept apart included. As it starts, each bot logs how many messages its first run will delete (a count only, counted up to 100,000: past that the log says "at least" so many). A run deletes at most 10,000 messages; a backlog is worked through a run a minute. Their photos' uploads go to the cleanup job above, each message's row staying, deleted and with its text gone, until its uploads are. A message deleted so leaves the conversation's memory as well: a reply already being written from it is still sent and kept, and a message that old still waiting to be answered is not answered. Before each run the bot checks the host's clock against Telegram's time (the median of the `Date` of its latest seven Bot API answers, so no one answer dated wrong moves it, and never earlier than the latest date Telegram gave an update it got, all carried forward by the monotonic clock): while the host clock is more than five minutes ahead of it, or before Telegram has told the time at all, the run deletes nothing and says so in the log, so a clock set or jumped forward never deletes newer messages. While the host clock is more than five minutes behind Telegram's time (a board with no real-time clock, a VM restored from a snapshot, a boot before NTP syncs), each message is recorded as stored at Telegram's time instead, and the log says so (at most once an hour), so a clock that is behind never makes the backlog it receives look old once it is set right. At most once an hour, a run also deletes the user record (Telegram ID, username, role) of each of the bot's plain users who has no message left: one who is not the owner, whose role is `user`, who has no stored message of the bot's, deleted or not, and whose record was neither made nor changed (a promotion changes it) in the last hour. The owner, admins, users of any other role, and a user a rate-limit ban holds right now are kept; the delete checks all of this again, so a promotion, a message or a ban that lands while the run is under way keeps the record. A user deleted so is recorded again, as a plain user, when they next write. With `retention_days` 0 no user record is deleted.

Retention covers every bot whose messages or users the database holds, not only those running. One running bot (the first to sweep) also handles, in its own runs, each bot this process doesn't run, by the first of these rules that holds:

1. A bot seen in the last three hours is left alone. Every running bot records on its bot record when it was last seen (`last_seen_at`), as it starts and every half hour after, on a timer of its own that no slow Files API job holds up, so a bot another process runs against the same database is that process's to sweep.
2. A bot whose config here fails validation is left alone.
3. A bot whose config here is inactive (`"active": false`, a pause) is swept at that config's own `retention_days`, and its users pruned the same way: `0` keeps every message and user record, an unset value is the default 90, and a value out of range (or two inactive configs of the bot that disagree) leaves the bot alone.
4. A bot with no config here at all (its config removed or renamed, or no record of it left) is swept at the default 90 days, but only once it has gone unseen for more than 30 days. A bot never seen (no `last_seen_at`, or no bot record) is counted as seen the first time the sweeping bot finds it, so its 30 days start then; a bot with no record is given one, with no name, to hold that.

While any config file can't be read at all, none of these bots is swept. Either clock may be the wrong one: the host's, set or jumped, or Telegram's time, forged ahead by whatever serves the bot its answers (a TLS-intercepting proxy, a gateway with a bad clock). So every decision that deletes or strips something (whether a bot looks gone, whether a message's uploads have expired, whether an upload journal entry is past its life) goes by the earlier of the host's clock and Telegram's time, and is made only once Telegram has told the time; every stamp that keeps something (when a message was stored, when a bot was last seen, when the sweeping bot first found one) takes the later of the two, and a bot records that it runs only once Telegram has told the time (before that it skips the record, and logs it once); and nothing is swept while the host clock is ahead. So a clock jumped either way, or a Telegram time forged ahead, never makes a bot look gone, strips a live upload, or drops a fresh journal entry. What it can do is keep things longer: a Telegram time forged ahead keeps messages, bots and journal entries longer, by as much as it is ahead; a host clock behind keeps journal entries longer, by as much as it is behind. It can also make the bot notice an expired upload late, never early: a host clock behind, a Telegram time lagging, or an upload stamped while the host clock ran ahead leaves an expired photo in the request, which the Anthropic API refuses; the turn then takes that photo out and asks again, once for each photo the request names (20 at most), and still answers. So a clock off by more than an hour can add up to 20 requests to a turn, one after the other: no tokens are billed for them (per the Files API's documentation, a request naming a file it no longer has fails before inference), but each adds to the reply's latency and counts against the API key's rate limits. Past 20 such photos the turn fails, the user is told, and the next turn goes on without the photos already taken out. Before the first sweep of each such bot, the log says once which bot is swept, why, at what retention, and how many of its photos' uploads wait (IDs and counts only). Those uploads can only be deleted with that bot's own API key: they wait in the cleanup job's table until that bot runs again. If it never runs again with its key, they stay in the Files API workspace until they expire; with `retention_days` of 90 or more they never expire, and an operator can delete them through the Files API (the `file_cleanups` table lists their file IDs, by bot).

An upload can also reach the Files API with no message ever knowing it: one that timed out, or was in flight when the bot stopped, after Anthropic had stored it. So before each upload the bot writes an entry in its upload journal (the `upload_journals` table: the bot, the upload's name, and when), and only then sends it; if the entry can't be written, no upload is made and the photo fails as a failed upload does, the user being told. Once the upload's outcome is known (its file recorded on its message, deleted, or its delete handed to the cleanup job), the entry is removed. Once an hour, on a timer of its own (the first time a minute after the bot starts, and never more often while the retention sweep catches up), each bot lists the Files API, at most ten pages of 100 files a run, going on where the last run stopped, and tries at most 50 deletes of such files a run, failed ones included: only files an open entry of its own journal names exactly (an upload its own database started and never learned the outcome of: each upload is named `tg-<install>-<bot id>-<chat>-<message>-<nonce>.jpg`, `<nonce>` 16 random hex digits of its own, and its entry holds that whole name, so an entry names that one upload only, whenever it was made), named with its own upload prefix, `tg-<install>-<bot id>-`, older than an hour by the earliest of the host's clock, the Files API's own (its answer's `Date`) and Telegram's time, so an upload in flight is never taken even when the host clock runs fast, whether or not the Files API's answer carries a `Date` (a run before Telegram has told the time deletes nothing, with a `Date` or without one, as the host's clock and a `Date` wrong the same way could otherwise take an upload in flight, and logs it once), that no stored message of the chat the file's name carries holds, whichever bot's or Business connection's and deleted or not (the bot records an upload only on a message of the chat it named it for, so no other message can hold it; a name that carries no chat is never taken), and that are not already waiting for the cleanup job. As only an upload whose outcome the bot never learned is journaled, the reconcile never takes an upload the bot recorded on a message, wherever that message is; the look-up of the messages is a second check. A journaled file it finds held, deletes, or hands to the cleanup job has its entry removed, and the entries of the files a run cut short by its bound or by the Files API's rate limit did not get to stay open. An upload of a message Telegram delivered again after a restart is named with a nonce of its own, so neither upload ever takes the other's entry. Only uploads made before the nonce (by the versions that named them `tg-<install>-<bot id>-<chat>-<message>.jpg`, still reconciled by that exact name) can share a name: then each file takes the oldest open entry of its name, each entry going to one file only, and the others stay open; their entries are gone within 30 days. Two leftovers of those names remain until then, both ending within 30 days of the upgrade: a twin of such an upload that a message holds can take the only entry of its orphaned twin, which then stays until it expires (with no expiry, until an operator deletes it); and of two copies of the database running at once before the upgrade, each with an open entry of its own upload of the same message, one's reconcile can delete the other's upload, which the other's message holds: that message then goes on without its photo. An open entry holds the upload's name, and so the ID of the chat (in a private or Business chat, the customer's Telegram ID) and of the message it was for: it lasts as long as its upload can still exist, 30 days at most: `retention_days` + 1 days if the bot's `retention_days` was 1 to 29 as the upload was made, 30 days otherwise, whatever retention the bot runs at later. A paused bot's entries (one this process doesn't run) follow their uploads' own expiry too, not the `retention_days` the sweeping bot sweeps it at now (an inactive config's). An upload not reconciled by then is left to its expiry. Entries made before this rule (by versions that recorded no life on them) last up to 30 days, whatever the retention. When it was made only ages it (by Telegram's time when known): a Telegram time lagging or forged behind then can only drop it early, which leaves its upload to its expiry and deletes nothing. Uploads made before the journal existed, and those whose entries a restored backup lacks, are never reconciled: they stay in the Files API until they expire, or until an operator deletes them there. Nor, as the reconcile deletes only journaled uploads, are two kinds an earlier version's would have caught: a photo of a Business album deleted while it uploaded, whose delete fails and whose record for the cleanup job fails three times as well (its entry was closed as it was recorded on the album's message), and an upload whose entry reached the end of its life before the reconcile, lagging, came to its file. `<install>` is a random marker (16 hex digits) the bot makes the first time it starts against its database and keeps there: it comes from nothing in the config. So the files of other bots, of other software, and of other installs of this bot sharing the API key's workspace (a staging run, a container started without its volume, each with a database of its own and so a first bot numbered 1 as well) are never touched; nor are uploads named before the marker existed (`tg-<bot id>-<chat>-<message>`), which the reconcile never takes. A copy of the database is the same install, but its journal holds only its own uploads, each named with a nonce of its own: neither copy ever deletes an upload the other makes after the copy, even of a message both handle (only one in flight at the very moment of the copy, whose entry both then hold, could be taken by both). As a backstop for an upload nothing else deletes (one named before the marker existed, or one in a workspace the bot's key no longer reaches, where a delete answers 404 and counts as done), each upload is made to expire `retention_days` + 1 days after it, a day after the retention sweep would delete the message holding it, while `retention_days` is 1 to 89. With `retention_days` 0, or 90 or more, uploads get no expiry: the Files API allows 90 days at most, and an upload expiring before its message is deleted would take the image out of a conversation the bot still keeps. An upload's expiry is fixed when it is made, and stored on its message: raising `retention_days` later doesn't extend the uploads already made. A message whose uploads have expired, or will within the hour, is sent to the model without its images, a note standing in for each, and no longer names them; nothing else changes about it. The background jobs of all bots in the process make at most four Files API calls a second between them, and their deletes made at once at most four more: about 480 a minute, within the Files API's limit of about 500 a minute.

Future versions will support more robust storage backends.
