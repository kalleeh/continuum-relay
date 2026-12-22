package relay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/continuum-app/continuum-relay/internal/sysinfo"
	"github.com/continuum-app/continuum-relay/internal/terminal"
)

// Remote control of a session's TUI for clients without a terminal (the
// Continuum desk device): send one of a few named keys, type dictated text, and
// read back the last lines on screen so the user can see what they are answering.
//
// This grants nothing the terminal endpoint doesn't already: the same token
// opens a full PTY on :7681. Keys are restricted to a fixed set of named keys
// plus single characters a-z / 0-9 (for "[y/n]" style prompts), so nothing a
// client sends can be interpreted by tmux as anything but that one key.

// tmuxKeyNames maps the wire names accepted in send_key to tmux key names.
var tmuxKeyNames = map[string]string{
	"up":     "Up",
	"down":   "Down",
	"enter":  "Enter",
	"escape": "Escape",
}

const (
	maxScreenLines     = 30
	maxScreenLineRunes = 300
)

// tmuxCommand builds a tmux invocation that reaches the user's tmux server and
// uses a UTF-8 locale (see tmuxDiscoveryCommand for why both matter).
//
// The relay's secrets are left out of its environment, as for a PTY: the command
// may start the tmux server, which passes what it was given to every session.
func tmuxCommand(ctx context.Context, args ...string) *exec.Cmd {
	return asTmuxUser(exec.CommandContext(ctx, "tmux", args...))
}

// tmuxStartCommand is tmuxCommand for one that may start the tmux server: that then runs outside
// the relay's own cgroup, as a PTY's does, so that restarting the relay does not end every session.
func tmuxStartCommand(ctx context.Context, args ...string) *exec.Cmd {
	full, scoped := terminal.UserScope(append([]string{"tmux"}, args...))
	cmd := asTmuxUser(exec.CommandContext(ctx, full[0], full[1:]...))
	if scoped && os.Getenv("XDG_RUNTIME_DIR") == "" { // how systemd-run finds the user's manager
		uid := os.Getuid()
		if u := tmuxUser(); u != nil {
			uid = u.uid
		}
		cmd.Env = append(cmd.Env, fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", uid))
	}
	return cmd
}

func asTmuxUser(cmd *exec.Cmd) *exec.Cmd {
	env := append(terminal.StripSecrets(os.Environ()), "LC_ALL=C.UTF-8")
	if dir := tmuxSocketDir(); dir != "" {
		env = append(env, "TMUX_TMPDIR="+dir)
	}
	if u := tmuxUser(); u != nil {
		env = append(env, "HOME="+u.home)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(u.uid), Gid: uint32(u.gid)}}
	}
	cmd.Env = env
	return cmd
}

type tmuxOwner struct {
	uid, gid int
	home     string
}

// tmuxUser is who the sessions belong to when the relay itself runs as root (the macOS LaunchDaemon):
// the user PTYs run as. As root, tmux would talk to root's server, and start agents as root. Nil when
// the relay already runs as an ordinary user.
var tmuxUser = sync.OnceValue(func() *tmuxOwner {
	if os.Getuid() != 0 {
		return nil
	}
	name := os.Getenv("CONTINUUM_USER")
	if name == "" {
		name = sysinfo.Detect().User
	}
	u, err := user.Lookup(name)
	if err != nil {
		return nil
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	if uid <= 0 {
		return nil
	}
	return &tmuxOwner{uid: uid, gid: gid, home: u.HomeDir}
})

// tmuxGone says whether what tmux printed means that there is no such session or window, or no server at all.
func tmuxGone(output string) bool {
	return strings.Contains(output, "can't find") || strings.Contains(output, "no server running") ||
		strings.Contains(output, "error connecting") && strings.Contains(output, "No such file")
}

// tmuxPane is one pane of a tmux session.
type tmuxPane struct {
	window, name string // the window's id ("@3") and name
	pid          int
	cwd          string // the folder the tmux session was started in
}

// tmuxPanes lists every pane of a tmux session; none if there is no such session. Windows are matched on
// the names listed here, because tmux takes a name like "0" for the number of a window.
func tmuxPanes(ctx context.Context, session string) ([]tmuxPane, error) {
	out, err := tmuxCommand(ctx, "list-panes", "-s", "-t", "="+session+":", "-F",
		"#{window_id}\t#{pane_pid}\t#{window_name}\t#{session_path}").CombinedOutput()
	if err != nil {
		if tmuxGone(string(out)) {
			return nil, nil
		}
		return nil, fmt.Errorf("tmux: %w: %s", err, strings.TrimSpace(string(out)))
	}
	var panes []tmuxPane
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.SplitN(line, "\t", 4)
		if len(f) < 4 {
			continue
		}
		pid, _ := strconv.Atoi(f[1])
		panes = append(panes, tmuxPane{window: f[0], pid: pid, name: f[2], cwd: f[3]})
	}
	return panes, nil
}

// tmuxTargets returns the tmux targets a session name may live at, most
// specific first, mirroring how the iOS client creates sessions
// (TerminalAdapter): a project-backed agent is a window named <name> in session
// cx-<project>; a flat relay session is cx-<name>; a discovered session is
// addressed by its bare tmux name. "=" forces exact matches, so a name can
// never select a different session by prefix.
func tmuxTargets(name string, rec *SessionRecord) []string {
	if rec == nil {
		return []string{"=" + name + ":"}
	}
	var targets []string
	if rec.Project != "" && sessionNameRe.MatchString(rec.Project) {
		targets = append(targets, "=cx-"+rec.Project+":="+name)
	}
	return append(targets, "=cx-"+name+":")
}

func (h *Hub) tmuxTargetsFor(name string) []string {
	if s, ok := h.GetSession(name); ok {
		rec := s.GetRecord()
		return tmuxTargets(name, &rec)
	}
	return tmuxTargets(name, nil)
}

// runOnSession runs a tmux subcommand against the first target that exists.
// args must contain the placeholder "{target}" where the target goes.
func (h *Hub) runOnSession(name string, args ...string) ([]byte, error) {
	if !sessionNameRe.MatchString(name) {
		return nil, errors.New("invalid session name")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, target := range h.tmuxTargetsFor(name) {
		if session, isWindow := strings.CutSuffix(target, ":="+name); isWindow && strings.Trim(name, "0123456789") == "" {
			// all digits: tmux would take it for a window's number
			panes, _ := tmuxPanes(ctx, strings.TrimPrefix(session, "="))
			i := slices.IndexFunc(panes, func(p tmuxPane) bool { return p.name == name })
			if i < 0 {
				continue
			}
			target = panes[i].window
		}
		resolved := make([]string, len(args))
		for i, a := range args {
			if a == "{target}" {
				a = target
			}
			resolved[i] = a
		}
		if out, err := tmuxCommand(ctx, resolved...).Output(); err == nil {
			return out, nil
		}
	}
	return nil, errors.New("session not found in tmux")
}

// SendKey presses one key in the session's active pane: a named key from
// tmuxKeyNames, or a single lowercase letter or digit typed literally.
func (h *Hub) SendKey(name, key string) error {
	if tmuxKey, ok := tmuxKeyNames[key]; ok {
		_, err := h.runOnSession(name, "send-keys", "-t", "{target}", tmuxKey)
		return err
	}
	if len(key) == 1 && (key[0] >= 'a' && key[0] <= 'z' || key[0] >= '0' && key[0] <= '9') {
		// -l: literal, so the character is never looked up as a tmux key name.
		_, err := h.runOnSession(name, "send-keys", "-l", "-t", "{target}", key)
		return err
	}
	return fmt.Errorf("unsupported key %q", key)
}

const maxSendTextBytes = 2000

// SendText types text into the session's active pane exactly as given, without pressing
// Enter: the caller sends that separately (send_key "enter") once the user has seen the text
// in place. Control characters are refused, so the text cannot submit itself or drive the TUI.
func (h *Hub) SendText(name, text string) error {
	if text == "" || len(text) > maxSendTextBytes {
		return fmt.Errorf("text must be 1 to %d bytes", maxSendTextBytes)
	}
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return errors.New("text contains control characters")
		}
	}
	if strings.HasSuffix(text, ";") { // which tmux takes for the end of the command, unless escaped
		text = text[:len(text)-1] + `\;`
	}
	// -l: literal, never looked up as key names. "--": text starting with "-" is not an option.
	_, err := h.runOnSession(name, "send-keys", "-l", "-t", "{target}", "--", text)
	return err
}

var errPromptChanged = errors.New("the session is not asking what it was when this key was chosen")

// SendKeyFor is SendKey for someone who was looking at the question prompt, or, with unlessWaiting, at no
// question at all. If the session has moved on the key is not pressed: it would answer something not seen.
func (h *Hub) SendKeyFor(name, key, prompt string, unlessWaiting bool) error {
	if prompt != "" || unlessWaiting {
		screen, err := h.captureStyledNow(name, 0)
		if err != nil {
			return err
		}
		if screen.Prompt != prompt { // (empty while it asks nothing)
			return errPromptChanged
		}
	}
	return h.SendKey(name, key)
}

var errSessionWaiting = errors.New("the session is waiting for an answer")

// enterDelay is left between the text and Enter: an agent that reads both at once takes them for a paste, and
// the Enter for a new line in it.
const enterDelay = 100 * time.Millisecond

// SendTextWith is SendText, then Enter if asked for and only if the text was typed. With unlessWaiting nothing
// is typed into a session that is asking something, where it could pick an answer.
func (h *Hub) SendTextWith(name, text string, enter, unlessWaiting bool) error {
	if unlessWaiting {
		screen, err := h.captureStyledNow(name, 0)
		if err != nil {
			return err
		}
		if screen.State == StateWaiting {
			return errSessionWaiting
		}
	}
	if err := h.SendText(name, text); err != nil || !enter {
		return err
	}
	time.Sleep(enterDelay)
	if err := h.SendKey(name, "enter"); err != nil {
		return fmt.Errorf("typed, but Enter was not pressed: %w", err)
	}
	return nil
}

// CaptureScreen returns the last non-empty lines currently visible in the
// session's active pane, as plain text, oldest first.
func (h *Hub) CaptureScreen(name string, maxLines int) ([]string, error) {
	out, err := h.runOnSession(name, "capture-pane", "-p", "-t", "{target}")
	if err != nil {
		return nil, err
	}
	return lastScreenLines(string(out), maxLines), nil
}

func lastScreenLines(screen string, maxLines int) []string {
	if maxLines < 1 || maxLines > maxScreenLines {
		maxLines = maxScreenLines
	}
	lines := []string{}
	for _, line := range strings.Split(screen, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > maxScreenLineRunes {
			line = string(r[:maxScreenLineRunes])
		}
		lines = append(lines, line)
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines
}
