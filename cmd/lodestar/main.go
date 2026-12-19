// lodestar runs the AI survival server: BDS, the gateway that lets friends in, and the local API a
// coding agent plays through.
//
//	lodestar serve [-xbox] [-bots Gemini] ...   start BDS, the gateway and the agent API (start.bat)
//	lodestar login [-force]                        sign the alt Xbox account in (device code), once
//	lodestar friends                               list the alt account's friends
//	lodestar check                                 show how Xbox lists the published world
//	lodestar myip                                  the public address friends connect to
//	lodestar get <what> [k=v ...]                  read from the API, e.g. get state / get find block=log
//	lodestar do <action> [k=v ...]                 act through the API, e.g. do goto x=10 y=64 z=-3
//	lodestar call <METHOD> <path> [k=v ...]        any API call
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/lactyy2/pia"
	"github.com/pion/stun/v3"

	"github.com/SuperProgrammingMaster/lodestar/internal/api"
	"github.com/SuperProgrammingMaster/lodestar/internal/bdsproc"
	"github.com/SuperProgrammingMaster/lodestar/internal/gateway"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // SIGTERM: the window is being closed
	defer stop()
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, os.Args[2:])
	case "login":
		err = login(ctx, os.Args[2:])
	case "friends":
		err = friends(ctx, os.Args[2:])
	case "check":
		err = check(ctx, os.Args[2:])
	case "myip":
		err = myip(os.Args[2:])
	case "stop":
		err = stopServer()
	case "get", "do", "call", "join", "spawn", "leave", "bots":
		err = cli(os.Args[1], os.Args[2:])
	case "help", "-h", "--help":
		usage()
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  lodestar serve [flags]              BDS + gateway + agent API (see -h)
  lodestar stop                       stop a running serve cleanly (BDS saves the world)
  lodestar login [-force]             sign the alt Xbox account in, once
  lodestar friends | check | myip     Xbox / network checks
  lodestar join <name> [reconnect=f]  spawn/connect an AI bot with that name (e.g. join Claude)
  lodestar leave <name>               disconnect and remove a bot
  lodestar bots                       list connected bots
  lodestar get <what> [k=v ...]       e.g. get digest, get state, get find block=oak_log
  lodestar do <action> [k=v ...]      e.g. do obtain item=stone_pickaxe, do goto x=10 y=64 z=-3
  lodestar call <METHOD> <path> [k=v] any API call, e.g. call POST /bots name=Gemini
The bot for get/do is -b <name>, $LODESTAR_BOT, or the only connected bot.`)
	os.Exit(2)
}

func login(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	cache := fs.String("cache", gateway.DefaultTokenCache, "token cache file")
	force := fs.Bool("force", false, "ignore the cached login")
	_ = fs.Parse(args)
	acc, err := gateway.Login(ctx, *cache, *force, func(uri, code string) {
		fmt.Printf("\nLog in as the server's ALT Xbox account (not your main account):\n  1. open  %s\n  2. enter %s\n\nWaiting...\n", uri, code)
	})
	if err != nil {
		return err
	}
	defer acc.Close()
	u := acc.Client.UserInfo()
	fmt.Printf("Logged in as %s (xuid %s). Token saved to %s (secret: do not share it)\n", u.GamerTag, u.XUID, *cache)
	return nil
}

func friends(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("friends", flag.ExitOnError)
	cache := fs.String("cache", gateway.DefaultTokenCache, "token cache file")
	_ = fs.Parse(args)
	acc, err := gateway.Login(ctx, *cache, false, func(string, string) {})
	if err != nil {
		return err
	}
	defer acc.Close()
	list, err := gateway.Friends(ctx, acc)
	if err != nil {
		return err
	}
	fmt.Printf("%s has %d friends (only they, and with -setting 3 their friends, see the world)\n", acc.Client.UserInfo().GamerTag, len(list))
	for _, f := range list {
		fmt.Println(" -", f)
	}
	return nil
}

func check(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	cache := fs.String("cache", gateway.DefaultTokenCache, "token cache file")
	_ = fs.Parse(args)
	acc, err := gateway.Login(ctx, *cache, false, func(string, string) {})
	if err != nil {
		return err
	}
	defer acc.Close()
	hs, err := gateway.Activities(ctx, acc)
	if err != nil {
		return err
	}
	fmt.Printf("%d activity handle(s) for %s (1 = the world is published; run while serve -xbox runs)\n", len(hs), acc.Client.UserInfo().GamerTag)
	for _, h := range hs {
		fmt.Printf("- id=%s title=%s owner=%s\n  custom=%s\n", h.ID, h.TitleID, h.OwnerXUID, h.CustomProperties)
	}
	return nil
}

func myip(args []string) error {
	fs := flag.NewFlagSet("myip", flag.ExitOnError)
	server := fs.String("stun", "stun.l.google.com:19302", "STUN server")
	_ = fs.Parse(args)
	c, err := stun.Dial("udp", *server)
	if err != nil {
		return err
	}
	defer c.Close()
	var out error = errors.New("no answer from the STUN server")
	if err := c.Do(stun.MustBuild(stun.TransactionID, stun.BindingRequest), func(res stun.Event) {
		if res.Error != nil {
			out = res.Error
			return
		}
		var addr stun.XORMappedAddress
		if err := addr.GetFrom(res.Message); err != nil {
			out = err
			return
		}
		fmt.Println("public address seen by players:", addr.IP)
		out = nil
	}); err != nil {
		return err
	}
	return out
}

func buildSummary() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	parts := []string{bi.GoVersion}
	for _, d := range bi.Deps {
		switch d.Path {
		case "github.com/sandertv/gophertunnel", "github.com/df-mc/go-nethernet", "github.com/pion/webrtc/v4":
			parts = append(parts, filepath.Base(d.Path)+"="+d.Version)
		}
	}
	return strings.Join(parts, " ")
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfg := gateway.Config{}
	fs.StringVar(&cfg.TokenCache, "cache", gateway.DefaultTokenCache, "Xbox token cache file (from `lodestar login`)")
	fs.StringVar(&cfg.BDSAddr, "bds", "127.0.0.1:19144", "BDS address (its server-port)")
	runBDS := fs.String("run-bds", "bds", "folder of the BDS to start and stop with the gateway (empty = BDS is started separately)")
	xbox := fs.Bool("xbox", false, "publish the world to the alt account's Xbox friends (needs `lodestar login` first)")
	fs.StringVar(&cfg.LANAddr, "lan", ":19172", "LAN-only (private IP) join address (empty = off); friends on the same Wi-Fi add this PC's LAN IP with this port")
	fs.StringVar(&cfg.PublicAddr, "public", "", "also accept players by address here, e.g. :19173 (needs a router port forward; Xbox login still checked)")
	fs.StringVar(&cfg.WorldName, "name", gateway.DefaultWorldName, "world name shown in the friends list")
	fs.IntVar(&cfg.MaxPlayers, "max", 20, "player limit enforced by the gateway (BDS max-players must be >= this)")
	fs.IntVar(&cfg.DisplayMax, "show-max", 10, "maximum shown in the friends list")
	fs.IntVar(&cfg.BasePlayers, "base", 1, "player count shown for an empty world")
	setting := fs.Int("setting", int(pia.BroadcastSettingFriendsOfFriends), "who may join from the friends tab: 1 invite only, 2 friends, 3 friends of friends")
	iceUDPPort := fs.Uint("ice-udp-port", 19210, "one UDP port for every friends-tab WebRTC connection (0 = random per player)")
	apiAddr := fs.String("api", "127.0.0.1:19280", "agent API address (loopback only)")
	bots := fs.String("bots", "", "comma-separated bot names to connect at start, e.g. Gemini")
	spectate := fs.Bool("spectate", true, "players who join become spectators (they watch the AI play); bots stay in survival")
	autoCam := fs.Bool("auto-cam", true, "smoothly follow the active AI bot with a cinematic spectator camera (toggle in chat with !cam)")
	chatLang := fs.String("lang", "en", "language players chat in (en, ko, ...): the AI is told to use it, and plan lines get a prefix in it")
	canPlay := fs.String("can-play", "", "comma-separated player names exempt from -spectate (they keep survival)")
	capture := fs.Bool("capture-item-requests", false, "log real players' inventory requests (workstation screens) to <log-dir>/gateway/item_requests.jsonl, to learn request forms")
	debugLog := fs.Bool("debug", false, "verbose logging")
	logDir := fs.String("log-dir", "logs", "log folder (gateway/, bds/, agent/ inside)")
	_ = fs.Parse(args)
	cfg.ICEUDPPort = uint16(*iceUDPPort)
	if *capture {
		_ = os.MkdirAll(filepath.Join(*logDir, "gateway"), 0o755)
		cfg.CaptureItemRequests = filepath.Join(*logDir, "gateway", "item_requests.jsonl")
	}
	cfg.Setting = pia.BroadcastSetting(*setting)
	if !cfg.Setting.Valid() {
		return fmt.Errorf("invalid -setting %d", *setting)
	}
	level := slog.LevelInfo
	if *debugLog {
		level = slog.LevelDebug
	}
	logFile, err := gateway.OpenLogFile(filepath.Join(*logDir, "gateway"), time.Now(), 60)
	if err == nil {
		defer logFile.Close()
		cfg.Log = slog.New(gateway.NewLogHandler(os.Stdout, logFile, level))
	} else {
		cfg.Log = slog.New(gateway.NewLogHandler(os.Stdout, nil, level))
		cfg.Log.Warn("no log file, console only", "error", err)
	}
	log := cfg.Log
	log.Info("lodestar starting", "build", buildSummary())

	if *xbox && !gateway.HasToken(cfg.TokenCache) {
		return fmt.Errorf("-xbox needs a login first: run `lodestar login` (as the alt account)")
	}

	// 1. BDS
	var srv *bdsproc.Server
	if *runBDS != "" {
		bdsLog := filepath.Join(*logDir, "bds", "bds_"+time.Now().Format("20060102_150405")+".log")
		srv, err = bdsproc.Start(*runBDS, bdsLog, os.Stdout, log)
		if err != nil {
			return err
		}
		defer func() {
			log.Info("stopping BDS (saving the world)")
			srv.Stop()
			log.Info("BDS stopped")
		}()
		if err := srv.WaitReady(ctx, 3*time.Minute); err != nil {
			return err
		}
		log.Info("BDS is up", "addr", cfg.BDSAddr, "log", bdsLog)
		// Apply showcase world defaults: Easy difficulty, no command/TP chat spam, and no locator/waypoint bar.
		for _, cmd := range []string{
			"difficulty easy",
			"gamerule sendcommandfeedback false",
			"gamerule commandblockoutput false",
			"gamerule locatorbar false",
			"gamerule playerwaypoints off",
		} {
			_ = srv.Command(cmd)
		}
		go srv.PassConsole(ctx, os.Stdin)
		go func() {
			<-srv.Done()
			if ctx.Err() == nil {
				log.Error("BDS exited by itself; the gateway keeps running but nobody can play until BDS is back (restart start.bat)")
			}
		}()
	}

	// 2. agent API (+ bots)
	ctx, shutdown := context.WithCancel(ctx)
	defer shutdown()
	token, err := writeAdminToken()
	if err != nil {
		log.Warn("no admin token: `lodestar stop` will not work", "error", err)
	}
	a := api.New(api.Config{Addr: *apiAddr, BDSTarget: "http://" + cfg.BDSAddr, AuditDir: filepath.Join(*logDir, "agent"), Log: log,
		Shutdown: shutdown, AdminToken: token, ChatLanguage: *chatLang})
	exempt := exemptNames(*canPlay)
	var cam *spectateCamera
	if *spectate {
		if srv == nil {
			log.Warn("-spectate needs the BDS started by lodestar (-run-bds); players keep their game mode")
		} else {
			if *autoCam {
				cam = newSpectateCamera(srv, a, exempt, log)
				go cam.Run(ctx)
			}
			watchSpectators(srv, a, exempt, cam, log)
		}
	}
	if srv != nil {
		cfg.OnChatCommand = chatCommands(srv, a, exempt, *spectate, cam, log)
	}
	apiErr := make(chan error, 1)
	go func() { apiErr <- a.Serve(ctx) }()
	for _, name := range strings.Split(*bots, ",") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		go func(name string) {
			if err := a.Connect(ctx, name, true); err != nil {
				log.Error("bot could not join", "bot", name, "error", err)
			}
		}(name)
	}

	// 3. gateway: friends tab (Xbox) or LAN only
	gwDone := make(chan error, 1)
	go func() {
		if !*xbox {
			log.Info("Xbox broadcast off (-xbox to publish to friends); LAN join only", "lan", cfg.LANAddr)
			gwDone <- gateway.ServeLocal(ctx, cfg)
			return
		}
		for backoff := 5 * time.Second; ; {
			acc, err := gateway.Login(ctx, cfg.TokenCache, false, func(string, string) {})
			if err == nil {
				started := time.Now()
				err = gateway.Serve(ctx, acc, cfg)
				_ = acc.Close()
				if time.Since(started) > 5*time.Minute {
					backoff = 5 * time.Second
				}
			}
			if ctx.Err() != nil {
				gwDone <- nil
				return
			}
			log.Error("gateway stopped, restarting", "error", err, "in", backoff)
			select {
			case <-ctx.Done():
				gwDone <- nil
				return
			case <-time.After(backoff):
			}
			if backoff < 2*time.Minute {
				backoff *= 2
			}
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-apiErr:
		if err != nil {
			return fmt.Errorf("agent API: %w (is another lodestar running?)", err)
		}
	case err := <-gwDone:
		if err != nil {
			return fmt.Errorf("gateway: %w", err)
		}
	}
	return nil
}

// apiBase is where the CLI finds the API.
func apiBase() string {
	if v := os.Getenv("LODESTAR_API"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:19280"
}

var _ = io.EOF
var _ = http.MethodGet

// adminTokenFile holds the secret of POST /admin/shutdown, rewritten at every start.
const adminTokenFile = "data/admin.token"

func writeAdminToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(adminTokenFile), 0o700); err != nil {
		return "", err
	}
	return tok, os.WriteFile(adminTokenFile, []byte(tok), 0o600)
}

// stopServer asks a running `lodestar serve` to shut down cleanly (BDS saves the world first).
func stopServer() error {
	tok, err := os.ReadFile(adminTokenFile)
	if err != nil {
		return fmt.Errorf("no %s: is the server running from this folder? (%w)", adminTokenFile, err)
	}
	req, _ := http.NewRequest(http.MethodPost, apiBase()+"/admin/shutdown", nil)
	req.Header.Set("X-Agentcraft-Admin", strings.TrimSpace(string(tok)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("the server is not answering: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Println(strings.TrimSpace(string(body)))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("refused (%s)", resp.Status)
	}
	return nil
}

// spawnLine matches BDS's "Player Spawned: <name> xuid: ..." console line.
var spawnLine = regexp.MustCompile(`Player Spawned: (.+?) xuid:`)

// watchSpectators turns every player who spawns into a spectator through the BDS console (the server's own
// authority, no cheats needed by anyone), except the API's bots, the gateway's pack check and the -can-play
// names. Players watch the AI and cannot change the world. The command names only the players it skips: the
// console reads bytes, not UTF-8, so a gamertag in Hangul could not be named, but it is caught by
// "everyone who is not a spectator yet".
func watchSpectators(srv *bdsproc.Server, a *api.Server, exempt map[string]string, cam *spectateCamera, log *slog.Logger) {
	for _, n := range exempt {
		if !isASCII(n) {
			log.Warn("-can-play: a name with non-ASCII letters cannot be typed into the BDS console, so this player becomes a spectator too", "player", n)
		}
	}
	srv.OnLine(func(line string) {
		m := spawnLine.FindStringSubmatch(line)
		if m == nil {
			return
		}
		name := strings.TrimSpace(m[1])
		if _, ok := exempt[strings.ToLower(name)]; ok || a.IsBot(name) {
			return
		}
		go func() {
			time.Sleep(300 * time.Millisecond)
			sel := "@a[m=!spectator"
			skip := append(a.BotNames(), mapValues(exempt)...)
			for _, n := range skip {
				if isASCII(n) {
					sel += fmt.Sprintf(",name=!\"%s\"", n)
				}
			}
			sel += "]"
			if err := srv.Command("gamemode spectator " + sel); err != nil {
				log.Warn("could not make the player a spectator", "player", name, "error", err)
				return
			}
			// Give spectators Night Vision (9999s, amplifier 255, hide particles) for clear cave viewing.
			_ = srv.Command("effect @a[m=spectator] night_vision 9999 255 true")
			if cam != nil {
				cam.Add(name)
			}
			log.Info("player joined as a spectator", "player", name)
		}()
	})
}

// exemptNames maps the lower-case -can-play names, plus the gateway's resource-pack check login, to their spelling.
func exemptNames(canPlay string) map[string]string {
	exempt := map[string]string{"gatewaypackcheck": "GatewayPackCheck"}
	for _, n := range strings.Split(canPlay, ",") {
		if n = strings.TrimSpace(n); n != "" {
			exempt[strings.ToLower(n)] = n
		}
	}
	return exempt
}

// chatCommands handles players' "!" chat lines: "!ai" (or "!ai <bot>") teleports a spectator to the AI bot,
// into the bot's dimension too. The line is kept out of the public chat.
func chatCommands(srv *bdsproc.Server, a *api.Server, exempt map[string]string, spectate bool, cam *spectateCamera, log *slog.Logger) func(p gateway.ChatPlayer, msg string) bool {
	var mu sync.Mutex
	last := map[string]time.Time{}
	return func(p gateway.ChatPlayer, msg string) bool {
		fields := strings.Fields(msg)
		if len(fields) == 0 {
			return false
		}
		isAI := strings.EqualFold(fields[0], "!ai")
		isCam := strings.EqualFold(fields[0], "!cam")
		if !isAI && !isCam {
			return false // not ours: let it through to the chat
		}
		go func() {
			who, ok := playerSelector(p)
			if !ok {
				log.Warn("chat command: the player cannot be found yet (no movement packet)", "player", p.Name)
				return
			}
			tell := func(text string) {
				raw, _ := json.Marshal(map[string]any{"rawtext": []map[string]string{{"text": text}}})
				_ = srv.Command(fmt.Sprintf("execute in %s as %s run tellraw @s %s", dimensionName(p.Dim), who, asciiJSON(raw)))
			}
			if _, ok := exempt[strings.ToLower(p.Name)]; spectate && ok {
				tell(say(p.Lang, "spectators_only"))
				return
			}
			if isCam {
				if cam == nil {
					tell(say(p.Lang, "cam_off"))
					return
				}
				var on bool
				if len(fields) > 1 && strings.EqualFold(fields[1], "off") {
					on = cam.SetEnabled(p.Name, false)
				} else if len(fields) > 1 && strings.EqualFold(fields[1], "on") {
					on = cam.SetEnabled(p.Name, true)
				} else {
					on = cam.Toggle(p.Name)
				}
				if on {
					tell(say(p.Lang, "cam_on"))
				} else {
					tell(say(p.Lang, "cam_off"))
				}
				return
			}
			mu.Lock()
			if time.Since(last[p.Name]) < 2*time.Second {
				mu.Unlock()
				return
			}
			last[p.Name] = time.Now()
			mu.Unlock()
			bots := a.ConnectedBots()
			target := ""
			if len(fields) > 1 {
				for _, b := range bots {
					if strings.EqualFold(b, fields[1]) {
						target = b
					}
				}
				if target == "" {
					tell(say(p.Lang, "no_such_bot", fields[1], strings.Join(bots, ", ")))
					return
				}
			} else if len(bots) > 0 {
				target = bots[0]
			}
			if target == "" {
				tell(say(p.Lang, "no_bot"))
				return
			}
			// "execute in" finds the player in their own dimension, "at" the bot moves the context into the
			// bot's dimension and position, and "tp @s" carries the player across.
			// The message goes first: the selector may find the player by position, which the teleport changes.
			tell(say(p.Lang, "teleporting", target))
			cmd := fmt.Sprintf("execute in %s as %s at @a[name=\"%s\"] run tp @s ~ ~ ~", dimensionName(p.Dim), who, target)
			if err := srv.Command(cmd); err != nil {
				log.Warn("!ai teleport failed", "player", p.Name, "error", err)
				return
			}
			if cam != nil {
				cam.FocusBot(p.Name, target)
			}
			log.Info("!ai: teleported a player to the bot", "player", p.Name, "bot", target, "found_by", who)
		}()
		return true
	}
}

// playerSelector is a console selector for the player: by name when the console can spell it, otherwise the
// spectator standing where the gateway last saw the player.
func playerSelector(p gateway.ChatPlayer) (string, bool) {
	if isASCII(p.Name) && p.Name != "" {
		return fmt.Sprintf("@a[name=\"%s\"]", p.Name), true
	}
	if !p.HasPos {
		return "", false
	}
	return fmt.Sprintf("@a[m=spectator,x=%.2f,y=%.2f,z=%.2f,r=3,c=1]", p.Pos[0], p.Pos[1], p.Pos[2]), true
}

func dimensionName(d int32) string {
	switch d {
	case 1:
		return "nether"
	case 2:
		return "the_end"
	}
	return "overworld"
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// asciiJSON escapes every non-ASCII character of a JSON text as \uXXXX. BDS reads its console input byte by
// byte (not as UTF-8), so Korean or "§" written raw arrive garbled; JSON escapes survive.
func asciiJSON(b []byte) string {
	var sb strings.Builder
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			sb.WriteRune(r)
		case r > 0xFFFF:
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&sb, "\\u%04x\\u%04x", r1, r2)
		default:
			fmt.Fprintf(&sb, "\\u%04x", r)
		}
	}
	return sb.String()
}

// messages are what the gateway tells a player, by the language of their game (ChatPlayer.Lang); English
// unless a translation exists.
var messages = map[string]map[string]string{
	"en": {
		"spectators_only": "§c!ai is for spectators only.",
		"no_such_bot":     "§cThere is no AI bot named %s right now. Online: %s",
		"no_bot":          "§cNo AI bot is online right now.",
		"teleporting":     "§aTeleporting you to %s.",
		"cam_on":          "§aAuto follow-camera ON. Type !cam off for free flight.",
		"cam_off":         "§eAuto follow-camera OFF. Type !cam on to re-attach.",
	},
	"ko": {
		"spectators_only": "§c!ai \ub294 \uad00\uc804\uc790\ub9cc \uc4f8 \uc218 \uc788\uc5b4\uc694.",
		"no_such_bot":     "§c%s \ub77c\ub294 AI \ubd07\uc740 \uc9c0\uae08 \uc5c6\uc5b4\uc694. \uc811\uc18d \uc911: %s",
		"no_bot":          "§cAI \ubd07\uc774 \uc9c0\uae08 \uc811\uc18d\ud574 \uc788\uc9c0 \uc54a\uc544\uc694.",
		"teleporting":     "§a%s \uc704\uce58\ub85c \uc774\ub3d9\ud569\ub2c8\ub2e4.",
		"cam_on":          "§a\uc790\ub3d9 \ucd94\uc801 \uce74\uba54\ub77c ON (!cam off \ub85c \ud574\uc81c)",
		"cam_off":         "§e\uc790\ub3d9 \ucd94\uc801 \uce74\uba54\ub77c OFF (!cam on \uc73c\ub85c \ub2e4\uc2dc \ucf1c\uae30)",
	},
}

// say picks the message in the player's language ("ko_KR" -> "ko").
func say(lang, key string, args ...any) string {
	l := strings.ToLower(lang)
	if i := strings.IndexAny(l, "_-"); i > 0 {
		l = l[:i]
	}
	m, ok := messages[l][key]
	if !ok {
		m = messages["en"][key]
	}
	if len(args) > 0 {
		return fmt.Sprintf(m, args...)
	}
	return m
}
