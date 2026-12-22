package relay

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
)

// The push tokens are kept in a file, so alerts go on after the relay restarts with no app open to register
// again. It holds tokens only, readable by the relay's user alone.

type savedToken struct {
	Token string `json:"token"`
	Watch bool   `json:"watch,omitempty"`
}

// stateFile is where a file of that name goes in the directory systemd gives the service (StateDirectory=),
// or "" when there is none.
func stateFile(name string) string {
	dirs := filepath.SplitList(os.Getenv("STATE_DIRECTORY"))
	if len(dirs) == 0 || dirs[0] == "" {
		return ""
	}
	return filepath.Join(dirs[0], name)
}

// useTokenFile takes over the tokens saved in path and saves later changes there.
func (h *Hub) useTokenFile(path string) {
	h.tokenMu.Lock()
	defer h.tokenMu.Unlock()
	h.tokenFile = path
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || path == "" {
		return
	}
	var saved []savedToken
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		slog.Warn("could not read the saved push tokens", "err", err)
		return
	}
	h.watchTokens = make(map[string]bool)
	for _, t := range saved {
		if len(h.deviceTokens) == maxDeviceTokens || !apnsTokenRe.MatchString(t.Token) {
			continue
		}
		h.deviceTokens = append(h.deviceTokens, t.Token)
		if t.Watch {
			h.watchTokens[t.Token] = true
		}
	}
}

func (h *Hub) saveTokensLocked() {
	if h.tokenFile == "" {
		return
	}
	saved := make([]savedToken, 0, len(h.deviceTokens))
	for _, t := range h.deviceTokens {
		saved = append(saved, savedToken{Token: t, Watch: h.watchTokens[t]})
	}
	data, _ := json.Marshal(saved)
	tmp := h.tokenFile + ".tmp"
	err := os.WriteFile(tmp, data, 0o600)
	if err == nil {
		err = os.Rename(tmp, h.tokenFile)
	}
	if err != nil {
		slog.Warn("could not save the push tokens", "err", err)
	}
}
