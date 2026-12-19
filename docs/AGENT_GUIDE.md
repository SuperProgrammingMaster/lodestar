# Bot control guide

This guide is for the **AI (coding agent) that controls the bot**.
Read [RULES.md](RULES.md) (what you must never do) before you start.

## 1. The setup at a glance

```
friends (Xbox friends tab / LAN) ──> gateway ──┐
                                               ├──> BDS (Minecraft Bedrock server, survival/normal)
AI bot (headless client) ──────────────────────┘
        ^
        │ HTTP JSON (127.0.0.1:19280, this PC only)
        │
   you (the AI agent): lodestar.exe get/do  or curl
```

- The bot is a client connected to BDS like a real player. The server treats it as any other player
  (survival, no cheats).
- You control the bot through a **local HTTP API**. Moving, mining, placing, crafting, fighting, eating
  and chatting are each one API call.
- A person runs the server (`lodestar serve`). You never start or stop it.
- People who join are usually **spectators** (switched automatically). They come to watch you; typing
  `!ai` in chat teleports them to you (you do not see that line). Spectators cannot change blocks or hit
  you, and mobs ignore them. When someone talks to you in chat, answer briefly (see the chat rules).
- Talk to the players in their language: `get state` returns `chat_language` (e.g. `en`, `ko`).

## 2. Getting started

### The command tool

`lodestar.exe` is also the API client. Work in this repository's folder.

```powershell
.\lodestar.exe get state                       # the bot's state
.\lodestar.exe get find block=oak_log          # find oak logs nearby
.\lodestar.exe do goto x=10 y=64 z=-3 range=2  # walk there
.\lodestar.exe do break x=10 y=65 z=-3         # mine a block
```

- `get <what>` reads (GET), `do <action>` acts (POST), `call <METHOD> <path>` is any API call.
- Arguments are `key=value`. Numbers and true/false are sent as such; a value starting with `{` or `[` is
  sent as JSON.
- The bot: `-b Gemini`, or the environment variable `LODESTAR_BOT`, or nothing when there is one bot.
- Answers are always JSON. Actions answer `{"ok":true,"result":...}` or `{"ok":false,"error":"...","partial":...}`.

curl works too: `curl -s localhost:19280/bots/Gemini/state`,
`curl -s -X POST localhost:19280/bots/Gemini/goto -d '{"x":10,"y":64,"z":-3,"range":2}'`.

### Joining with a bot

The server may already have connected one (`-bots Gemini`). Check with `bots`; to spawn or remove an AI bot with any name:

```powershell
.\lodestar.exe bots                             # list connected bots
.\lodestar.exe join Claude                      # spawn/connect a bot named Claude (alias: spawn)
.\lodestar.exe leave Claude                     # disconnect and remove Claude
```

- Names are 3-16 letters, digits or `_`. **Use a name that is clearly an AI's** (e.g. `Gemini`, `Claude`, `Codex`; never a real player's name) so people can tell it is a bot (see RULES).
- When multiple bots are connected, select which one to control with `-b Claude` or `$env:LODESTAR_BOT="Claude"`.
- After a disconnect (a server restart, for example) the bot rejoins by itself. At most 4 bots per server.

## 3. Coordinates and directions

- Block coordinates `x, y, z`: **x = east (+)**, **y = up (+)**, **z = south (+)**. The bot's `block` is
  the block its feet are in; the floor is `y-1`, the head `y+1`.
- yaw: 0 = south (+z), 90 = west (-x), 180/-180 = north (-z), -90 = east (+x). pitch: -90 up, 0 level,
  90 down.
- `time_of_day`: 0 sunrise, 6000 noon, 12000 sunset, 13000-23000 night (monsters), 18000 midnight.
- Heights: overworld -64 to 319, sea level 63. Diamonds around y -64 to 16 (most near -58).

## 4. The basic loop

1. **Look**: `get state` (health, food, position, time), then `get surface` / `get find` / `get entities`.
2. **Announce**: post your next step with `do plan text=...` (section 6, required).
3. **Act**: `do goto`, `do break`, `do collect`, `do craft` and so on. **One action per bot at a time**;
   the call returns when the action is done (a long goto takes tens of seconds).
4. **Check**: read `result`/`error`, and `get events since=<n>` for what happened meanwhile (hits, chat,
   death, pickups).
5. Repeat. With `health` at 8 or less, or at nightfall, take care of safety first.

`do stop` cancels the running action (always accepted, even while busy).

## 5. API reference

Every path is under `/bots/{name}/...`. In the CLI: `get <last part>`, `do <last part>`.

### 5.1 Looking (any time, also while an action runs)

| Call | What you get |
|---|---|
| `get state` | position, health, food, saturation, XP, dimension, time, night, current action, last plan, position corrections, `chat_language` |
| `get inventory` | items by slot, held slot, free slots, totals per item; the open container if any |
| `get events since=N wait=S kinds=a,b limit=L` | the event log. Pass `next_since` as the next `since`. `wait=20` waits up to 20 s for a new event (use it instead of polling) |
| `get entities radius=R type=T` | mobs/players nearby (`id`, type, position, distance, held item, `health`/`max_health`, `hostile`, `baby`, `tamed`, `owner`, `target` — `"you"` when it is after the bot) and items on the ground (`items`) |
| `get block x= y= z=` | one block: name, states, solid, break time with the held tool (`break_ms`), `harvestable`, `reachable` (distance and line of sight), what hides it (`blocked_by`) |
| `get find block=name radius=R limit=L` | blocks whose name contains the text, nearest first (`log` = every log). Radius up to 96, height ±40 |
| `get region x1= y1= z1= x2= y2= z2=` | a box as a letter map, layer by layer (at most 32768 blocks), with a palette |
| `get surface radius=R` | a top-down map: top block letters plus the height relative to the bot's feet (`+2`, `-1`, `?` = not loaded) |
| `get recipes item= input= block= id= can_make=true limit=` | recipes by output, by an ingredient, by workstation (`crafting_table`, `stonecutter`, `smithing_table`, `furnace`, `blast_furnace`, `smoker`, `campfire`, `special`), one `id`, or only those you can make now. Each has `id`, `inputs` (item, `tag:<tag>` or `molang:<expr>`), `block`, `can_make_now` and `missing` |
| `get recipe_tags` | every item tag the server's recipes use, with the inventory items that count for it |
| `get item name=` | facts about an item: stack size, tags, fuel or not, what it smelts into, how many recipes make/use it |
| `get trades` / `get enchant_options` | the offers of the open trading screen / the three options of the open enchanting table |
| `get world x= y= z=` | biome, weather, light, time at a spot (default: your feet) |
| `get light x= y= z=` / `get dark_spots radius= night=true` | estimated block/sky light; standing spots where monsters can spawn (now, or at night) |
| `get block_entities radius= type=` | chests, furnaces, signs (with text), beds, spawners ... nearby, with a short summary |
| `get path x= y= z= range=` + `goto`'s options | plans a route without walking: steps with their kind (walk, jump, climb, door, dig, bridge, pillar, ...) |
| `get packets ...` | the packet log (section 10) |
| `get bots` | connected bots (`get help` = API summary, including `chat_language`) |

### 5.2 Acting (one per bot at a time; 409 while busy)

| Action | Parameters | What it does |
|---|---|---|
| `goto` | `x y z range sprint timeout_ms` + `dig place place_item dig_blocks avoid no_doors no_climb max_drop dig_cost place_cost max_nodes` | plans and walks a route: walking, jumps, drops (up to `max_drop`, default 3), swimming, ladders/vines, doors. With `dig=true` it mines through natural blocks (or only `dig_blocks=a,b`); with `place=true` it bridges gaps and pillars up with `place_item` (default: cobblestone/dirt/...). `avoid=a,b` = never step on those. Replans when the world changes; on failure tells you the closest reachable spot |
| `move` | `forward strafe jump sprint sneak yaw pitch ms` | holds keys for `ms` (forward 1 = ahead, -1 = back, strafe 1 = left). For small adjustments |
| `keys` | `forward strafe jump sprint sneak yaw pitch` or `release=true` | holds keys **until changed** (like a player holding W). Returns at once; other actions can run meanwhile (they keep your keys). `release=true` lets go |
| `pillar` | `count item` | jumps and places blocks under itself `count` times (gets you up) |
| `bridge` | `direction count distance item` | sneaks backwards to an edge and places blocks forward (`direction=north|south|east|west` or a yaw) |
| `watch_blocks` | `radius blocks states liquids max_per_s` | turns on `block` events for changes near the bot (default radius 8, only real block changes) |
| `look` | `yaw pitch` or `x y z` | turns the head |
| `break` | `x y z tool hold_ms` | mines a block. `tool=stone_pickaxe` takes that tool in hand first. Needs a visible face within 4.5 blocks |
| `place` | `x y z item` | places a block in that cell (needs a solid neighbour whose face is visible). Not into your own body |
| `use_block` | `x y z item` | right-clicks a block: crafting table, chest, furnace, doors, levers, buttons, beds. The opened container comes back in the answer |
| `use_item` | `item hold_ms` | uses the held item (draw a bow with `hold_ms=1000`, buckets, ...) |
| `eat` | `item` | eats (not possible with a full food bar) |
| `attack` | `id times chase` | hits a mob/player within 3 blocks. `times=5` = 5 hits 0.55 s apart, `chase=true` follows the target. Stops when it dies |
| `interact` | `id item` | right-clicks a mob (feed, shear, milk, trade) |
| `mount` | `id` | gets into a boat or minecart, onto a tamed and saddled horse (donkey, mule, camel, saddled pig) |
| `drive` | `x z range timeout_ms` | steers the vehicle toward a point (boats paddle and turn, horses follow the look, a minecart gets a push and rolls along its rails). Stops within `range` (2) or after 6 s without progress |
| `dismount` | | gets out |
| `glide` | `x z rockets timeout_ms` | flies with the elytra (worn in the chest slot) toward a point and lands. Without rockets call it while falling (off a cliff or pillar); `rockets=true` takes off from flat ground and uses `firework_rocket`s to climb and keep speed |
| `collect` | `radius item` | walks over the items on the ground nearby. The answer has `gained` and `left_on_ground` |
| `craft` | `item count` or `recipe` | crafts from the inventory, several at once when it can. 3x3 recipes need an open crafting table, stonecutter and smithing recipes an open stonecutter / smithing table (`use_block` first). `recipe=<id>` picks one recipe from `get recipes` (needed for armour trims) |
| `smelt` | `item count fuel wait_ms` | with a furnace / blast furnace / smoker open: puts the items and enough fuel in, waits and takes the result (10 s per item, 5 s in the fast ones) |
| `enchant` | `item` then `option` | with an enchanting table open: `item=` puts it and lapis in and returns the 3 options; `option=0-2` enchants (costs option+1 levels and lapis) |
| `trade` | `index times` | with a villager's trading screen open (`interact id=`): buys offer `index` `times` times |
| `anvil` | `item material rename` | with an anvil open: combines (`material` = book, same tool, or repair material) and/or renames. `item=inv:12` picks one of several same items |
| `grindstone` | `item second` | with a grindstone open: removes the enchantments (curses stay) from `item`, or combines it with `second` (same kind) into one with both durabilities plus 5%. Built from a real client's capture; not yet tested with the bot |
| `item_request` | `actions filters result` | a raw inventory request for anything the actions above do not cover (section 5.5) |
| `select` | `slot` | selects hotbar slot 0-8 |
| `hold` | `item` | takes that item in hand (moves it to the hotbar if needed) |
| `equip` | `item offhand` | wears armour / puts a shield or totem in the off hand |
| `move_item` | `from to count` | moves items between slots: `inv:0`-`inv:35` (0-8 hotbar), `hotbar:3`, `armor:head|chest|legs|feet`, `offhand`, `container:N` (the open chest/furnace), `ui:N` / `ui:<name>` (workstation slots, `GET /ui-slots`) |
| `drop` | `slot` or `item`, `count` | drops items |
| `close_container` | | closes the open container (items left in workstation slots come back first) |
| `respawn` | | the respawn button of the death screen (normally automatic) |
| `form` | `id response` | answers a server form (see the `form` event) |
| `packet` | `type fields` | sends a raw packet (section 10) |
| `stop` | | cancels the running action (always possible) |
| `chat` | `text` | chat (one line every 1.5 s) |
| `plan` | `text` | chat as `[Plan] text`, prefix in `chat_language` (once every 8 s, 120 characters) — section 6 |

### 5.3 Status codes

- `200` success. `422` the action failed (`error` says why and usually what to do next; `partial` has
  what was done).
- `409` the bot is busy with another action or dead. `429` chat/plan too often (wait and retry).
- `404` no such bot. `400` bad parameters.

### 5.4 Event kinds

`chat` (`source` = sender), `hurt` (someone took damage: `text` = name, `self` for you), `death` (a mob
died), `died` (you died: the death message), `respawn`, `health` (`n` = health × 100), `hunger`
(`n` = 0-20), `pickup`, `container` (opened/closed), `teleport`, `correction` (the server moved you back),
`dimension`, `effect+`/`effect-`, `form`, `title`/`subtitle`/`actionbar`, `sound`, `disconnect`,
`block` (a watched block changed, see `watch_blocks`), `weather`, `ride` (got into or out of a vehicle),
`reflex` (a reflex took over, section 9),
`script` (a script started, called `notify`, or ended).

Between long tasks, read only what you need: `get events since=<last next_since> kinds=chat,hurt,died`.
**Check regularly whether someone talked to you** (`kinds=chat`). A `source` equal to your own bot name is
your own message: ignore it. System messages come as translation keys with parameters:
`multiplayer.player.joined (Steve)` = Steve joined, `death.attack.mob (Gemini, entity.zombie.name)` =
killed by a zombie.

### 5.5 Workstations and raw item requests

The actions `craft`, `smelt`, `enchant`, `trade` and `anvil` cover the usual screens. Everything else that
moves items (a loom, a beacon, cartography, special recipes, half-finished screens) goes through
`item_request`, the game's own inventory request:

```powershell
# req.json: [{"type":"place","count":1,"from":"inv:3","to":"ui:loom_input"}]
.\lodestar.exe do item_request actions=@req.json
```

(`k=@file` sends the file's text. Use it for any JSON: Windows PowerShell drops the inner `"` of JSON
typed on the command line.)

- Action types: `place`/`take` (`count from to`), `swap`, `drop`/`destroy`/`consume` (`count from`),
  `craft` (`recipe times`), `auto_craft` (`recipe times ingredients`), `craft_optional` (`recipe filter`,
  with `filters=["new name"]`), `grindstone`, `loom` (`pattern times`), `results` (only with `auto_craft`),
  `beacon` (`primary secondary`).
- `output` names the slot a craft puts its result in; `result=<item>` tells the bot what that item is.
- Slots of the workstation screens: `GET /ui-slots` (`ui:1` anvil input, `ui:14` enchanting input, ...).
- The server checks every request; a refused one changes nothing and says why. The bot refuses a few
  shapes that crashed the server in tests.
- Known not to work yet: brewing (use `move_item` with the brewing stand's `container:N` slots). The
  grindstone has its own action now (`grindstone`), built from a real client's request.

## 6. Plan announcements (required)

So the people watching know what the bot is about to do, **post a short summary of your next plan in chat.**

```powershell
.\lodestar.exe do plan text="Getting 10 logs, then a crafting table and a wooden pickaxe"
```

- It shows in chat as `[Plan] Getting 10 logs ...` (the prefix follows `chat_language`).
- **When**: when you start a new goal, when the plan changes (danger, failure, a request from someone),
  and during long tasks roughly every 3-5 minutes with progress and the next step.
- **How**: one sentence in `chat_language`, at most 120 characters, concrete ("going down to y=-58 for
  diamonds", "night: building a shelter and waiting").
- **Not too often**: at least 8 s apart (the server enforces it). No repeats. Not after every action.
- When someone asks you something in chat, answer briefly with `do chat`.

## 7. Common tasks

### 7.1 Day one: wood → crafting table → wooden pickaxe

```powershell
.\lodestar.exe do plan text="Getting wood for a crafting table and a wooden pickaxe"
.\lodestar.exe get find block=log radius=48 limit=5      # nearest logs
.\lodestar.exe do goto x=-533 y=69 z=131 range=2          # next to one
.\lodestar.exe do break x=-533 y=70 z=132                 # about 3 s by hand
.\lodestar.exe do collect radius=6                         # pick the log up
# with 4-5 logs:
.\lodestar.exe do craft item=oak_planks count=16           # planks of the log's wood (acacia_planks, ...)
.\lodestar.exe do craft item=stick count=4
.\lodestar.exe do craft item=crafting_table
.\lodestar.exe do place x=-529 y=69 z=131 item=crafting_table
.\lodestar.exe do use_block x=-529 y=69 z=131               # open the crafting table
.\lodestar.exe do craft item=wooden_pickaxe
.\lodestar.exe do close_container
```

- Plank names follow the wood (check with `get recipes item=stick`). Sticks and crafting tables take any
  planks.
- `craft count` is "at least this many" (planks come 4 at a time).

### 7.2 Stone tools

Stone mined with a wooden pickaxe drops cobblestone. 3 cobblestone + 2 sticks = `stone_pickaxe`.
`break ... tool=wooden_pickaxe` takes the tool in hand. Stone mined without a pickaxe drops nothing
(`harvestable:false`).

### 7.3 Digging down / blocked ways

- When `goto` says `no walkable path ...; the closest reachable standing spot is (x,y,z)`: go there, mine
  what is in the way with `break`, and try again.
- `break` saying `cannot be seen from here: X at (...) is in the way`: mine X first or move.
- Digging straight down under your feet is dangerous (lava, cave drops). Dig a staircase (one forward,
  one down).
- Take care near `lava`. `goto` avoids lava, fire and cactus cells.

### 7.4 Food and health

- Get food when `food` is 14 or less. At 18+ with missing health you heal naturally.
- Hunt animals (cow/pig/chicken/sheep) with `attack id=.. times=10 chase=true`, then `collect`; cooked
  meat in a furnace is better.
- `eat item=cooked_beef` and so on. Not possible at food 20.

### 7.5 Night

- After 13000 zombies, skeletons and creepers spawn. The first night, a small closed room of dirt/stone
  (2 blocks high) is the safe choice.
- With a bed, `use_block` on it sleeps (the night only skips when every player sleeps).
- Run far from a creeper that comes within 3 blocks.

### 7.6 Chests and furnaces

- `use_block` opens one; the answer has `container` (type, position, slots).
- Put in / take out: `move_item from=inv:3 to=container:0` / `move_item from=container:2 to=inv:10`.
- Furnace: `use_block` on it, then `smelt item=raw_iron count=8` (picks a fuel unless you give `fuel=`).
  For long batches, fill it with `move_item` (`container:0` input, `container:1` fuel, `container:2`
  result), close it, and come back later (10 s per item).
- `close_container` when done. **Never open other people's chests** (RULES).

### 7.7 Getting up, across and through

- `goto ... dig=true place=true` plans routes that mine through and build over things. It only digs
  natural blocks (never chests, doors, crafted blocks) unless you list them in `dig_blocks`.
- `pillar count=3` to get up 3 blocks; `bridge direction=east count=5` across a gap.
- Check a route first with `get path x= y= z= dig=true place=true`: it lists the steps and the blocks it
  would use.

### 7.8 Enchanting, trading, the anvil

- Enchanting: `use_block` the table, `enchant item=iron_sword` (shows the options), `enchant option=2`.
  Bookshelves around the table and your XP level decide the options.
- Trading: `interact id=<villager>`, `get trades`, `trade index=3 times=2`, `close_container`.
- Anvil: `use_block` it, `anvil item=iron_sword material=enchanted_book`, or `rename="Name"`.
- After an anvil or enchant the bot shows what it expects the item to be (`note` on the item); the server
  resends the exact item later.

### 7.9 Boats, horses, minecarts, the elytra

- Boat: find one or place one on water (`use_item item=oak_boat` looking at the water; untested),
  `mount id=<boat>`, `drive x= z=`, `dismount` at the shore. About 8 blocks per second; it stops at land.
- Horse: it must be tamed (ride it repeatedly with `mount` until it stops throwing you off) and saddled
  (`interact id=<horse> item=saddle`). Then `mount` and `drive`. Fast over flat land; no jumps yet.
- Minecart: `mount` it on rails and `drive` toward the end of the line: it gets a push and follows the
  rails (powered rails keep it going). `dismount` where it stops.
- `get state` shows `riding` (vehicle, id, position, speed, driver) while you sit in something.
- Elytra: `equip item=elytra`. From a cliff or a pillar at least ~20 blocks high: walk off
  (`keys forward=1`) and call `glide x= z=` while falling; it glides about 1 block forward per 1 block
  down. With `firework_rocket`s: `glide x= z= rockets=true` takes off from open ground (it refuses when
  trees, a slope or a roof are in the climb: move to a clearing or a hilltop) and climbs over ridges.
  Hitting a wall or the ground steeply at speed hurts (death message `flyIntoWall`): fly with full health
  and keep the target in open terrain. The elytra wears out (432 seconds of flight): its `damage` in
  `get inventory` counts up and at 431 it no longer opens (repair it at an anvil with phantom_membrane).

## 8. Scripts: automate with JavaScript

When a task repeats (mine a vein, farm, smelt batches, guard a spot), write a script instead of calling
actions one by one. A script runs **inside the server**, next to the bot, so its loop reacts in
milliseconds and does not cost you a tool call per step.

```powershell
.\lodestar.exe do script code=@mine_logs.js args=@args.json timeout_s=600   # code and args from files
.\lodestar.exe get scripts/current wait=30          # status, result, logs (wait = until it ends)
.\lodestar.exe do stop                              # stops the script too
```

A script, `mine_logs.js`:

```js
// description: cut the nearest logs and pick them up
var want = args.n || 8;
bot.plan("Cutting " + want + " logs nearby");
while (bot.inventory().totals.oak_log < want) {
  var logs = bot.find({block: "log", radius: 32, limit: 1});
  if (!logs.length) { log("no logs left"); break; }
  var p = logs[0].pos;
  var r = bot.try("goto", {x: p[0], y: p[1], z: p[2], range: 3});
  if (!r.ok) { log("cannot reach " + p + ": " + r.error); continue; }
  bot.break({x: p[0], y: p[1], z: p[2]});
  bot.collect({radius: 6});
}
return bot.inventory().totals;
```

- Every action is `bot.<action>({...})` (also `bot.do("goto", {...})`); it waits for the action and returns
  its result, or **throws** on failure. `bot.try(name, {...})` returns `{ok, result, error}` instead.
- Every read is `bot.<read>({...})` (`bot.state()`, `bot.find({...})`, `bot.recipes({...})`, ...) or
  `bot.get(name, {...})`.
- Instant helpers (no action lock): `bot.keys({forward:1, sprint:true}, ms)`, `bot.release()`,
  `bot.lookAt(x, y, z)`, `bot.status()`, `bot.pos()`, `bot.mark()` + `bot.since(mark)` (events after a
  mark), `bot.waitFor("hurt,died", ms)`, `bot.chat(text)`, `bot.plan(text)`.
- Globals: `args`, `sleep(ms)`, `tick()` (50 ms), `now()`, `log(...)`, `notify(text)` (a `script` event you
  can wait for), `include("name")` (another saved script).
- One script per bot. While it runs, your own `do ...` calls get 409 (`stop` always works). Reads work.
  Default limit 600 s, at most 3600 s (`timeout_s`).
- **Save scripts that work** so you and later agents can reuse them:
  `call POST /scripts name=mine_logs code=@mine_logs.js`, then `do script name=mine_logs args=...`.
  `call GET /scripts` lists them with their `// description:` line. They are in `data/scripts/`.
- Scripts follow the same rules (RULES.md) as everything else; the actions inside them are logged too.

## 9. Reflexes

The bot reacts by itself to a few dangers, even while an action or script runs (`reflex` events say when):
eats when food is low, runs from a creeper that is about to blow, runs when health is very low, and hits
back at a hostile mob that hurts it.

```powershell
.\lodestar.exe get reflexes
.\lodestar.exe do reflexes fight_back=false eat_below=10     # change some
.\lodestar.exe do reflexes all=false                          # all off (you take full control)
```

Settings: `auto_eat eat_below flee_creepers flee_radius flee_below_health fight_back fight_hits escape_lava avoid_drowning air_below auto_shield`,
`defaults=true` resets. An urgent reflex interrupts the running action (it then fails with a note);
check `get events kinds=reflex` when an action stopped unexpectedly.

### Custom AI Reflex Rules (PriorityArbiter)

You can add, edit, disable, or delete custom reflex rules per bot (persisted in `data/state/reflexes_<bot>.json`).
Lower `priority` (0-100) wins: `0-19` survival, `20-49` combat, `50-79` maintenance, `80-100` low.
Higher-priority urgent rules can preempt lower-priority reflexes and running actions.

```powershell
# Add a declarative rule (zero-overhead Go check every 100 ms):
.\lodestar.exe do reflex_add id=nether_ghast priority=8 urgent=true cooldown_ms=1500 when=@when.json action=auto_shield
# Or with JS condition/action (15 ms when_js guard, 5 s action_js guard):
.\lodestar.exe do reflex_add id=low_torch priority=65 when_js="st.is_night && (st.items.torch||0)>0" action_js=@place_torch.js
.\lodestar.exe do reflex_edit id=nether_ghast enabled=false
.\lodestar.exe do reflex_del id=nether_ghast           # locked=true rules require force=true
```

## 10. Packet-level API (advanced)

The actions of section 5 are enough for normal play. Use this only for what has no action.

- `get packets since=N types=Text,AddActor dir=in limit=50`: a ring buffer of the last 3000 packets;
  continue with `seq`. Very frequent packets (chunks, movement) are not logged until you ask for them by
  name once with `types=`. Item stack requests show each action with its kind (`"action": "Place"`).
- `get packet-types`: the client packets you may send.
- `do packet type=Interact fields={"ActionType":6}`: the gophertunnel struct's field names as JSON. Your
  own `EntityRuntimeID` is filled in. Interface fields (inventory transactions, item stack requests) cannot
  be built from JSON: use the actions for those.
- Movement, commands, permissions, game mode, teleport, respawn and chat packets are blocked (no cheats).
  Do not try to get around a block.

## 11. When something fails

- Error messages almost always say **what to do next** (`walk closer first`, `break it first`,
  `open one with use_block`, ...). Do that.
- When the same action fails 3 times for the same reason, change the approach (another block, another
  way, another goal). No endless retries.
- Several `correction` events in a row mean the server rejects the bot's movement. `stop` and look at the
  state again.
- After `died` the bot respawns by itself within 1-2 s. Its items lie where it died and vanish after
  5 minutes.
- After a disconnect the API answers 404/503 until the bot has rejoined by itself. Wait a little, then
  `get state`.

## 12. Efficiency

- `get surface`/`get find` first; `get region` only for small boxes (the answers are big).
- Long-poll events with `wait` instead of calling again and again.
- One `goto` for a long way, not dozens of `move`s.
- A loop of more than a few actions belongs in a script (section 8).
- Every action you take is logged in `logs/agent/actions_<date>.jsonl` (a person reviews it).

## 13. Coding-Agent Survival Architecture (Digest, Obtain, Memory, Skills & Goals)

Designed for external coding agents (Claude Code, Gemini CLI, etc.) to minimize CLI round-trips and token usage:

### 13.1 Token-budgeted `digest` (Start every turn here)
```powershell
.\lodestar.exe get digest
```
Returns one compact JSON with `pos`, `dim`, `hp`, `food`, `air`, `night`, `held`, `action`, top 12 inventory items, nearby hostile threats, closest 3 POIs, remembered container count, active goal, `replan_warning` (if stalled), and last 6 important events.

### 13.2 Deterministic `obtain` waterfall (Zero-LLM)
```powershell
.\lodestar.exe do obtain item=stone_pickaxe count=1
```
Automatically tries: **inventory → ground drops → remembered chests → craft (with automatic planks/sticks prep & nearby crafting table) → mine raw blocks**. If still short, returns `{have, need, tried, missing, hint}` so you know the exact blocker in one call.

### 13.3 Persistent World Memory (`data/state/memory.json`)
- **Containers** are auto-indexed every time any bot opens a chest/barrel or runs `deposit`/`withdraw`:
  `.\lodestar.exe get containers item=iron_ingot`
- **POIs** (base, bed, portal, mine; deaths are auto-saved as `last_death_<bot>`):
  `.\lodestar.exe do poi_set name=base tag=base note="main shelter"` (uses current feet if `x/y/z` omitted)
  `.\lodestar.exe get pois tag=base`
- **Protected Zones** prevent accidental griefing in `break`/`place`/`fill` (override with `ignore_zones=true`):
  `.\lodestar.exe do zone_add name=spawn_house x1=0 y1=60 z1=0 x2=20 y2=80 z2=20`

### 13.4 Verified Skill Library (`data/state/skills_meta.json`)
Save reusable JS scripts with objective Go-side post-checks (`expect_item_gain`, `expect_min_moved`). Each run records `verified`, `inv_delta`, and `success_rate`; skills with `<35%` success after 3+ runs are auto-flagged `degraded`.
```powershell
.\lodestar.exe do skill_save name=chop_oak code=@chop_oak.js tags=wood,early expect_item_gain=@gain.json
.\lodestar.exe get skills healthy_only=true tag=wood
```

### 13.5 Shared Goal Queue, `ReplanGovernor` & Multi-Bot Blackboard (`data/state/goals.json`)
- Manage shared goals across 1-4 bots without blocking movement:
  `.\lodestar.exe do goal_add title="Mine 16 iron ore" priority=10 claim=true`
  `.\lodestar.exe do goal_done` / `.\lodestar.exe do goal_fail error="no cave"` / `.\lodestar.exe get goals`
- **ReplanGovernor**: 3 consecutive failures on the same action (or 3 failures on a goal) emit `replan_warning` in the response and in `get digest`, signaling you to switch strategy immediately.
- **Blackboard**: `.\lodestar.exe get blackboard` shows all bots' positions, actions, plans, claimed goals, and stall warnings in one call.
