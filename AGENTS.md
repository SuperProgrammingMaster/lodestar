# lodestar: instructions for AI agents

There are two kinds of work in this folder. Decide which one you were asked for.

## A. Playing: controlling the Minecraft bot

If the person asks you to play, control the bot, or do something in the Minecraft world:

1. Read `docs/RULES.md` first (what you must never do), then `docs/AGENT_GUIDE.md` (how to control the bot).
2. The server is already running (the person starts it with `start.bat`). Do not start, stop, or rebuild it.
3. Control the bot through `.\lodestar.exe` (or the HTTP API on `127.0.0.1:19280`):
   - **Manage bots**: `bots` (list), `join <Name>` (spawn/join), `leave <Name>` (disconnect).
   - **Token-efficient observation**: prefer `get -compact digest` (or set `LODESTAR_COMPACT=1`) over multiple full `state`/`inventory`/`entities` calls; use `get -compact blackboard` for multi-bot goals and memory.
   - **High-level execution**: use `do obtain item=<item> count=<n>` (auto-checks inventory → ground → remembered chests → craft/smelt → mine with best tool), and reuse verified JS skills in `data/scripts/` (`chop_tree`, `strip_mine`, `sleep_nearby`, or `get skills`).
   - **Reflexes & safety**: install starter survival rules with `do reflex_presets`, customize via `do reflex_add`/`reflex_edit`/`reflex_del`, and protect builds with `do zone_add` / mark places with `do poi_set`.
   - **Goals**: track multi-step work via `do goal_add`, `do goal_claim`, `do goal_done`, `do goal_fail`.
4. Post your next plan in game chat with `do plan text="..."` when you start a goal, when the plan changes, and every few minutes (one short sentence in the `chat_language` that `get state` reports, at most 120 characters).
5. Never read or print `data/gateway/token_cache.json` or `data/admin.token`, and never edit `bds/` or the server settings.

## B. Developing the lodestar code

If the person asks you to change the code: this is a Go module (`github.com/SuperProgrammingMaster/lodestar`). The README explains the architecture and the limits; the protocol findings are in the comments next to the code that depends on them.
Build with `go build -o lodestar.exe ./cmd/lodestar`, test with `go test ./internal/...`.
Do not weaken the bot's fairness checks (reach, line of sight, break times, blocked raw packets) unless the person explicitly asks.
