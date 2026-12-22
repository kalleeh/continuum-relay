package relay

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tmuxSocket points tmux at a socket directory of the test's own, with no server on it yet.
func tmuxSocket(t *testing.T) context.Context {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	// A short path: tmux's socket path has a tight length limit that t.TempDir() exceeds on macOS.
	dir, err := os.MkdirTemp("/tmp", "cxt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")
	t.Setenv("CONTINUUM_NO_USER_SCOPE", "1") // a CI machine has no user manager
	captureMu.Lock()                         // the last test may have had a session of the same name
	clear(captureCache)
	captureMu.Unlock()
	ctx := context.Background()
	t.Cleanup(func() { _ = tmuxCommand(ctx, "kill-server").Run() })
	return ctx
}

// privateTmux is tmuxSocket with a server running, without anyone's ~/.tmux.conf. The server has been seen to
// die while starting ("server exited unexpectedly", once, in CI), so that is tried again.
func privateTmux(t *testing.T) context.Context {
	t.Helper()
	ctx := tmuxSocket(t)
	for try := 1; ; try++ {
		out, err := tmuxCommand(ctx, "-f", "/dev/null", "new-session", "-d", "-s", "keep-server", "cat").CombinedOutput()
		if err == nil {
			// These tests end with kill-server: never on a server that is someone's.
			socket, _ := tmuxCommand(ctx, "display-message", "-p", "#{socket_path}").Output()
			dir, _ := filepath.EvalSymlinks(os.Getenv("TMUX_TMPDIR"))
			if !strings.HasPrefix(string(socket), dir+"/") {
				t.Fatalf("tmux is on %q, not in the test's own %q", socket, dir)
			}
			return ctx
		}
		version, _ := exec.Command("tmux", "-V").Output()
		t.Logf("starting tmux (%s), try %d: %v: %s", version, try, err, out)
		if try == 3 {
			t.Fatal("tmux does not start")
		}
		time.Sleep(200 * time.Millisecond)
	}
}
