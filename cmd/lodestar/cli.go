package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// cli is the command-line client of the API, for agents that would rather not quote JSON in a shell:
//
//	lodestar get state                     GET  /bots/<bot>/state
//	lodestar get find block=oak_log        GET  /bots/<bot>/find?block=oak_log
//	lodestar do goto x=10 y=64 z=-3        POST /bots/<bot>/goto {"x":10,"y":64,"z":-3}
//	lodestar do plan text="getting wood"   POST /bots/<bot>/plan
//	lodestar call POST /bots name=Gemini
//
//	lodestar do script code=@mine.js args={"n":5}   code read from the file mine.js
//
// k=v values that look like numbers or true/false are sent as such; a value starting with { or [ is
// sent as JSON; k=@path sends the text of that file (when the file exists). The answer is printed as indented JSON; the exit code is 1 when ok is false.
func cli(mode string, args []string) error {
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	botName := fs.String("b", os.Getenv("LODESTAR_BOT"), "bot name (default $LODESTAR_BOT or the only connected bot)")
	timeout := fs.Duration("timeout", 6*time.Minute, "how long to wait for the answer")
	envCompact := strings.ToLower(os.Getenv("LODESTAR_COMPACT"))
	compact := fs.Bool("compact", envCompact == "1" || envCompact == "true", "print compact 1-line JSON (saves coding-agent tokens)")
	_ = fs.Parse(args)
	rest := fs.Args()
	var method, path string
	switch mode {
	case "call":
		if len(rest) < 2 {
			return fmt.Errorf("usage: lodestar call <METHOD> <path> [k=v ...]")
		}
		method, path, rest = strings.ToUpper(rest[0]), rest[1], rest[2:]
	case "bots":
		method, path = http.MethodGet, "/bots"
	case "join", "spawn":
		if len(rest) < 1 {
			return fmt.Errorf("usage: lodestar %s <bot_name> [reconnect=true|false]", mode)
		}
		method, path = http.MethodPost, "/bots"
		// Accept either positional name (`join Claude`) or `join name=Claude`
		if !strings.Contains(rest[0], "=") {
			rest = append([]string{"name=" + rest[0]}, rest[1:]...)
		}
	case "leave":
		if len(rest) < 1 {
			return fmt.Errorf("usage: lodestar leave <bot_name>")
		}
		target := strings.TrimPrefix(rest[0], "name=")
		method, path, rest = http.MethodDelete, "/bots/"+url.PathEscape(target), rest[1:]
	case "get":
		if len(rest) >= 1 && (rest[0] == "bots" || rest[0] == "packet-types" || rest[0] == "help" || rest[0] == "goals" || rest[0] == "skills" || rest[0] == "memory" || rest[0] == "blackboard") {
			method, path, rest = http.MethodGet, "/"+strings.TrimPrefix(rest[0], "help"), rest[1:]
			break
		}
		fallthrough
	default:
		if len(rest) < 1 {
			return fmt.Errorf("usage: lodestar %s <%s> [k=v ...]", mode, map[string]string{"get": "what", "do": "action"}[mode])
		}
		name := *botName
		if name == "" {
			var err error
			if name, err = onlyBot(); err != nil {
				return err
			}
		}
		method = http.MethodGet
		if mode == "do" {
			method = http.MethodPost
		}
		path = "/bots/" + url.PathEscape(name) + "/" + rest[0]
		rest = rest[1:]
	}
	kv := map[string]any{}
	for _, a := range rest {
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			return fmt.Errorf("argument %q is not k=v", a)
		}
		kv[k] = value(v)
	}
	var body io.Reader
	u := apiBase() + path
	if method == http.MethodGet {
		q := url.Values{}
		for k, v := range kv {
			q.Set(k, fmt.Sprint(v))
		}
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
	} else if len(kv) > 0 {
		b, _ := json.Marshal(kv)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: *timeout}).Do(req)
	if err != nil {
		return fmt.Errorf("the lodestar API is not reachable at %s (is start.bat running?): %w", apiBase(), err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var formatted bytes.Buffer
	if *compact {
		if json.Compact(&formatted, raw) == nil {
			raw = formatted.Bytes()
		}
	} else if json.Indent(&formatted, raw, "", "  ") == nil {
		raw = formatted.Bytes()
	}
	os.Stdout.Write(raw)
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		fmt.Println()
	}
	if resp.StatusCode >= 300 {
		os.Exit(1)
	}
	return nil
}

func value(v string) any {
	if strings.HasPrefix(v, "@") && len(v) > 1 {
		if b, err := os.ReadFile(v[1:]); err == nil {
			return string(b)
		}
	}
	if v == "true" || v == "false" {
		return v == "true"
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
		var x any
		if json.Unmarshal([]byte(v), &x) == nil {
			return x
		}
	}
	return v
}

func onlyBot() (string, error) {
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(apiBase() + "/bots")
	if err != nil {
		return "", fmt.Errorf("the lodestar API is not reachable at %s (is start.bat running?): %w", apiBase(), err)
	}
	defer resp.Body.Close()
	var list []struct {
		Name      string `json:"name"`
		Connected bool   `json:"connected"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", err
	}
	var names []string
	for _, b := range list {
		names = append(names, b.Name)
	}
	switch len(names) {
	case 0:
		return "", fmt.Errorf("no bot yet: lodestar call POST /bots name=Gemini")
	case 1:
		return names[0], nil
	}
	return "", fmt.Errorf("several bots (%s): pick one with -b <name>", strings.Join(names, ", "))
}
