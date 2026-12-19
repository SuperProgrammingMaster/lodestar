<p align="center">
  <img src="assets/logo.png" alt="Lodestar" width="120" height="120">
</p>

<h1 align="center">lodestar</h1>

<p align="center"><b>Let a coding agent play Minecraft Bedrock survival</b></p>

<p align="center">Structured world observation + a fair-play action API + a real Bedrock server. Go, no mods.</p>

<p align="center">
  <a href="https://discord.gg/rNKWYb2V7v"><img src="https://img.shields.io/badge/Discord-Join_Server-5865F2?logo=discord&logoColor=white" alt="Discord"></a>
  <img src="https://img.shields.io/badge/minecraft-1.26.70_(Bedrock)-4c1" alt="Minecraft Bedrock 1.26.70">
  <img src="https://img.shields.io/badge/go-%E2%89%A51.26-00ADD8?logo=go&logoColor=white" alt="Go 1.26+">
  <img src="https://img.shields.io/badge/mods-none-lightgrey" alt="no mods">
  <img src="https://img.shields.io/badge/platform-Windows-0078D4?logo=windows&logoColor=white" alt="Windows">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-yellow" alt="MIT license"></a>
</p>

---

Lodestar connects an AI agent (Claude Code, or anything that can run a shell command or send HTTP) to a bot
that plays **vanilla Bedrock survival** on a real Bedrock Dedicated Server. The agent does not look at
screenshots. It reads the world as **data** (blocks, entities, inventory, events) and acts through a small
API that enforces the same limits a human player has.

Your friends can join the same world from the **Xbox friends tab** and watch the agent play.

```powershell
lodestar.exe get -compact digest                          # one cheap call that says where I am, what I have and what is around
lodestar.exe do obtain item=stone_pickaxe                 # inventory -> ground -> chests -> craft/smelt -> mine, automatically
lodestar.exe do goto x=10 y=64 z=-3 dig=true place=true   # walk, dig, bridge, pillar
lodestar.exe do plan text="Getting iron before night"     # shows up in game chat as [Plan] ...
```

## How it works

```
                        ┌──────────────────────── your PC ─────────────────────────┐
 coding agent           │                                                           │
 (Claude Code, ...) ──> │  lodestar CLI / HTTP API  ──>  bot  ──────────┐           │
   get / do / scripts   │   127.0.0.1:19280 (loopback)   (headless      ▼           │
                        │                               Bedrock client)  BDS 1.26.70│
 friends  ── Xbox friends tab / LAN ──>  gateway ───────────────────────^           │
                        └───────────────────────────────────────────────────────────┘
```

- **BDS** is the real, unmodified Bedrock Dedicated Server (survival, normal difficulty, cheats off). Lodestar
  starts and stops it for you.
- **The bot** is a headless Bedrock client written on [gophertunnel](https://github.com/sandertv/gophertunnel).
  It speaks the game protocol, so the server stays authoritative. Reach, line of sight, break times and
  recipes are all checked by the server, and the bot also refuses packets a human client could not send
  (commands, teleports, game-mode changes and so on).
- **The API** (`get` reads, `do` acts) is what the agent uses. Three layers share the work.

  | Layer | Speed | Examples |
  |---|---|---|
  | Reflexes in the bot | ~100 ms | eat when hungry, flee creepers, fight back, avoid lava and drowning, plus custom rules per bot |
  | JavaScript scripts run inside the server | game-tick speed | the agent writes a skill once (`chop_tree`, `strip_mine`, ...), saves it and reuses it |
  | The agent itself | seconds per decision | plans, picks goals, reacts to new situations |

- **Memory for long runs.** A token-budgeted `digest`, a deterministic `obtain` waterfall (no LLM call needed
  to gather an item), persistent world memory (remembered chests, points of interest), a verified skill
  library, and a shared goal queue for several bots.
- **The gateway** lets people join, through the Xbox friends tab (with an alt Xbox account) or over LAN. Players
  who join become spectators and can type `!ai` to teleport to the bot. Nothing they do changes the world.

## What the agent can do and see

**Do.** Walk, dig, bridge, pillar, climb and open doors (`goto`). Mine and place with real break times. Craft
(grid, crafting table, stonecutter, smithing), smelt, enchant, trade with villagers, and use the anvil and the
grindstone. Ride boats, horses and minecarts, and fly the elytra with rockets. Fight and chat. Send raw item
requests for any other screen.

**See.** Block states, break time, harvestability and reachability for every block in loaded chunks. Block
entities (sign text, chest and furnace contents once opened). Biome and weather. Estimated light level and
mob-spawn spots. Every nearby entity with type, health, hostility, target, armour and effects. Items on the
ground. Recipes, tags, trade offers and enchantment options. Block-change events. Chat, titles, sounds
(by id) and damage events.

The full reference is [docs/AGENT_GUIDE.md](docs/AGENT_GUIDE.md). The rules the bot must never break are in
[docs/RULES.md](docs/RULES.md).

## Limitations

Lodestar trades pixels for structure. Compared with projects where the agent only gets the screen, it looks
like this.

- **Wider observation.** The agent knows a block's name, state and break time, what is inside a chest it has
  opened, what a sign says, and what every nearby mob is doing, none of which a screenshot reliably gives.
  It also spends far fewer tokens per decision.
- **No vision.** The flip side is that there is no picture. It cannot read a map, judge how a build looks, or
  use a vision model. `reachable` and `blocked_by` tell it what is in line of sight, nothing more.
- **Range is the server's view distance** (8 chunks), and `find` searches up to 96 blocks. Unloaded chunks are
  unknown.
- **Decisions run at model speed.** Reflexes and scripts cover the fast parts, but a new situation waits for
  the agent's next turn. Combat is coarse (fixed hit cadence, no crits). Building has no fill or wall
  primitive, so a structure is placed block by block, usually from a script.
- **Some workstations have no dedicated action yet** (brewing, loom, cartography, beacon). They work through
  `move_item` and raw item requests and are less tested.
- **Light is an estimate**, and the block registry lags, so blocks newer than the bundled dragonfly are treated
  as `unknown`.
- **Tied to a BDS version.** Crafting, respawn and dimension-change handling were found by experiment on
  BDS 1.26.70. A game update can break them, and a newer BDS only works once gophertunnel supports its protocol.
- **Windows first.** The setup scripts are `.bat` and PowerShell. Other platforms are untested.
- **The API has no authentication beyond listening on loopback only.** Do not expose its port.

## Quick start (local)

You need Windows, [Go 1.26+](https://go.dev/dl/), the Bedrock Dedicated Server zip
(download it from the [official page](https://www.minecraft.net/en-us/download/server/bedrock)), and Minecraft
Bedrock on the same network. An Xbox account is only needed for the friends tab.

1. **Build.**
   ```powershell
   .\build.bat
   ```
   This produces `lodestar.exe`.
2. **Install BDS** into `bds/`. An existing world in `bds/worlds/` is never touched.
   ```powershell
   powershell -ExecutionPolicy Bypass -File scripts\setup-bds.ps1 -Zip C:\Downloads\bedrock-server-1.26.70.3.zip
   ```
3. **Start.** It runs LAN only until you log in to Xbox.
   ```powershell
   .\start.bat
   ```
   This starts BDS, the gateway, the agent API and a bot named `Gemini`.
4. **Join.** Open Minecraft, then Play → Servers → Add Server, and enter this PC's LAN IP with port `19172`.
5. **Stop** with `stop.bat` (or Ctrl+C). It saves the world first. Killing the process from Task Manager loses
   everything since the last autosave.

Your own settings go in `local.bat` next to `start.bat` (not committed).

```bat
set WORLD_NAME=My AI survival world
set CHAT_LANG=en
set CAN_PLAY=FriendA,FriendB
set BOT=Gemini
set LOCAL_ONLY=1
```

### Let an agent play

Open Claude Code (or another coding agent) in this folder and ask something like this.

> Start playing survival with the bot. Get wood, make tools, and build a shelter before night.

The agent reads `CLAUDE.md` and `AGENTS.md`, then `docs/RULES.md` and `docs/AGENT_GUIDE.md`, and controls the
bot with `lodestar.exe get/do`. Its next plan appears in game chat as `[Plan] ...`. Everything the bot does is
logged in `logs/agent/actions_<date>.jsonl`.

Any other agent works the same way. It only needs to run shell commands, or call the HTTP API on
`127.0.0.1:19280` directly.

### Let friends watch (Xbox friends tab)

1. Run `login.bat`, then open the address it shows and enter the code. **Use an alt account made for the server,
   not your main one.** The token is saved in `data/gateway/token_cache.json`. Treat it like a password and
   never share or commit it.
2. Once, in an admin PowerShell, allow the connections through the firewall.
   ```powershell
   powershell -ExecutionPolicy Bypass -File scripts\open-firewall.ps1
   ```
3. Run `start.bat` again. With a login it publishes to the friends tab. A friend adds the alt account as an
   Xbox friend, then opens Minecraft → Play → **Friends** to see the world.

Do not run two gateways with the **same alt account** at the same time, because their sessions overwrite each
other.

<details>
<summary><b>Server options</b> (<code>lodestar.exe serve -h</code>)</summary>

| Option | Default | Meaning |
|---|---|---|
| `-xbox` | off | publish to the Xbox friends tab |
| `-bots Gemini` | none | bots to connect at start (comma-separated) |
| `-name "..."` | `AI가 야생하는 거 구경하기` | world name in the friends tab |
| `-lang en` | `en` | language the players chat in. The agent is told to use it, and plan lines get a prefix in it |
| `-setting 3` | 3 | who may join from the friends tab (1 invite only, 2 friends, 3 friends of friends) |
| `-max 20` | 20 | player limit |
| `-lan :19172` | on | LAN join port (private IPs only) |
| `-api 127.0.0.1:19280` | | agent API (loopback only) |
| `-spectate` | on | players who join become spectators (bots excluded), and `-spectate=false` keeps survival |
| `-can-play "A,B"` | none | players who keep survival and play alongside the AI (ASCII names only) |
| `-capture-item-requests` | off | log real players' inventory requests to `logs/gateway/item_requests.jsonl`, to learn screens the bot does not know yet |

</details>

<details>
<summary><b>Folders and ports</b></summary>

| Path | Contents |
|---|---|
| `cmd/lodestar`, `internal/` | the program, made of `gateway`, `bot`, `api`, `bdsproc`, `bdsnet`, `terrain` and `physics` |
| `docs/` | agent guide and rules |
| `bds/` | BDS and its world (`bds/worlds/wild`), not committed |
| `data/gateway/` | Xbox token and gateway state (secret), not committed |
| `data/admin.token` | one-time token for `lodestar stop` (new at every start), not committed |
| `data/scripts/` | the agent's saved scripts (`*.js`) |
| `logs/` | BDS console, gateway, and the bot's action log, not committed |

| Port | Use | Exposed |
|---|---|---|
| TCP 19144 (127.0.0.1) | BDS signaling (NetherNet) | no |
| UDP 19210 | friends-tab WebRTC | needs the firewall rule |
| UDP 19172 | LAN join | private networks only |
| TCP 19280 (127.0.0.1) | agent API | no |

</details>

## Troubleshooting

- **Not in the friends tab.** Check that there is a login, that you are friends with the alt, and that no other
  gateway uses the same alt. `lodestar.exe check` (while the server runs) must report 1 handle.
- **The bot keeps disconnecting.** Look for `bot disconnected ... reason=` in the server window. It reconnects by
  itself. If it happens right after a dimension change or a respawn, run with `LODESTAR_DEBUG_DIM=1` to log the
  packet order at that moment.
- **"BDS exited by itself".** Check the last log in `logs/bds/` and run `start.bat` again.
- **Port in use.** Another Lodestar is still running, so run `stop.bat`.

## Development

```powershell
go build -o lodestar.exe ./cmd/lodestar
go test ./internal/...
```

The Go module is `github.com/SuperProgrammingMaster/lodestar`. Do not weaken the bot's fairness checks (reach, line of sight, break times,
blocked raw packets) unless you mean to change what the project is.

## Community

Questions, bug reports and show-and-tell all go to the [Discord](https://discord.gg/rNKWYb2V7v).

## License

Lodestar is released under the [MIT License](LICENSE). The license covers the code and the docs. The logo is
based on a Minecraft texture and is not covered by it.

## Disclaimer

Lodestar is an unofficial fan project. It is not affiliated with, endorsed by, or sponsored by Mojang Studios,
Microsoft, or Anthropic. Minecraft is a trademark of Mojang Studios. The logo is a rendering of the in-game
lodestone block texture. You must download Bedrock Dedicated Server yourself and accept its license, and it is
not included here.
