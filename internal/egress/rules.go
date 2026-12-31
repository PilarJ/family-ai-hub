// Package egress is the only way out for local apps: an HTTP CONNECT proxy with
// a credential and rules per app. Apps sit on internal networks, so without the
// proxy they reach nothing.
package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"familyhub/internal/netguard"
)

const maxRulesBytes = 1 << 20

// App is what one local app may reach.
type App struct {
	Name      string `json:"name"`
	KeySHA256 string `json:"key_sha256"` // HashKey of the proxy password
	Internet  bool   `json:"internet,omitempty"`
	// LAN lists local targets as host:port, matched against what the app asks for.
	LAN []string `json:"lan,omitempty"`
	// Only, when set, replaces the other two: just these public host:port names.
	// It is how an install step reaches its package registry and nothing else.
	Only []string `json:"only,omitempty"`
	// Deny lists the networks of Docker on this computer, which no entry of
	// the home network leads into.
	Deny []string `json:"deny,omitempty"`
}

// HashKey is how a proxy password is stored in the rules. The passwords are
// random, so a plain hash is enough.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (a App) lan(hostport string) bool {
	return slices.ContainsFunc(a.LAN, func(entry string) bool {
		host, port, err := net.SplitHostPort(strings.TrimSpace(entry))
		return err == nil && netguard.JoinHostPort(host, port) == hostport
	})
}

// FileRules reads {"apps": [...]} from path and again whenever the file changes.
// A missing or broken file permits nothing.
func FileRules(path string) func() []App {
	var mu sync.Mutex
	var apps []App
	var seen time.Time
	var size int64
	return func() []App {
		mu.Lock()
		defer mu.Unlock()
		info, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("egress rules unreadable", "err", err)
			}
			apps, seen, size = nil, time.Time{}, 0
			return nil
		}
		if info.ModTime().Equal(seen) && info.Size() == size {
			return apps
		}
		seen, size, apps = info.ModTime(), info.Size(), nil
		var file struct {
			Apps []App `json:"apps"`
		}
		raw, err := os.ReadFile(path)
		if err == nil && len(raw) > maxRulesBytes {
			err = errors.New("file is too large")
		}
		if err == nil {
			err = json.Unmarshal(raw, &file)
		}
		if err != nil {
			slog.Error("egress rules invalid, everything is denied", "err", err)
			return nil
		}
		apps = file.Apps
		return apps
	}
}
