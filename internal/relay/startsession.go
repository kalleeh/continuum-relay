package relay

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Starting and ending sessions for clients without a terminal (the Continuum desk device).
//
// The phone app starts a session by typing `tmux new-session ...` into a terminal. A device has no
// terminal, so the relay does the same thing itself, but only from a fixed menu: the agent is one
// of the names below (never a command string from the client) and the working directory is a
// project the relay already knows. Like send_key, this grants nothing the terminal endpoint does not.

// sessionAgents maps the wire name of an agent to its session type as the phone app spells it.
var sessionAgents = map[string]string{
	"claude":   "claudeCode",
	"kiro":     "kiro",
	"terminal": "terminal",
}

// launchCommand is what gets typed into the new session's shell, or "" for a plain terminal.
// skipPermissions mirrors the phone app's option: the agent then runs tools without asking.
func launchCommand(agent string, skipPermissions bool) string {
	switch agent {
	case "claude":
		if skipPermissions {
			return "claude --dangerously-skip-permissions"
		}
		return "claude"
	case "kiro":
		// kiro-cli installs into ~/.local/bin, which a fresh tmux shell does not always have on its path.
		cmd := `export PATH="$HOME/.local/bin:$PATH"; kiro-cli chat`
		if skipPermissions {
			cmd += " --trust-all-tools"
		}
		return cmd
	}
	return ""
}

// StartSession starts the agent in a new tmux session or window, laid out as the phone app does (see
// tmuxTargets), and records it: a window <name> of session cx-<project> when cwd is a project, else the
// session cx-<name>. It refuses a name that is already taken, in the relay's records or in tmux.
func (h *Hub) StartSession(name, cwd, agent string, skipPermissions bool) error {
	if !sessionNameRe.MatchString(name) {
		return errors.New("invalid session name")
	}
	sessionType, ok := sessionAgents[agent]
	if !ok {
		return fmt.Errorf("unknown agent %q", agent)
	}
	if err := validateWorkingDir(cwd); err != nil {
		return fmt.Errorf("invalid cwd: %w", err)
	}
	if _, exists := h.GetSession(name); exists {
		return errors.New("a session with that name already exists")
	}
	container := "cx-" + name
	project := projectFromCWD(cwd)
	inProject := sessionNameRe.MatchString(project)
	if inProject {
		container = "cx-" + project
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	panes, err := tmuxPanes(ctx, container)
	if err != nil {
		return err
	}
	for _, p := range panes {
		if !inProject || p.name == name {
			return errors.New("a session with that name already exists")
		}
	}
	command, args := tmuxStartCommand, []string{"new-session", "-d", "-s", container}
	if len(panes) > 0 { // -d: whoever is looking at another window of the project stays there
		command, args = tmuxCommand, []string{"new-window", "-d", "-t", "=" + container + ":"}
	}
	args = append(args, "-n", name, "-P", "-F", "#{window_id}")
	if cwd != "" {
		args = append(args, "-c", cwd)
	}
	out, err := command(ctx, args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return fmt.Errorf("tmux: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return fmt.Errorf("tmux: %w", err)
	}
	window := strings.TrimSpace(string(out))
	if launch := launchCommand(agent, skipPermissions); launch != "" {
		// -l: typed literally; Enter is a separate key.
		if out, err := tmuxCommand(ctx, "send-keys", "-l", "-t", window, "--", launch).CombinedOutput(); err != nil {
			_ = tmuxCommand(ctx, "kill-window", "-t", window).Run()
			return fmt.Errorf("tmux: %s", strings.TrimSpace(string(out)))
		}
		_ = tmuxCommand(ctx, "send-keys", "-t", window, "Enter").Run()
	}
	_, err = h.CreateSession(name, cwd, sessionType)
	return err
}

// EndSession ends a session the relay manages (tmux session cx-<name>, or the window of a
// project-backed one) and forgets it. A discovered session that is not Continuum's own is refused.
// It is an error, and the session stays listed, if the agent is still running afterwards.
func (h *Hub) EndSession(name string) error {
	if !sessionNameRe.MatchString(name) {
		return errors.New("invalid session name")
	}
	logical := strings.TrimPrefix(name, "cx-")
	if logical == "" {
		return errors.New("invalid session name")
	}
	s, ok := h.GetSession(logical)
	if !ok && !strings.HasPrefix(name, "cx-") {
		return errors.New("only sessions started by Continuum can be ended")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	var ending []tmuxPane
	flat, err := tmuxPanes(ctx, "cx-"+logical)
	if err != nil {
		return err
	}
	rec := SessionRecord{}
	if ok {
		rec = s.GetRecord()
	}
	if rec.Project != "" && sessionNameRe.MatchString(rec.Project) {
		panes, err := tmuxPanes(ctx, "cx-"+rec.Project)
		if err != nil {
			return err
		}
		for _, p := range panes {
			if p.name == logical {
				ending = append(ending, p)
			}
		}
		// Relays before this one started a project's agent in a session of its own. Not to be confused
		// with the session of another project, which has this session's name.
		if len(ending) == 0 && len(flat) > 0 && samePath(flat[0].cwd, rec.WorkingDirectory) {
			ending = flat
		}
	} else {
		for _, other := range h.relayRecords() {
			if other.Name != logical && other.Project == logical && len(flat) > 0 {
				return fmt.Errorf("it shares its tmux session with %q", other.Name)
			}
		}
		ending = flat
	}

	agents := make([]int, 0, len(ending))
	for _, p := range ending {
		agents = append(agents, foregroundGroup(ctx, p.pid))
	}
	for _, p := range ending {
		if out, err := tmuxCommand(ctx, "kill-window", "-t", p.window).CombinedOutput(); err != nil && !tmuxGone(string(out)) {
			return fmt.Errorf("tmux: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if !waitGone(agents, endGrace) {
		for _, g := range agents { // it ignored the hangup
			if g > 1 {
				_ = syscall.Kill(-g, syscall.SIGKILL)
			}
		}
		if !waitGone(agents, time.Second) {
			return errors.New("the agent is still running")
		}
	}
	h.DeleteSession(logical)
	forgetBusy(name)
	forgetBusy(logical)
	return nil
}

// endGrace is how long an agent has to finish by itself once its terminal is closed.
const endGrace = 2 * time.Second

func samePath(a, b string) bool {
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// foregroundGroup is the process group in the foreground of the terminal whose shell is pid: the agent, or
// the shell itself when nothing runs in it. Something the agent left running in the background is not in it.
func foregroundGroup(ctx context.Context, pid int) int {
	out, err := exec.CommandContext(ctx, "ps", "-o", "tpgid=", "-p", strconv.Itoa(pid)).Output()
	if group, convErr := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && convErr == nil && group > 1 {
		return group
	}
	return pid
}

// waitGone waits until none of the process groups' leaders is left; false if one still is when time is up.
func waitGone(groups []int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		alive := false
		for _, g := range groups {
			if g > 1 && !errors.Is(syscall.Kill(g, 0), syscall.ESRCH) {
				alive = true
			}
		}
		if !alive {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
