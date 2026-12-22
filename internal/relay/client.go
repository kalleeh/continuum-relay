package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"nhooyr.io/websocket"

	"github.com/continuum-app/continuum-relay/internal/auth"
	"github.com/continuum-app/continuum-relay/internal/projects"
)

var (
	sessionNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	tokenRe       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	apnsTokenRe   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	// Live Activity push tokens are hex but longer/variable vs device tokens.
	activityTokenRe = regexp.MustCompile(`^[0-9a-fA-F]{64,512}$`)
)

type ClientMessage struct {
	Type          string `json:"type"`
	Name          string `json:"name,omitempty"`
	CWD           string `json:"cwd,omitempty"`
	SessionType   string `json:"sessionType,omitempty"`
	Session       string `json:"session,omitempty"`
	GitHubToken   string `json:"githubToken,omitempty"`
	Slug          string `json:"slug,omitempty"`
	ID            string `json:"id,omitempty"`              // tool_permission_response
	Allow         bool   `json:"allow,omitempty"`           // tool_permission_response
	Token         string `json:"token,omitempty"`           // rotate_token
	DeviceToken   string `json:"device_token,omitempty"`    // register_device
	Platform      string `json:"platform,omitempty"`        // register_device: "watch" for the Watch app's own token
	ActivityToken string `json:"activity_token,omitempty"`  // register_activity (Live Activity push token)
	Force         bool   `json:"force,omitempty"`           // remove_project: delete even with unsaved work
	Key           string `json:"key,omitempty"`             // send_key: up | down | enter | escape | one of a-z0-9
	Lines         int    `json:"lines,omitempty"`           // capture_screen: how many trailing lines
	Text          string `json:"text,omitempty"`            // send_text: typed into the session
	Enter         bool   `json:"enter,omitempty"`           // send_text: press Enter once it is typed
	UnlessWaiting bool   `json:"unless_waiting,omitempty"`  // send_text, send_key: do nothing if the session is asking something
	Prompt        string `json:"prompt,omitempty"`          // send_key: only if it is still asking this (a screen's "prompt")
	Agent         string `json:"agent,omitempty"`           // start_session: claude | kiro | terminal
	Project       string `json:"project,omitempty"`         // start_session: one of the names list_projects returns
	Status        bool   `json:"status,omitempty"`          // list_sessions: also send each session's working/idle state
	History       int    `json:"history,omitempty"`         // capture_screen (styled): also read this many lines of scrollback
	Styled        bool   `json:"styled,omitempty"`          // capture_screen: keep colours, drop the input box frame, add "activity"
	Skip          bool   `json:"skipPermissions,omitempty"` // start_session: run the agent without asking before tools
	Rate          int    `json:"rate,omitempty"`            // audio_begin: samples per second of the 16-bit mono audio that follows
	Data          string `json:"data,omitempty"`            // audio_chunk: base64 of some of that audio
}

const (
	// pingTimeout is longer than any one request takes: the answer is only seen between two of them.
	pingTimeout  = 40 * time.Second
	writeTimeout = 15 * time.Second
)

func HandleClient(ctx context.Context, conn *websocket.Conn, hub *Hub, authenticator *auth.Authenticator, clientID string) {
	slog.Info("client connected", "id", clientID)
	defer slog.Info("client disconnected", "id", clientID)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Register this client for hub-wide broadcasts (session_status from the
	// detector).
	statusCh := make(chan []byte, 16)
	hub.RegisterClient(clientID, statusCh)
	defer hub.UnregisterClient(clientID)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case data := <-statusCh:
				if err := writeText(ctx, conn, data); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// Goroutine: WebSocket ping/pong heartbeat
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				// A client that has gone (or an app iOS has suspended, whose connection stays up) never answers.
				pingCtx, pingCancel := context.WithTimeout(ctx, pingTimeout)
				err := conn.Ping(pingCtx)
				pingCancel()
				if err != nil {
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	var inbox audioInbox // the recording this client is sending, if any

	// Main loop: read client messages
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			cancel()
			break
		}
		var msg ClientMessage
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}

		switch msg.Type {
		case "hello":
			writeJSON(ctx, conn, helloMessage())

		case "audio_begin", "audio_chunk", "audio_end":
			handleAudio(ctx, conn, &inbox, msg)

		case "list_sessions":
			_ = writeText(ctx, conn, hub.SessionListJSON())
			// A client that asks ("status": true; the desk device does) also gets each session's
			// current working/idle state, which is otherwise only pushed when it changes. Other
			// clients get exactly what they always did.
			if msg.Status {
				for _, status := range hub.StatusSnapshot() {
					_ = writeText(ctx, conn, status)
				}
			}

		case "create_session":
			if !sessionNameRe.MatchString(msg.Name) {
				writeError(ctx, conn, "invalid_name", "Session name invalid")
				continue
			}
			if _, err := hub.CreateSession(msg.Name, msg.CWD, msg.SessionType); err != nil {
				writeError(ctx, conn, "create_failed", err.Error())
				continue
			}
			_ = writeText(ctx, conn, hub.SessionListJSON())

		case "attach_session":
			if !sessionNameRe.MatchString(msg.Name) {
				writeError(ctx, conn, "invalid_name", "Session name invalid")
				continue
			}
			if _, ok := hub.GetSession(msg.Name); !ok {
				writeError(ctx, conn, "not_found", "Session not found")
				continue
			}

		case "delete_session":
			if !sessionNameRe.MatchString(msg.Name) {
				writeError(ctx, conn, "invalid_name", "Session name invalid")
				continue
			}
			hub.DeleteSession(msg.Name)
			_ = writeText(ctx, conn, hub.SessionListJSON())

		case "register_device":
			if msg.DeviceToken == "" || !apnsTokenRe.MatchString(msg.DeviceToken) {
				continue
			}
			if msg.Platform != "" && msg.Platform != "watch" {
				continue
			}
			hub.RegisterDevice(msg.DeviceToken, msg.Platform == "watch")

		case "unregister_device":
			if apnsTokenRe.MatchString(msg.DeviceToken) {
				hub.UnregisterDevice(msg.DeviceToken)
			}

		case "register_activity":
			// Live Activity push token for a session. Empty token unregisters
			// (activity ended). Tokens are hex but variable length, so validate
			// loosely (hex, sane bounds) rather than the fixed device-token regex.
			if !sessionNameRe.MatchString(msg.Session) {
				continue
			}
			if msg.ActivityToken != "" && !activityTokenRe.MatchString(msg.ActivityToken) {
				continue
			}
			hub.RegisterActivity(msg.Session, msg.ActivityToken)

		case "rotate_token":
			if !tokenRe.MatchString(msg.Token) {
				writeError(ctx, conn, "invalid_token", "token must be 64 lowercase hex chars")
				continue
			}
			if err := rewriteEnvFile(msg.Token); err != nil {
				slog.Error("failed to rewrite env file during token rotation", "err", err)
				writeError(ctx, conn, "rotate_failed", fmt.Sprintf("env file rewrite failed: %v", err))
				continue
			}
			authenticator.UpdateToken(msg.Token)
			slog.Info("auth token rotated", "client_id", clientID)
			writeJSON(ctx, conn, map[string]string{"type": "token_rotated"})

		case "list_projects":
			records, err := projects.ListProjects()
			if err != nil {
				writeError(ctx, conn, "list_failed", err.Error())
				continue
			}
			writeJSON(ctx, conn, map[string]any{"type": "project_list", "projects": records})

		case "sync_project":
			if msg.Slug == "" {
				writeError(ctx, conn, "invalid_slug", "slug required")
				continue
			}
			if msg.GitHubToken == "" {
				writeError(ctx, conn, "missing_token", "githubToken required")
				continue
			}
			slug := msg.Slug
			token := msg.GitHubToken
			writeJSON(ctx, conn, map[string]string{"type": "project_sync_started", "slug": slug})
			go func() {
				err := projects.SyncProject(slug, token)
				if err != nil {
					slog.Warn("project sync failed", "slug", slug, "err", err)
					writeJSON(ctx, conn, map[string]string{
						"type": "project_sync_error", "slug": slug, "message": "sync failed",
					})
				} else {
					parts := strings.SplitN(slug, "/", 2)
					name := parts[len(parts)-1]
					writeJSON(ctx, conn, map[string]string{
						"type": "project_sync_ok", "slug": slug, "name": name,
					})
				}
			}()

		case "remove_project":
			if err := projects.RemoveProject(msg.Name, msg.Force); err != nil {
				// Distinct code for the recoverable "has unsaved work" case so
				// the client can offer a force-retry instead of a hard failure.
				code := "remove_failed"
				if errors.Is(err, projects.ErrUnsavedWork) {
					code = "remove_needs_force"
				}
				writeError(ctx, conn, code, err.Error())
				continue
			}
			writeJSON(ctx, conn, map[string]string{"type": "project_removed", "name": msg.Name})

		case "start_session":
			cwd := ""
			if msg.Project != "" {
				path, err := projectPath(msg.Project)
				if err != nil {
					writeError(ctx, conn, "start_failed", err.Error())
					continue
				}
				cwd = path
			}
			if err := hub.StartSession(msg.Name, cwd, msg.Agent, msg.Skip); err != nil {
				writeError(ctx, conn, "start_failed", err.Error())
				continue
			}
			_ = writeText(ctx, conn, hub.SessionListJSON())

		case "end_session":
			if err := hub.EndSession(msg.Name); err != nil {
				writeError(ctx, conn, "end_failed", err.Error())
				continue
			}
			_ = writeText(ctx, conn, hub.SessionListJSON())

		case "send_key":
			if err := hub.SendKeyFor(msg.Session, msg.Key, msg.Prompt, msg.UnlessWaiting); errors.Is(err, errPromptChanged) {
				writeError(ctx, conn, "prompt_changed", err.Error())
			} else if err != nil {
				writeError(ctx, conn, "send_key_failed", err.Error())
			}

		case "send_text":
			if err := hub.SendTextWith(msg.Session, msg.Text, msg.Enter, msg.UnlessWaiting); errors.Is(err, errSessionWaiting) {
				writeError(ctx, conn, "session_waiting", err.Error())
			} else if err != nil {
				writeError(ctx, conn, "send_text_failed", err.Error())
			}

		case "capture_screen":
			if msg.Styled {
				screen, err := hub.CaptureScreenStyled(msg.Session, msg.History)
				if err != nil {
					writeError(ctx, conn, "capture_failed", err.Error())
					continue
				}
				reply := map[string]any{"type": "screen", "session": msg.Session, "lines": screen.Lines,
					"state": screen.State, "elapsed": screen.Elapsed, "meta": screen.Meta}
				if screen.Prompt != "" {
					reply["prompt"] = screen.Prompt
				}
				writeJSON(ctx, conn, reply)
				continue
			}
			lines, err := hub.CaptureScreen(msg.Session, msg.Lines)
			if err != nil {
				writeError(ctx, conn, "capture_failed", err.Error())
				continue
			}
			writeJSON(ctx, conn, map[string]any{"type": "screen", "session": msg.Session, "lines": lines})

		case "project_status":
			st, err := projects.ProjectStatus(msg.Name)
			if err != nil {
				writeError(ctx, conn, "status_failed", err.Error())
				continue
			}
			writeJSON(ctx, conn, map[string]any{
				"type":        "project_status_result",
				"name":        st.Name,
				"isRepo":      st.IsRepo,
				"clean":       st.Clean,
				"uncommitted": st.Uncommitted,
				"untracked":   st.Untracked,
				"stashes":     st.Stashes,
				"unpushed":    st.Unpushed,
			})

			// Note: tool-permission responses come back over HTTP POST /api/permission
			// (handlePermissionResponse), not this WebSocket, so they can be bound to
			// the originating client's IP. There is intentionally no permission case here.
		}
	}
}

// envPath is the service's environment file. A variable for tests.
var envPath = "/etc/continuum/env"

// rewriteEnvFile updates CONTINUUM_TOKEN in the environment file, preserving all
// other lines (comments, blank lines, other KEY=VALUE pairs).
//
// It writes over the file in place: the relay owns the file but not its directory,
// where it cannot make a temporary one to rename. One token replaces another of the
// same length, so the one write leaves no moment with a shorter file.
func rewriteEnvFile(newToken string) error {
	data, err := os.ReadFile(envPath)
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, "CONTINUUM_TOKEN=") {
			lines[i] = "CONTINUUM_TOKEN=" + newToken
			found = true
			break
		}
	}
	if !found {
		// Insert before final empty element if file ended with newline.
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = append(lines[:len(lines)-1], "CONTINUUM_TOKEN="+newToken, "")
		} else {
			lines = append(lines, "CONTINUUM_TOKEN="+newToken)
		}
	}

	updated := []byte(strings.Join(lines, "\n"))
	f, err := os.OpenFile(envPath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(updated)
	if err == nil {
		err = f.Truncate(int64(len(updated)))
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func writeError(ctx context.Context, conn *websocket.Conn, code, message string) {
	data, _ := json.Marshal(map[string]string{
		"type":    "error",
		"code":    code,
		"message": message,
	})
	_ = writeText(ctx, conn, data)
}

// writeText sends one message. A client that has stopped reading is cut off after writeTimeout.
func writeText(ctx context.Context, conn *websocket.Conn, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, data)
}

// jsonText is v as JSON with "<", ">" and "&" left as they are, not as six bytes each.
func jsonText(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) {
	_ = writeText(ctx, conn, jsonText(v))
}

// projectPath resolves a project name from list_projects to its folder. Only names the relay itself
// lists are accepted, so a client cannot point a session at an arbitrary directory.
func projectPath(name string) (string, error) {
	records, err := projects.ListProjects()
	if err != nil {
		return "", err
	}
	for _, r := range records {
		if r.Name == name {
			return r.Path, nil
		}
	}
	return "", errors.New("unknown project")
}
