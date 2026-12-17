// GateKeeper: access schedules for accounts of a service with a management API.
//
// One process serves the web page and runs the scheduler (every minute and right
// after every change). An account is switched by its "enable" flag through the
// panel API:  GET clients/list,  POST clients/bulkEnable | clients/bulkDisable
// with {"emails": [...]}, Bearer token.
//
// Files (paths can be moved with GK_ETC / GK_VAR):
//
//	/etc/gatekeeper/settings.json    site settings and API access, see settings.example.json
//	/etc/gatekeeper/auth.json        scrypt hash of the page password (set-password)
//	/var/lib/gatekeeper/config.json  schedules, manual overrides, global switch
//	/var/lib/gatekeeper/state.json   what the scheduler applied last
//	/var/lib/gatekeeper/health.json  written by the scheduler every minute (see health)
//	/var/lib/gatekeeper/sessions.json, events.jsonl
//
// Commands:
//
//	gatekeeper [serve]       web page + scheduler
//	gatekeeper set-password  read a new password from stdin
//	gatekeeper tick          one scheduler pass and exit
//	gatekeeper health        print the scheduler's health as JSON; exit code 1 on a problem
//	gatekeeper version       print the version
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // schedules work without the system time zone database
	"unicode/utf8"
)

// Version is the top entry of releases.json (checked by a test and at start).
const Version = "2.0.0"

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	if cmd == "version" || cmd == "--version" {
		fmt.Println(Version)
		return
	}
	a, err := NewApp(envOr("GK_ETC", "/etc/gatekeeper"), envOr("GK_VAR", "/var/lib/gatekeeper"))
	if err != nil {
		fatal(err.Error())
	}
	switch cmd {
	case "set-password":
		pw, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && err != io.EOF {
			fatal(err.Error())
		}
		pw = strings.TrimRight(pw, "\n")
		if utf8.RuneCountInString(pw) < 12 {
			fatal("password too short")
		}
		if err := a.SetPassword(pw); err != nil {
			fatal(err.Error())
		}
		fmt.Println("password set")
	case "tick":
		if err := a.Tick("вручную"); err != nil {
			fatal(err.Error())
		}
	case "health":
		r := a.Health(time.Now().Unix())
		b, _ := marshal(r, false)
		fmt.Println(string(b))
		if ok, _ := r["ok"].(bool); !ok {
			os.Exit(1)
		}
	case "serve":
		serve(a)
	default:
		fatal("unknown command " + strconv.Quote(cmd) + "; use serve, set-password, tick, health or version")
	}
}

func serve(a *App) {
	if top, err := releasesTop(); err != nil {
		fmt.Println("WARNING: releases.json:", err)
	} else if top != Version {
		fmt.Printf("WARNING: Version %s != releases.json %s\n", Version, top)
	}
	go a.Scheduler()
	addr := net.JoinHostPort(a.Set.Listen, strconv.Itoa(a.Set.Port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           a,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // a change waits for the panel (60 s per call)
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	fmt.Printf("GateKeeper %s listening %s\n", Version, addr)
	fatal(srv.ListenAndServe().Error())
}

func releasesTop() (string, error) {
	b, err := static.ReadFile("releases.json")
	if err != nil {
		return "", err
	}
	var r []struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", err
	}
	if len(r) == 0 {
		return "", fmt.Errorf("empty")
	}
	return r[0].Version, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
