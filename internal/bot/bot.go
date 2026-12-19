// Package bot is a headless Bedrock client that plays survival on a real BDS, driven by a program
// (the HTTP API in internal/api) instead of a person.
//
// It behaves like an unmodified client: one PlayerAuthInput every 50 ms with movement predicted by the
// shared physics package against the terrain the server sent, server-authoritative block breaking
// (start / continue / predict-destroy block actions timed with the real break duration), block
// placing and entity attacks through inventory transactions with reach limits, and inventory changes
// (moving, dropping, crafting) through item stack requests that the server approves or rejects.
//
// Taken from minecraftai's internal/bot (itself from TheCuteCat's testbot) and extended for survival.
// The server must run with online-mode=false (the bot has no Xbox account).
package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/SuperProgrammingMaster/lodestar/internal/bdsnet"
	"log/slog"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"

	"github.com/SuperProgrammingMaster/lodestar/internal/physics"
	"github.com/SuperProgrammingMaster/lodestar/internal/terrain"
)

// Event kinds recorded in the log.
const (
	KindChat       = "chat"       // any packet.Text; Text is the plain text, Source the sender, Extra the raw message
	KindTitle      = "title"      // title text
	KindSubtitle   = "subtitle"   //
	KindActionBar  = "actionbar"  //
	KindForm       = "form"       // Extra holds the form JSON, N the form id
	KindGameType   = "gametype"   // N = packet.GameType*
	KindEffectAdd  = "effect+"    // N = packet.Effect*
	KindEffectDel  = "effect-"    //
	KindHealth     = "health"     // N = health * 100
	KindHunger     = "hunger"     // N = food level (0-20)
	KindTeleport   = "teleport"   // position set by the server
	KindCorrection = "correction" // the server corrected our predicted position
	KindDisconnect = "disconnect"
	KindHurt       = "hurt"      // an entity took damage; N = its runtime ID (the bot's own for itself), Text = its name
	KindDeath      = "death"     // an entity died; N = its runtime ID
	KindDied       = "died"      // the bot itself died; Text = the death message
	KindRespawn    = "respawn"   // the bot respawned at Pos
	KindDimension  = "dimension" // the bot changed dimension; N = 0 overworld, 1 nether, 2 end
	KindContainer  = "container" // a container opened (Text "open <type> at x y z") or closed (Text "close")
	KindPickup     = "pickup"    // the bot picked up an item; Text = item name, N = count
	KindSound      = "sound"     // Text = sound id of a PlaySound packet
	KindPacket     = "packet"    // diagnostics
	KindReflex     = "reflex"    // a reflex fired (Text says which and why)
	KindScript     = "script"    // a script started, logged with notify, or ended
	KindBlock      = "block"     // a watched block changed: Text "old -> new", Pos the block
	KindWeather    = "weather"   // Text rain/thunder/clear
	KindRide       = "ride"      // the bot got into (Text "driving boat") or out of a vehicle
)

// Event is one thing the server told the bot.
type Event struct {
	Seq    int64      `json:"seq"`
	At     time.Time  `json:"at"`
	Kind   string     `json:"kind"`
	Text   string     `json:"text,omitempty"`
	Source string     `json:"source,omitempty"`
	Extra  string     `json:"extra,omitempty"`
	N      int64      `json:"n,omitempty"`
	Pos    mgl32.Vec3 `json:"pos,omitzero"`
}

func (e Event) String() string { return fmt.Sprintf("%s %q n=%d", e.Kind, e.Text, e.N) }

// maxEvents is how many events the log keeps; older ones are dropped.
const maxEvents = 4000

// Config selects the identity and target of a bot.
type Config struct {
	Name string
	// Target is the BDS address: "http://127.0.0.1:19144" for a NetherNet BDS (1.26.70 and newer) or
	// "127.0.0.1:19132" for an old RakNet one.
	Target string
	// Identity and SelfSignedID are the ids BDS recognises a returning player by. Give the same ones every
	// time (the API derives them from the name) or the bot comes back as a new player with an empty inventory.
	Identity     string
	SelfSignedID string
	DeviceID     string
	// ViewDistance is the chunk radius the bot asks for (default 8).
	ViewDistance int
	Log          *slog.Logger
}

// GroundItem is an item lying in the world, as the server announced it.
type GroundItem struct {
	RuntimeID uint64     `json:"id"`
	Name      string     `json:"name"`
	Count     int        `json:"count"`
	Pos       mgl32.Vec3 `json:"pos"`
}

type effectState struct {
	Amplifier int32
	Until     time.Time
}

// Bot is a connected headless client.
type Bot struct {
	Name string
	log  *slog.Logger

	radius      int
	dimChanging bool
	dimLoading  protocol.Optional[uint32]
	dimVariant  int

	conn      *minecraft.Conn
	runtimeID uint64
	uniqueID  int64
	items     *itemTable

	ents    *entities        // other players and mobs (entities.go)
	obs     obsState         // biomes, block entities, weather, block watch (observe.go)
	terrain *terrain.Terrain // blocks around the bot (chunks.go)
	pkts    *packetLog       // recent packets for the packet-level API (packets.go)

	mu          sync.Mutex
	ground      map[uint64]GroundItem
	events      []Event
	evSeq       int64
	eye         mgl32.Vec3
	ack         bool
	tick        uint64
	inv         invState // inventory.go
	recipes     []Recipe // recipes.go, from CraftingData
	gameType    int32
	abilities   uint32
	effects     map[int32]effectState
	health      float32
	airSupply   int16
	onFire      bool
	closeReason string // why the connection ended
	respawning  bool
	// pressedRespawn: the bot sent ClientReadyToSpawn after a death and waits for ReadyToSpawn
	pressedRespawn bool
	maxHealth      float32
	food           float32
	saturation     float32
	xpLevel        float32
	enchantOpts    []EnchantOption // stackreq.go, from PlayerEnchantOptions
	enchantAt      time.Time
	trade          *tradeState // stackreq.go, from UpdateTrade
	xpProgress     float32
	dim            int32
	timeOfDay      int32     // at timeAt; dayTimeLocked advances it
	timeAt         time.Time //
	dayCycle       bool      // the dodaylightcycle game rule / the clock is not paused
	worldClock     uint64    // ID of the minecraft:overworld clock (SyncWorldClocks, 1.26+)
	dead           bool
	lastBar        string
	mv             mover // client-side movement (move.go)
	heldSlot       int   // selected hotbar slot
	blockq         []protocol.PlayerBlockAction
	swingNext      bool
	using          bool // holding right click (eating, drawing a bow)
	startUse       bool // send InputFlagStartUsingItem with the next input
	closed         bool
	reqs           *stackRequests // inventory.go

	stop   chan struct{}
	signal chan struct{}
}

// Connect dials the server with an offline identity, completes the spawn handshake and starts
// the packet and input loops.
func Connect(ctx context.Context, cfg Config) (*Bot, error) {
	if cfg.Target == "" {
		cfg.Target = "http://127.0.0.1:19144"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	id := uuid.New()
	if cfg.Identity != "" {
		id = uuid.MustParse(cfg.Identity)
	}
	clientData := login.ClientData{SelfSignedID: cfg.SelfSignedID, DeviceID: login.DeviceID(cfg.DeviceID)}
	applyBotSkin(&clientData, cfg.Name)
	dialer := minecraft.Dialer{
		IdentityData: login.IdentityData{
			DisplayName: cfg.Name,
			Identity:    id.String(),
			TitleID:     "896928775",
		},
		ClientData: clientData,
		ErrorLog:   cfg.Log.With("bot", cfg.Name),
	}
	var conn *minecraft.Conn
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if strings.HasPrefix(cfg.Target, "http://") || strings.HasPrefix(cfg.Target, "https://") {
			// BDS 1.26.70+: HTTP signaling on its TCP server-port, WebRTC behind it (same as internal/gateway.DialBDS)
			conn, err = dialer.DialContextNetwork(ctx, bdsnet.Network(), cfg.Target)
		} else {
			conn, err = dialer.DialContext(ctx, "raknet", cfg.Target)
		}
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
	}
	if err != nil {
		return nil, fmt.Errorf("dial %s as %s: %w", cfg.Target, cfg.Name, err)
	}
	gd := conn.GameData()
	b := &Bot{
		Name:      cfg.Name,
		log:       cfg.Log.With("bot", cfg.Name),
		conn:      conn,
		runtimeID: gd.EntityRuntimeID,
		uniqueID:  gd.EntityUniqueID,
		items:     newItemTable(gd.Items),
		eye:       gd.PlayerPosition,
		gameType:  gd.PlayerGameMode,
		dim:       gd.Dimension,
		timeOfDay: int32(gd.Time % 24000), timeAt: time.Now(), dayCycle: gameRuleBool(gd.GameRules, "dodaylightcycle", true),
		effects:   map[int32]effectState{},
		health:    20,
		airSupply: 300,
		maxHealth: 20,
		food:      20,
		pkts:      newPacketLog(3000),
		reqs:      newStackRequests(),
		stop:      make(chan struct{}),
		signal:    make(chan struct{}, 1),
	}
	b.obs.watch = WatchConfig{Radius: 8, MaxRate: 20}
	b.ents = newEntities(b.runtimeID, b.items.names)
	b.terrain = terrain.New(gd.UseBlockNetworkIDHashes)
	b.mv.teleported(gd.PlayerPosition)
	b.mv.cfg = physics.Vanilla
	radius := cfg.ViewDistance
	if radius <= 0 {
		radius = 8
	}
	if err := conn.DoSpawnContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("spawn %s: %w", cfg.Name, err)
	}
	b.radius = radius
	_ = conn.WritePacket(&packet.RequestChunkRadius{ChunkRadius: int32(radius), MaxChunkRadius: uint8(radius)})
	_ = conn.Flush()
	go b.readLoop()
	go b.inputLoop()
	go b.housekeeping()
	return b, nil
}

func (b *Bot) record(e Event) {
	e.At = time.Now()
	b.mu.Lock()
	b.evSeq++
	e.Seq = b.evSeq
	b.events = append(b.events, e)
	if len(b.events) > maxEvents {
		b.events = append([]Event(nil), b.events[len(b.events)-maxEvents/2:]...)
	}
	b.mu.Unlock()
	select {
	case b.signal <- struct{}{}:
	default:
	}
}

func (b *Bot) readLoop() {
	defer b.Close()
	for {
		pk, err := b.conn.ReadPacket()
		if err != nil {
			b.mu.Lock()
			if b.closeReason == "" {
				b.closeReason = err.Error()
			}
			b.mu.Unlock()
			b.record(Event{Kind: KindDisconnect, Text: err.Error()})
			return
		}
		b.pkts.add("in", pk)
		b.observePacket(pk)
		events, consumed := b.ents.handle(pk, time.Now())
		for _, e := range events {
			b.record(e)
		}
		if consumed {
			continue
		}
		if b.handleChunk(pk) {
			continue
		}
		if b.handleInventory(pk) {
			continue
		}
		b.handle(pk)
	}
}

func (b *Bot) handle(pk packet.Packet) {
	switch p := pk.(type) {
	case *packet.AddItemActor:
		b.mu.Lock()
		if b.ground == nil {
			b.ground = map[uint64]GroundItem{}
		}
		b.ground[p.EntityRuntimeID] = GroundItem{RuntimeID: p.EntityRuntimeID, Name: b.items.name(p.Item.Stack.NetworkID), Count: int(p.Item.Stack.Count), Pos: p.Position}
		b.mu.Unlock()
	case *packet.MoveActorAbsolute:
		b.mu.Lock()
		if g, ok := b.ground[p.EntityRuntimeID]; ok {
			g.Pos = p.Position
			b.ground[p.EntityRuntimeID] = g
		}
		b.mu.Unlock()
	case *packet.TakeItemActor:
		b.mu.Lock()
		g, ok := b.ground[p.ItemEntityRuntimeID]
		delete(b.ground, p.ItemEntityRuntimeID)
		b.mu.Unlock()
		if ok && p.TakerEntityRuntimeID == b.runtimeID {
			b.record(Event{Kind: KindPickup, Text: g.Name, N: int64(g.Count), Pos: g.Pos})
		}
	case *packet.RemoveActor:
		b.mu.Lock()
		for id := range b.ground {
			if int64(id) == p.EntityUniqueID || b.groundUnique(id, p.EntityUniqueID) {
				delete(b.ground, id)
			}
		}
		b.mu.Unlock()
	case *packet.Respawn:
		b.dbg("in Respawn", "state", p.State, "pos", p.Position)
		// After a death the server asks the client to respawn; a real client shows the death screen and
		// the player taps "Respawn". The bot respawns right away.
		if p.State == packet.RespawnStateSearchingForSpawn {
			// The death screen. A player taps Respawn once the death animation is over (BDS ignores the
			// request before that); the server then sends ReadyToSpawn, answered below. The order matters:
			// a ClientReadyToSpawn before ReadyToSpawn makes BDS drop the connection.
			go b.pressRespawn()
		}
		if p.State == packet.RespawnStateReadyToSpawn {
			b.mu.Lock()
			b.eye = p.Position
			b.mv.teleported(p.Position)
			b.mv.stopAll()
			b.ack = true
			wasDead := b.dead || b.health <= 0
			pressed := b.pressedRespawn
			b.pressedRespawn = false
			b.dead = false
			if b.health <= 0 {
				b.health = 20 // until the server's attribute update says otherwise
			}
			b.mu.Unlock()
			if !pressed {
				// the login spawn (also of a player who logged out dead): the client confirms and closes its
				// loading screen. After pressRespawn the client already said ClientReadyToSpawn and there is
				// no loading screen; sending these again then makes BDS drop the connection.
				_ = b.conn.WritePacket(&packet.Respawn{State: packet.RespawnStateClientReadyToSpawn, EntityRuntimeID: b.runtimeID})
				_ = b.conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart})
				_ = b.conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd})
				_ = b.conn.Flush()
			} else {
				// after the death screen's Respawn the client finishes with PlayerAction Respawn; without it
				// BDS 1.26.70 keeps the player dead (selectors miss it, nothing can hurt or heal it) although it
				// sent ReadyToSpawn
				_ = b.conn.WritePacket(&packet.PlayerAction{EntityRuntimeID: b.runtimeID, ActionType: protocol.PlayerActionRespawn})
				_ = b.conn.Flush()
			}
			if wasDead {
				b.record(Event{Kind: KindRespawn, Pos: p.Position})
			} else {
				b.record(Event{Kind: KindTeleport, Pos: p.Position, Text: "spawn"})
			}
		}
	case *packet.DeathInfo:
		b.mu.Lock()
		b.dead = true
		b.mv.stopAll()
		b.mu.Unlock()
		b.record(Event{Kind: KindDied, Text: strings.TrimSpace(p.Cause + " " + strings.Join(p.Messages, " "))})
	case *packet.ChangeDimension:
		b.mu.Lock()
		b.dim = p.Dimension
		b.eye = p.Position
		b.mv.teleported(p.Position)
		b.mv.stopAll()
		b.ack = true
		b.mu.Unlock()
		b.terrain.Clear()
		b.clearObs()
		b.record(Event{Kind: KindDimension, N: int64(p.Dimension), Pos: p.Position})
		v := DimChangeVariant
		b.mu.Lock()
		if b.dead || b.health <= 0 || p.Respawn {
			v = RespawnDimChangeVariant
		}
		b.dimVariant = v
		b.dbg("in ChangeDimension", "dim", p.Dimension, "respawn", p.Respawn, "id", p.LoadingScreenID, "variant", v, "dead", b.dead, "health", b.health)
		b.dimLoading = p.LoadingScreenID
		b.dimChanging = true
		b.mu.Unlock()
		if v&8 != 0 {
			_ = b.conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart, LoadingScreenID: p.LoadingScreenID})
		}
		if v&32 != 0 {
			_ = b.conn.WritePacket(&packet.RequestChunkRadius{ChunkRadius: int32(b.radius), MaxChunkRadius: uint8(b.radius)})
		}
		if v&7 != 0 {
			go func() {
				time.Sleep(1500 * time.Millisecond)
				if v&1 != 0 {
					_ = b.conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart, LoadingScreenID: p.LoadingScreenID})
				}
				if v&2 != 0 {
					_ = b.conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd, LoadingScreenID: p.LoadingScreenID})
				}
				if v&4 != 0 {
					_ = b.send(&packet.PlayerAction{EntityRuntimeID: b.runtimeID, ActionType: protocol.PlayerActionDimensionChangeDone})
				}
			}()
		}
	case *packet.PlayerAction:
		b.dbg("in PlayerAction", "type", p.ActionType)
		if p.ActionType == protocol.PlayerActionDimensionChangeDone {
			b.mu.Lock()
			changing, id, v := b.dimChanging, b.dimLoading, b.dimVariant
			b.dimChanging = false
			b.mu.Unlock()
			if changing && v&16 != 0 {
				_ = b.conn.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd, LoadingScreenID: id})
			}
			if changing && v&64 != 0 {
				_ = b.send(&packet.PlayerAction{EntityRuntimeID: b.runtimeID, ActionType: protocol.PlayerActionDimensionChangeDone})
			}
		}
	case *packet.MovePlayer:
		if p.EntityRuntimeID == b.runtimeID && (p.Mode == packet.MoveModeTeleport || p.Mode == packet.MoveModeReset) {
			b.mu.Lock()
			b.eye = p.Position
			b.mv.teleported(p.Position)
			b.ack = true
			b.mu.Unlock()
			b.record(Event{Kind: KindTeleport, Pos: p.Position})
		}
	case *packet.CorrectPlayerMovePrediction:
		if p.PredictionType == packet.PredictionTypeVehicle {
			b.mu.Lock()
			b.mv.vehicleCorrected(p)
			b.mu.Unlock()
			return
		}
		b.mu.Lock()
		b.eye = p.Position
		b.mv.corrected(p)
		b.mu.Unlock()
		b.record(Event{Kind: KindCorrection, Pos: p.Position})
	case *packet.SetActorLink:
		b.onActorLink(p.EntityLink)
	case *packet.SetActorData:
		if p.EntityRuntimeID == b.runtimeID {
			b.mu.Lock()
			if v, ok := p.EntityMetadata[protocol.EntityDataKeyFlags].(int64); ok {
				b.mv.srvGliding = v&(1<<protocol.EntityDataFlagGliding) != 0
				b.onFire = v&(1<<protocol.EntityDataFlagOnFire) != 0
			}
			if v, ok := p.EntityMetadata[protocol.EntityDataKeyAirSupply].(int16); ok {
				b.airSupply = v
			}
			b.mu.Unlock()
		}
	case *packet.SetActorMotion:
		if p.EntityRuntimeID == b.runtimeID {
			b.mu.Lock()
			b.mv.knocked(p.Velocity)
			b.mu.Unlock()
		}
	case *packet.Text:
		text := stripFormatting(PlainText(p.Message))
		if p.NeedsTranslation {
			text = strings.TrimPrefix(text, "%")
			if len(p.Parameters) > 0 {
				params := make([]string, len(p.Parameters))
				for i, s := range p.Parameters {
					params[i] = strings.TrimPrefix(stripFormatting(s), "%")
				}
				text += " (" + strings.Join(params, ", ") + ")" // e.g. "death.attack.mob (AI_Test, entity.zombie.name)"
			}
		}
		b.record(Event{Kind: KindChat, Text: text, Source: stripFormatting(p.SourceName), Extra: p.Message, N: int64(p.TextType)})
	case *packet.SetTitle:
		b.onTitle(p)
	case *packet.ModalFormRequest:
		b.record(Event{Kind: KindForm, N: int64(p.FormID), Extra: string(p.FormData)})
	case *packet.SetPlayerGameType:
		b.setGameType(p.GameType)
	case *packet.UpdatePlayerGameType:
		if p.PlayerUniqueID == b.uniqueID {
			b.setGameType(p.GameType)
		}
	case *packet.UpdateAbilities:
		if p.AbilityData.EntityUniqueID == b.uniqueID {
			b.mu.Lock()
			b.abilities = abilityValues(p.AbilityData.Layers)
			b.mu.Unlock()
			b.setGameType(modeFromAbilities(p.AbilityData.Layers))
		}
	case *packet.SetTime:
		b.mu.Lock()
		b.timeOfDay, b.timeAt = p.Time%24000, time.Now()
		b.mu.Unlock()
	case *packet.SyncWorldClocks:
		// BDS 1.26 sends the time with world clocks instead of SetTime
		b.mu.Lock()
		for _, c := range p.Clocks {
			if c.Name == "minecraft:overworld" {
				b.worldClock = c.ID
				b.timeOfDay, b.timeAt, b.dayCycle = c.Time%24000, time.Now(), !c.Paused
			}
		}
		for _, st := range p.SyncStates {
			if st.ClockID == b.worldClock || (b.worldClock == 0 && len(p.SyncStates) == 1) {
				b.timeOfDay, b.timeAt, b.dayCycle = st.Time%24000, time.Now(), !st.Paused
			}
		}
		b.mu.Unlock()
	case *packet.GameRulesChanged:
		b.mu.Lock()
		b.timeOfDay, b.timeAt = b.dayTimeLocked(), time.Now()
		b.dayCycle = gameRuleBool(p.GameRules, "dodaylightcycle", b.dayCycle)
		b.mu.Unlock()
	case *packet.MobEffect:
		if p.EntityRuntimeID != b.runtimeID {
			return
		}
		on := p.Operation != packet.MobEffectRemove
		b.mu.Lock()
		if on {
			b.effects[p.EffectType] = effectState{Amplifier: p.Amplifier, Until: time.Now().Add(time.Duration(p.Duration) * 50 * time.Millisecond)}
		} else {
			delete(b.effects, p.EffectType)
		}
		b.mu.Unlock()
		kind := KindEffectAdd
		if !on {
			kind = KindEffectDel
		}
		b.record(Event{Kind: kind, N: int64(p.EffectType), Text: effectName(p.EffectType)})
	case *packet.UpdateAttributes:
		if p.EntityRuntimeID != b.runtimeID {
			return
		}
		for _, a := range p.Attributes {
			switch a.Name {
			case "minecraft:health":
				b.mu.Lock()
				old := b.health
				b.health, b.maxHealth = a.Value, a.Max
				b.mu.Unlock()
				if old != a.Value {
					b.record(Event{Kind: KindHealth, N: int64(a.Value * 100)})
				}
			case "minecraft:player.hunger":
				b.mu.Lock()
				old := b.food
				b.food = a.Value
				b.mu.Unlock()
				if int(old) != int(a.Value) {
					b.record(Event{Kind: KindHunger, N: int64(a.Value)})
				}
			case "minecraft:player.saturation":
				b.mu.Lock()
				b.saturation = a.Value
				b.mu.Unlock()
			case "minecraft:player.level":
				b.mu.Lock()
				b.xpLevel = a.Value
				b.mu.Unlock()
			case "minecraft:player.experience":
				b.mu.Lock()
				b.xpProgress = a.Value
				b.mu.Unlock()
			}
		}
	case *packet.PlaySound:
		b.record(Event{Kind: KindSound, Text: p.SoundName, Pos: p.Position})
	case *packet.Disconnect:
		b.record(Event{Kind: KindDisconnect, Text: p.Message})
	}
}

// groundUnique is a fallback for RemoveActor of item entities: the bot keys ground items by runtime ID,
// and BDS uses the same number for both IDs of an item entity.
func (b *Bot) groundUnique(rid uint64, unique int64) bool { return int64(rid) == unique }

func (b *Bot) setGameType(gt int32) {
	b.mu.Lock()
	changed := b.gameType != gt
	b.gameType = gt
	b.mu.Unlock()
	if changed {
		b.record(Event{Kind: KindGameType, N: int64(gt), Text: gameTypeName(gt)})
	}
}

func (b *Bot) onTitle(p *packet.SetTitle) {
	switch p.ActionType {
	case packet.TitleActionSetTitle, packet.TitleActionTitleTextObject:
		b.record(Event{Kind: KindTitle, Text: PlainText(p.Text), Extra: p.Text})
	case packet.TitleActionSetSubtitle, packet.TitleActionSubtitleTextObject:
		b.record(Event{Kind: KindSubtitle, Text: PlainText(p.Text), Extra: p.Text})
	case packet.TitleActionSetActionBar, packet.TitleActionActionbarTextObject:
		b.mu.Lock()
		b.lastBar = PlainText(p.Text)
		b.mu.Unlock()
		b.record(Event{Kind: KindActionBar, Text: PlainText(p.Text), Extra: p.Text})
	}
}

// inputLoop plays the part of an unmodified client: one PlayerAuthInput per 50 ms with the movement
// the shared physics predicts for the current control (move.go) and the queued block actions.
func (b *Bot) inputLoop() {
	tk := time.NewTicker(50 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-tk.C:
		}
		b.mu.Lock()
		b.tick++
		pk := &packet.PlayerAuthInput{
			Tick:             b.tick,
			InputMode:        packet.InputModeMouse,
			PlayMode:         packet.PlayModeNormal,
			InteractionModel: packet.InteractionModelClassic,
			InputData:        protocol.NewInputFlags(packet.InputFlagCount),
		}
		if !b.dead {
			b.moveTick(pk)
		} else {
			pk.Position = b.eye
		}
		if len(b.blockq) > 0 {
			pk.BlockActions = protocol.Option(b.blockq)
			b.blockq = nil
			pk.InputData.Set(packet.InputFlagPerformBlockActions)
		}
		if b.startUse {
			pk.InputData.Set(packet.InputFlagStartUsingItem)
			b.startUse = false
		}
		if b.ack {
			pk.InputData.Set(packet.InputFlagHandledTeleport)
			b.ack = false
		}
		swing := b.swingNext
		b.swingNext = false
		b.mu.Unlock()
		_ = b.conn.WritePacket(pk)
		if swing {
			_ = b.conn.WritePacket(&packet.Animate{ActionType: packet.AnimateActionSwingArm, EntityRuntimeID: b.runtimeID})
		}
		_ = b.conn.Flush()
	}
}

// housekeeping drops terrain far from the bot and stale ground items.
func (b *Bot) housekeeping() {
	tk := time.NewTicker(10 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-tk.C:
		}
		f := b.Feet()
		fp := cube.PosFromVec3(vec64(f))
		b.terrain.Evict(int32(fp[0]>>4), int32(fp[2]>>4), 14)
		b.evictObs(int32(fp[0]>>4), int32(fp[2]>>4), 14)
		b.mu.Lock()
		for id, g := range b.ground {
			if g.Pos.Sub(f).Len() > 160 {
				delete(b.ground, id)
			}
		}
		b.mu.Unlock()
	}
}

// ---- events ----------------------------------------------------------------------------------------

// Mark returns the sequence number of the newest event; use it with Since/Wait to look only at later events.
func (b *Bot) Mark() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.evSeq
}

// Since returns all kept events with a sequence number above mark.
func (b *Bot) Since(mark int64) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := len(b.events)
	for i > 0 && b.events[i-1].Seq > mark {
		i--
	}
	return append([]Event(nil), b.events[i:]...)
}

// WaitEvents waits up to timeout until there is an event after mark and returns those events.
func (b *Bot) WaitEvents(ctx context.Context, mark int64, timeout time.Duration) []Event {
	deadline := time.After(timeout)
	for {
		if ev := b.Since(mark); len(ev) > 0 {
			return ev
		}
		select {
		case <-ctx.Done():
			return nil
		case <-b.signal:
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			return nil
		}
	}
}

// Wait blocks until an event after mark satisfies pred, or the timeout passes.
func (b *Bot) Wait(ctx context.Context, mark int64, timeout time.Duration, pred func(Event) bool) (Event, bool) {
	deadline := time.After(timeout)
	for {
		for _, e := range b.Since(mark) {
			if pred(e) {
				return e, true
			}
		}
		select {
		case <-ctx.Done():
			return Event{}, false
		case <-b.signal:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			return Event{}, false
		}
	}
}

// ---- observation -----------------------------------------------------------------------------------

// Eye is the last known eye position; Feet subtracts the player eye height (1.62).
func (b *Bot) Eye() mgl32.Vec3 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.eye
}

func (b *Bot) Feet() mgl32.Vec3 { return b.Eye().Sub(mgl32.Vec3{0, EyeHeight, 0}) }

// RuntimeID is the entity runtime ID the server gave this bot.
func (b *Bot) RuntimeID() uint64 { return b.runtimeID }

// Terrain is the bot's view of the blocks around it.
func (b *Bot) Terrain() *terrain.Terrain { return b.terrain }

// Closed reports whether the connection is gone.
func (b *Bot) Closed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// Done is closed when the connection ends.
func (b *Bot) Done() <-chan struct{} { return b.stop }

// GroundItems lists the items the server has announced and not removed again.
func (b *Bot) GroundItems() []GroundItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]GroundItem, 0, len(b.ground))
	for _, g := range b.ground {
		out = append(out, g)
	}
	return out
}

// Status is a snapshot of the bot's own state.
type Status struct {
	Name        string            `json:"name"`
	Connected   bool              `json:"connected"`
	Dead        bool              `json:"dead"`
	Pos         [3]float64        `json:"pos"`   // feet
	Block       [3]int            `json:"block"` // block the feet are in
	Yaw         float32           `json:"yaw"`
	Pitch       float32           `json:"pitch"`
	OnGround    bool              `json:"on_ground"`
	InWater     bool              `json:"in_water"`
	InLava      bool              `json:"in_lava"`
	OnFire      bool              `json:"on_fire,omitempty"`
	Air         int               `json:"air"` // 0-300 ticks (300 = full)
	Health      float32           `json:"health"`
	MaxHealth   float32           `json:"max_health"`
	Food        float32           `json:"food"`
	Saturation  float32           `json:"saturation"`
	XPLevel     int               `json:"xp_level"`
	XPProgress  float32           `json:"xp_progress"`
	GameMode    string            `json:"game_mode"`
	Dimension   string            `json:"dimension"`
	TimeOfDay   int32             `json:"time_of_day"` // 0-24000, 0 = sunrise, 6000 noon, 12000 sunset, 18000 midnight
	IsNight     bool              `json:"is_night"`
	HeldSlot    int               `json:"held_slot"`
	Held        *ItemView         `json:"held,omitempty"`
	Effects     map[string]string `json:"effects,omitempty"` // name -> "level N, Ms left"
	Busy        string            `json:"busy,omitempty"`    // what the movement controller is doing
	Corrections int               `json:"corrections"`       // server corrections of the predicted position so far
	LoadedSubs  int               `json:"loaded_subchunks"`
	Weather     string            `json:"weather"`         // clear, rain, thunder
	Biome       string            `json:"biome,omitempty"` // at the feet
	Riding      *RideInfo         `json:"riding,omitempty"`
	Gliding     bool              `json:"gliding,omitempty"`
	EventSeq    int64             `json:"event_seq"`
}

// Status returns the bot's current state.
func (b *Bot) Status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.mv.phys.Pos
	st := Status{
		Name: b.Name, Connected: !b.closed, Dead: b.dead,
		Pos:   [3]float64{round2(f[0]), round2(f[1]), round2(f[2])},
		Block: [3]int(cube.PosFromVec3(f)),
		Yaw:   b.mv.ctl.Yaw, Pitch: b.mv.ctl.Pitch,
		OnGround: b.mv.phys.OnGround, InWater: b.mv.phys.InWater, InLava: b.mv.phys.InLava,
		OnFire: b.onFire, Air: int(b.airSupply),
		Health: b.health, MaxHealth: b.maxHealth, Food: b.food, Saturation: b.saturation,
		XPLevel: int(b.xpLevel), XPProgress: b.xpProgress,
		GameMode: gameTypeName(b.gameType), Dimension: dimensionName(b.dim),
		TimeOfDay: b.dayTimeLocked(), IsNight: b.dayTimeLocked() >= 12542 && b.dayTimeLocked() <= 23459,
		HeldSlot: b.heldSlot, Busy: b.mv.busy(), Corrections: b.mv.corrections,
		LoadedSubs: b.terrain.SubChunks(), EventSeq: b.evSeq,
	}
	if v := b.view(b.inv.main[b.heldSlot]); v != nil {
		st.Held = v
	}
	st.Weather = b.Weather()
	st.Biome = b.Biome(cube.PosFromVec3(f.Add(mgl64.Vec3{0, 0.01, 0})))
	if r := b.mv.ride; r.vehicle != 0 {
		st.Riding = &RideInfo{Vehicle: r.kind, ID: r.runtime, Driver: r.driver, Pos: [3]float64{round2(r.pos[0]), round2(r.pos[1]), round2(r.pos[2])},
			Speed: round2(math.Hypot(r.vel[0], r.vel[2]) * 20), For: time.Since(r.since).Round(time.Second).String()}
	}
	st.Gliding = b.mv.gliding
	if len(b.effects) > 0 {
		st.Effects = map[string]string{}
		for id, e := range b.effects {
			st.Effects[effectName(id)] = fmt.Sprintf("level %d, %ds left", e.Amplifier+1, int(time.Until(e.Until).Seconds()))
		}
	}
	return st
}

func round2(v float64) float64 { return float64(int64(v*100+sign(v)*0.5)) / 100 }

func sign(v float64) float64 {
	if v < 0 {
		return -1
	}
	return 1
}

// ---- sending ---------------------------------------------------------------------------------------

func (b *Bot) send(pk packet.Packet) error {
	b.pkts.add("out", pk)
	if err := b.conn.WritePacket(pk); err != nil {
		return err
	}
	return b.conn.Flush()
}

// Chat sends a chat line as the bot.
func (b *Bot) Chat(msg string) error {
	return b.send(&packet.Text{TextType: packet.TextTypeChat, SourceName: b.Name, Message: msg, XUID: ""})
}

// AnswerForm answers a server form: for an action form, response is the button index as JSON ("0");
// for a modal or custom form, the JSON the client would send ("true", `["text",1]`); empty closes it.
func (b *Bot) AnswerForm(formID uint32, response string) error {
	if response == "" {
		return b.send(&packet.ModalFormResponse{FormID: formID, CancelReason: protocol.Option(uint8(packet.ModalFormCancelReasonUserClosed))})
	}
	return b.send(&packet.ModalFormResponse{FormID: formID, ResponseData: protocol.Option([]byte(response))})
}

// Close disconnects.
func (b *Bot) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	close(b.stop)
	b.mu.Unlock()
	return b.conn.Close()
}

// ---- helpers ---------------------------------------------------------------------------------------

// PlainText flattens a rawtext JSON message into "text + translate keys"; plain strings pass through.
func PlainText(msg string) string {
	var doc struct {
		Rawtext []json.RawMessage `json:"rawtext"`
		Text    string            `json:"text"`
		Trans   string            `json:"translate"`
	}
	if !strings.HasPrefix(strings.TrimSpace(msg), "{") || json.Unmarshal([]byte(msg), &doc) != nil {
		return msg
	}
	var sb strings.Builder
	sb.WriteString(doc.Text)
	sb.WriteString(doc.Trans)
	for _, part := range doc.Rawtext {
		sb.WriteString(PlainText(string(part)))
	}
	return sb.String()
}

// abilityValues merges the enabled ability bits of the base and spectator layers.
func abilityValues(layers []protocol.AbilityLayer) uint32 {
	var values uint32
	for _, l := range layers {
		if l.Type == protocol.AbilityLayerTypeBase || l.Type == protocol.AbilityLayerTypeSpectator {
			values |= l.Values & l.Abilities
		}
	}
	return values
}

// modeFromAbilities maps ability layers to a packet.GameType*.
func modeFromAbilities(layers []protocol.AbilityLayer) int32 {
	values := abilityValues(layers)
	switch {
	case values&protocol.AbilityNoClip != 0:
		return packet.GameTypeSpectator
	case values&protocol.AbilityBuild == 0 && values&protocol.AbilityMine == 0:
		return packet.GameTypeAdventure
	case values&protocol.AbilityMayFly != 0 && values&protocol.AbilityInstantBuild != 0:
		return packet.GameTypeCreative
	default:
		return packet.GameTypeSurvival
	}
}

func gameTypeName(gt int32) string {
	switch gt {
	case packet.GameTypeSurvival:
		return "survival"
	case packet.GameTypeCreative:
		return "creative"
	case packet.GameTypeAdventure:
		return "adventure"
	case packet.GameTypeSpectator:
		return "spectator"
	}
	return fmt.Sprint(gt)
}

func dimensionName(d int32) string {
	switch d {
	case 0:
		return "overworld"
	case 1:
		return "nether"
	case 2:
		return "end"
	}
	return fmt.Sprint(d)
}

var effectNames = map[int32]string{
	packet.EffectSpeed: "speed", packet.EffectSlowness: "slowness", packet.EffectHaste: "haste", packet.EffectMiningFatigue: "mining_fatigue",
	packet.EffectStrength: "strength", packet.EffectInstantHealth: "instant_health", packet.EffectInstantDamage: "instant_damage",
	packet.EffectJumpBoost: "jump_boost", packet.EffectNausea: "nausea", packet.EffectRegeneration: "regeneration", packet.EffectResistance: "resistance",
	packet.EffectFireResistance: "fire_resistance", packet.EffectWaterBreathing: "water_breathing", packet.EffectInvisibility: "invisibility",
	packet.EffectBlindness: "blindness", packet.EffectNightVision: "night_vision", packet.EffectHunger: "hunger", packet.EffectWeakness: "weakness",
	packet.EffectPoison: "poison", packet.EffectWither: "wither", packet.EffectHealthBoost: "health_boost", packet.EffectAbsorption: "absorption",
	packet.EffectSaturation: "saturation", packet.EffectLevitation: "levitation", packet.EffectFatalPoison: "fatal_poison",
	packet.EffectConduitPower: "conduit_power", packet.EffectSlowFalling: "slow_falling",
}

func effectName(id int32) string {
	if n, ok := effectNames[id]; ok {
		return n
	}
	return fmt.Sprintf("effect_%d", id)
}

// DimChangeVariant is what the bot answers a ChangeDimension with: bits 1/2/4 = loading screen start / end /
// PlayerAction DimensionChangeDone 1.5 s later; 8 = loading screen start at once; 16 = loading screen end when
// the server says the change is done; 32 = ask for the chunk radius again; 64 = DimensionChangeDone back.
// BDS 1.26.70 (tested 2026-12-19): 24 works both ways. Loading screen packets 1.5 s late (7) get the bot kicked
// at once, and without the loading screen (4) the server sends no chunks and drops the bot after 10 s.
var DimChangeVariant = 24

// RespawnDimChangeVariant is DimChangeVariant for a dimension change that comes with a respawn (dying in the
// nether or the end). BDS 1.26.70 (tested 2026-12-19): 0, the client sends nothing. Loading screen packets get
// the bot kicked (as after any death), and a DimensionChangeDone alone leaves it stuck at y=32767.
var RespawnDimChangeVariant = 0

// Respawn presses the death screen's Respawn button (the bot does this by itself after dying; this is
// for when that did not go through).
func (b *Bot) Respawn() error {
	if !b.isDead() {
		return fmt.Errorf("the bot is alive")
	}
	b.mu.Lock()
	b.pressedRespawn = true
	b.mu.Unlock()
	return b.send(&packet.Respawn{State: packet.RespawnStateClientReadyToSpawn, EntityRuntimeID: b.runtimeID})
}

func (b *Bot) isDead() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dead || b.health <= 0
}

// pressRespawn waits out the death animation, then presses Respawn: the client's Respawn packet with
// ClientReadyToSpawn, which BDS answers with ReadyToSpawn and the spawn position.
func (b *Bot) pressRespawn() {
	b.mu.Lock()
	if b.respawning {
		b.mu.Unlock()
		return
	}
	b.respawning = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.respawning = false
		b.mu.Unlock()
	}()
	time.Sleep(1500 * time.Millisecond)
	for try := 0; try < 3 && !b.Closed(); try++ {
		if !b.isDead() {
			return // alive (a login's spawn handshake, or the respawn went through)
		}
		b.mu.Lock()
		b.pressedRespawn = true
		b.mu.Unlock()
		b.dbg("out Respawn ClientReadyToSpawn (pressed)")
		_ = b.send(&packet.Respawn{State: packet.RespawnStateClientReadyToSpawn, EntityRuntimeID: b.runtimeID})
		time.Sleep(5 * time.Second)
	}
}

// CloseReason says why the connection ended ("" while connected or when closed on purpose).
func (b *Bot) CloseReason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closeReason
}

// stripFormatting removes Minecraft's § colour and style codes.
func stripFormatting(s string) string {
	if !strings.Contains(s, "§") {
		return s
	}
	var sb strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == '§' {
			i++ // skip the code character too
			continue
		}
		sb.WriteRune(rs[i])
	}
	return sb.String()
}

// dbg logs dimension change and respawn packets when LODESTAR_DEBUG_DIM is set (for finding out what BDS
// expects after an update).
func (b *Bot) dbg(msg string, args ...any) {
	if os.Getenv("LODESTAR_DEBUG_DIM") != "" {
		b.log.Warn("DBG "+msg, args...)
	}
}

// Note records an event that comes from outside the bot (scripts, reflexes) so it shows up in the event log.
func (b *Bot) Note(kind, text string) {
	b.record(Event{Kind: kind, Text: text})
}

// dayTimeLocked is the time of day now: the last time the server sent, advanced 20 ticks a second while
// the daylight cycle runs (BDS sends the time only now and then). Call with b.mu held.
func (b *Bot) dayTimeLocked() int32 {
	t := b.timeOfDay
	if b.dayCycle && !b.timeAt.IsZero() {
		t += int32(time.Since(b.timeAt).Seconds() * 20)
	}
	return t % 24000
}

func gameRuleBool(rules []protocol.GameRule, name string, def bool) bool {
	for _, r := range rules {
		if strings.EqualFold(r.Name, name) {
			if v, ok := r.Value.(bool); ok {
				return v
			}
		}
	}
	return def
}
