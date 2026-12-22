package relay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/continuum-app/continuum-relay/internal/apns"
)

const claudeBox = "\n────────────────────\n❯ \n────────────────────\n  ⏵⏵ auto mode on (shift+tab to cycle)\n"

func TestScreenStates(t *testing.T) {
	for _, c := range []struct{ name, screen, want string }{
		{"over, with how long it took", "❯ do it\n\n⏺ All done.\n\n✻ Worked for 54s\n" + claudeBox, StateDone},
		{"over, accented verb and more after the time", "⏺ Done.\n\n✻ Sautéed for 1m 6s · 1 shell still running\n" + claudeBox, StateDone},
		{"over, the reply's start scrolled off", strings.Repeat("  text\n", 18) + "✻ Cooked for 1h 2m 3s\n" + claudeBox, StateDone},
		{"the next turn, the last one's time still showing", "⏺ Done.\n✻ Worked for 54s\n❯ more\n✻ Pondering… (3s)\n" + claudeBox, StateWorking},
		{"a reply that names a time, ● bullet", "❯ do it\n\n● All tests pass in 12s.\n" + claudeBox, StateDone},
		{"a reply with an ellipsis, ● bullet", "❯ do it\n\n● Renamed the item to Open…\n" + claudeBox, StateDone},
		{"working on a numbered message", "❯ 1. fix the bug\n  2. and this\n\n✻ Pondering… (10s · ↓ 1k tokens)\n" + claudeBox, StateWorking},
		{"done with a numbered message", "❯ 1. fix the bug\n  2. and this\n\n⏺ Fixed.\n" + claudeBox, StateDone},
		{"a reply about a y/n prompt", "❯ q\n\n⏺ It asks Continue? [y/N]\n" + claudeBox, StateDone},
		{"a y/n prompt answered", "Continue? [y/N] y\nok", StateIdle},
		{"a y/n prompt", "Do you want to continue? [Y/n] ", StateWaiting},
		{"a menu, input box or not", " ❯ 1. Yes\n   2. No\n" + claudeBox, StateWaiting},
	} {
		if s := parseScreen(c.screen); s.State != c.want {
			t.Errorf("%s: %s, want %s", c.name, s.State, c.want)
		}
	}
	if s := parseScreen("⏺ Done.\n✻ Worked for 1m 6s\n" + claudeBox); s.Meta.Took != "1m 6s" || len(s.Lines) != 1 {
		t.Errorf("took %q, lines %q", s.Meta.Took, s.Lines)
	}
}

func TestScreenStripsHyperlinksAndFits(t *testing.T) {
	s := parseScreen("⏺ see \x1b[31m\x1b]8;;http://x.y/z\x1b\\link\x1b]8;;\x07\x1b[39m\x0e\x0f end\n" + claudeBox)
	if !reflect.DeepEqual(s.Lines, []string{"⏺ see \x1b[31mlink\x1b[39m end"}) {
		t.Errorf("%q", s.Lines)
	}
	line := strings.Repeat("\x1b[31mab\x1b[32mcd<&>", 12)
	s = parseScreen("⏺ start\n" + strings.Repeat(line+"\n", 190) + claudeBox)
	if n := len(jsonText(map[string]any{"type": "screen", "lines": s.Lines, "meta": s.Meta})); n > 60*1024 || n < 40*1024 {
		t.Errorf("%d bytes on the wire", n)
	}
}

// projectDir is a folder a project session may use.
func projectDir(t *testing.T, project string) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("TMUX_TMPDIR"), "projects", project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func windowNames(t *testing.T, ctx context.Context, session string) []string {
	t.Helper()
	panes, err := tmuxPanes(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range panes {
		names = append(names, p.name)
	}
	slices.Sort(names)
	return names
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(30 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func TestProjectSessionsShareTheProjectsTmuxSession(t *testing.T) {
	ctx := privateTmux(t)
	h := NewHub(nil)
	dir := projectDir(t, "app")
	for _, name := range []string{"fix", "0"} { // "0" is also the number of a window
		if err := h.StartSession(name, dir, "terminal", false); err != nil {
			t.Fatal(err)
		}
	}
	if got := windowNames(t, ctx, "cx-app"); !reflect.DeepEqual(got, []string{"0", "fix"}) {
		t.Fatalf("windows of cx-app: %q", got)
	}
	if err := h.StartSession("fix", dir, "terminal", false); err == nil {
		t.Error("the name is taken")
	}
	if err := h.SendText("0", "echo to-zero"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "text in 0", func() bool {
		lines, _ := h.CaptureScreen("0", 10)
		return strings.Contains(strings.Join(lines, "\n"), "to-zero")
	})
	if lines, _ := h.CaptureScreen("fix", 10); strings.Contains(strings.Join(lines, "\n"), "to-zero") {
		t.Error("typed into the wrong agent")
	}
	if err := h.EndSession("0"); err != nil {
		t.Fatal(err)
	}
	if got := windowNames(t, ctx, "cx-app"); !reflect.DeepEqual(got, []string{"fix"}) {
		t.Fatalf("after ending 0: %q", got)
	}
	if err := h.EndSession("fix"); err != nil {
		t.Fatal(err)
	}
	if got := windowNames(t, ctx, "cx-app"); got != nil {
		t.Errorf("after ending fix: %q", got)
	}
}

func TestEndSessionLeavesOtherSessionsAlone(t *testing.T) {
	ctx := privateTmux(t)
	h := NewHub(nil)
	app, web := projectDir(t, "app"), projectDir(t, "web")
	// "web" of project app has no window any more; cx-web is another project's
	if err := h.StartSession("agent", web, "terminal", false); err != nil {
		t.Fatal(err)
	}
	h.CreateSession("web", app, "claudeCode")
	if err := h.EndSession("web"); err != nil {
		t.Fatal(err)
	}
	if got := windowNames(t, ctx, "cx-web"); len(got) != 1 {
		t.Errorf("another project's agent was ended: %q", got)
	}
	// what an older relay started for a project: a session of its own
	if out, err := tmuxCommand(ctx, "new-session", "-d", "-s", "cx-old", "-c", app, "cat").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	h.CreateSession("old", app, "claudeCode")
	if err := h.EndSession("old"); err != nil || windowNames(t, ctx, "cx-old") != nil {
		t.Errorf("ending old: %v, %q", err, windowNames(t, ctx, "cx-old"))
	}
}

func TestEndSessionEndsAnAgentThatIgnoresTheHangup(t *testing.T) {
	ctx := privateTmux(t)
	h := NewHub(nil)
	pidFile := filepath.Join(os.Getenv("TMUX_TMPDIR"), "pid")
	if out, err := tmuxCommand(ctx, "new-session", "-d", "-s", "cx-stubborn",
		"trap '' HUP TERM; echo $$ > "+pidFile+"; while :; do sleep 0.1; done").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	h.CreateSession("stubborn", "", "claudeCode")
	var pid int
	eventually(t, "it runs", func() bool {
		data, _ := os.ReadFile(pidFile)
		n, _ := fmt.Sscan(string(data), &pid)
		return n == 1
	})
	if err := h.EndSession("stubborn"); err != nil {
		t.Fatal(err)
	}
	if !waitGone([]int{pid}, 0) {
		t.Error("it said ended, but the agent runs")
	}
	if waitGone([]int{os.Getpid()}, 0) {
		t.Error("a running process is not gone")
	}
}

func TestEndSessionReportsATmuxFailure(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\necho 'server exited unexpectedly' >&2; exit 1\n"), 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	h := NewHub(nil)
	h.CreateSession("a", "", "claudeCode")
	if err := h.EndSession("a"); err == nil {
		t.Error("tmux failed: that must be reported")
	}
	if _, ok := h.GetSession("a"); !ok {
		t.Error("and the session kept")
	}
	if _, err := h.SessionActivitySnapshot(); err == nil {
		t.Error("tmux failing is not the same as there being no sessions")
	}
}

func TestNoSecretsReachTheTmuxServer(t *testing.T) {
	ctx := tmuxSocket(t) // no server: StartSession starts it
	t.Setenv("HOME", os.Getenv("TMUX_TMPDIR"))
	t.Setenv("CONTINUUM_TOKEN", "token-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")
	t.Setenv("APNS_KEY_ID", "apns-secret")
	if err := NewHub(nil).StartSession("first", "", "terminal", false); err != nil {
		t.Fatal(err)
	}
	out, err := tmuxCommand(ctx, "show-environment", "-g").Output()
	if err != nil || strings.Contains(string(out), "secret") {
		t.Errorf("err %v, environment:\n%s", err, out)
	}
}

func TestSendTextWith(t *testing.T) {
	ctx := privateTmux(t)
	h := NewHub(nil)
	run := func(session, command string) {
		t.Helper()
		if out, err := tmuxCommand(ctx, "new-session", "-d", "-s", session, command).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	text := func(session string) string {
		lines, _ := h.CaptureScreen(session, 30)
		return strings.Join(lines, "\n")
	}
	run("plain", "stty -echo; echo ready; cat") // shows a line only once Enter is pressed
	eventually(t, "cat runs", func() bool { return strings.Contains(text("plain"), "ready") })
	time.Sleep(100 * time.Millisecond)
	for _, s := range []string{"ls -la;", `a\;`, ";"} {
		if err := h.SendTextWith("plain", s, true, true); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "all three lines", func() bool { return strings.HasSuffix(text("plain"), "ls -la;\na\\;\n;") })

	run("asking", `printf ' Proceed?\n ❯ 1. Yes\n   2. No\n'; cat`)
	eventually(t, "the menu", func() bool { return strings.Contains(text("asking"), "2. No") })
	if err := h.SendTextWith("asking", "hello", true, true); !errors.Is(err, errSessionWaiting) {
		t.Errorf("got %v", err)
	}
	if strings.Contains(text("asking"), "hello") {
		t.Error("typed into a menu")
	}
	if err := h.SendTextWith("asking", "hello", false, false); err != nil {
		t.Errorf("without unless_waiting it is typed: %v", err)
	}
	if err := h.SendTextWith("nowhere", "hello", true, true); err == nil {
		t.Error("no such session")
	}
}

func TestSendTextAndUnregisterOverAConnection(t *testing.T) {
	ctx := privateTmux(t)
	if out, err := tmuxCommand(ctx, "new-session", "-d", "-s", "asking", `printf ' ❯ 1. Yes\n   2. No\n'; cat`).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	h := NewHub(nil)
	eventually(t, "the menu", func() bool { s, _ := h.CaptureScreenStyled("asking", 0); return s.State == StateWaiting })
	conn, cctx := dialClient(t)
	send(t, cctx, conn, map[string]any{"type": "send_text", "session": "asking", "text": "hi", "enter": true, "unless_waiting": true})
	if m := expect(t, cctx, conn, "error"); m["code"] != "session_waiting" {
		t.Errorf("%v", m)
	}
	send(t, cctx, conn, map[string]any{"type": "unregister_device", "device_token": "not a token"}) // ignored
	send(t, cctx, conn, map[string]any{"type": "hello"})
	features := toStrings(expect(t, cctx, conn, "hello")["features"])
	for _, f := range []string{"send_text_enter", "unregister_device"} {
		if !slices.Contains(features, f) {
			t.Errorf("%s is not advertised", f)
		}
	}
}

func TestStatusUsesTheListedNames(t *testing.T) {
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	relay := []SessionRecord{{Name: "foo", Source: "relay"}, {Name: "claude", Project: "app", Source: "relay"}, {Name: "kiro", Project: "app", Source: "relay"},
		{Name: "odd", Project: "my.app", Source: "relay"}, {Name: "gone", Source: "relay"}}
	found := []SessionRecord{{Name: "cx-foo", LastActivity: at(1), Source: "system"}, {Name: "cx-app", LastActivity: at(2), Source: "system"}, {Name: "cx-odd", LastActivity: at(3), Source: "system"},
		{Name: "cx-orphan", LastActivity: at(4), Source: "system"}, {Name: "mine", LastActivity: at(5), Source: "system"}, {Name: "foo", LastActivity: at(6), Source: "system"}}
	want := map[string]time.Time{"foo": at(1), "claude": at(2), "kiro": at(2), "odd": at(3), "cx-orphan": at(4), "mine": at(5)}
	if got := activityByName(relay, found); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeAPNs(t *testing.T, f roundTrip) *apns.Client {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	path := filepath.Join(t.TempDir(), "key.p8")
	os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	c, err := apns.New(path, "key", "team", "bundle")
	if err != nil {
		t.Fatal(err)
	}
	c.SetTransport(f)
	return c
}

func answer(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// The whole of it: an agent of a relay session works, then finishes with a time line; the alert and the
// Live Activity update both arrive.
func TestFinishingIsAnnounced(t *testing.T) {
	ctx := privateTmux(t)
	var mu sync.Mutex
	var sent []string
	h := NewHub(fakeAPNs(t, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, r.Header.Get("apns-push-type")+" "+string(body))
		mu.Unlock()
		return answer(200, "")
	}))
	screen := `printf '❯ go\n\n✻ Pondering… (3s)\n'; sleep 2; clear; printf '❯ go\n\n⏺ Done.\n\n✻ Worked for 54s\n'; sleep 60`
	if out, err := tmuxCommand(ctx, "new-session", "-d", "-s", "cx-foo", screen).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	h.CreateSession("foo", "", "claudeCode")
	h.RegisterActivity("foo", strings.Repeat("a", 64))
	h.RegisterDevice(strings.Repeat("b", 64), false)
	runCtx, stop := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); h.RunAttention(runCtx, 300*time.Millisecond) }()
	go func() { defer loops.Done(); h.RunDetector(runCtx, 300*time.Millisecond, time.Second) }()
	t.Cleanup(func() { stop(); loops.Wait() })
	has := func(kind, text string) bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.ContainsFunc(sent, func(s string) bool { return strings.HasPrefix(s, kind+" ") && strings.Contains(s, text) })
	}
	eventually(t, "a Finished alert for foo", func() bool { return has("alert", `"body":"Finished","title":"foo"`) })
	eventually(t, "a Live Activity update", func() bool { return has("liveactivity", `"lastActivityAt":`) })
	if has("liveactivity", `"lastActivityAt":"`) {
		t.Error("lastActivityAt must be a number")
	}
}

func TestAppleTime(t *testing.T) {
	if got := appleTime(time.Date(2001, 1, 2, 0, 0, 0, 0, time.UTC)); got != 86400 {
		t.Errorf("got %d", got)
	}
}

func TestPushTokensAreNotLogged(t *testing.T) {
	var mu sync.Mutex
	var log strings.Builder
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return log.Write(p)
	}), nil)))
	h := NewHub(fakeAPNs(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("i/o timeout") }))
	token := strings.Repeat("ab", 32)
	h.RegisterDevice(token, true)
	h.RegisterActivity("s", token)
	h.sendGlance(nil)
	h.sendAlert(apns.Alert{Title: "s"})
	h.pushLiveActivity("s", StatusIdle, time.Now())
	read := func() string { mu.Lock(); defer mu.Unlock(); return log.String() }
	eventually(t, "three failures in the log", func() bool { return strings.Count(read(), "i/o timeout") == 3 })
	if strings.Contains(read(), token) {
		t.Errorf("a push token is in the log:\n%s", read())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestDeadTokenIsDroppedByTheGlance(t *testing.T) {
	h := NewHub(fakeAPNs(t, func(*http.Request) (*http.Response, error) { return answer(410, `{"reason":"Unregistered"}`) }))
	h.RegisterDevice(strings.Repeat("a", 64), true)
	h.sendGlance(nil)
	eventually(t, "the token is dropped", func() bool { return !h.hasDeviceTokens() })
}

func TestLateDeadActivityTokenKeepsTheNewOne(t *testing.T) {
	h := NewHub(nil)
	newer := strings.Repeat("b", 64)
	answered := make(chan struct{})
	h.apnsClient = fakeAPNs(t, func(*http.Request) (*http.Response, error) {
		h.RegisterActivity("s", newer) // the app registers again while the old token's push is on its way
		close(answered)
		return answer(410, `{"reason":"Unregistered"}`)
	})
	h.RegisterActivity("s", strings.Repeat("a", 64))
	h.pushLiveActivity("s", StatusIdle, time.Now())
	<-answered
	time.Sleep(50 * time.Millisecond)
	h.activityMu.Lock()
	defer h.activityMu.Unlock()
	if h.activityTokens["s"] != newer {
		t.Error("the new token was dropped")
	}
}

func TestEmptyGlanceIsAList(t *testing.T) {
	if raw, _ := json.Marshal(glancePayload(nil)); string(raw) != `{"ghost":{"sessions":[]}}` {
		t.Errorf("%s", raw)
	}
}

func TestPushTokensSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STATE_DIRECTORY", dir+":/elsewhere")
	path := stateFile("push-tokens.json")
	if path != filepath.Join(dir, "push-tokens.json") {
		t.Fatal(path)
	}
	phone, watch := strings.Repeat("a", 64), strings.Repeat("b", 64)
	h := NewHub(nil)
	h.useTokenFile(path)
	h.RegisterDevice(phone, false)
	h.RegisterDevice(watch, false)
	h.RegisterDevice(watch, true) // it is a watch after all
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	h = NewHub(nil)
	h.useTokenFile(path)
	if !reflect.DeepEqual(h.deviceTokens, []string{phone, watch}) || h.watchTokens[phone] || !h.watchTokens[watch] {
		t.Fatalf("%v %v", h.deviceTokens, h.watchTokens)
	}
	h.UnregisterDevice(watch)
	h.UnregisterDevice(phone)
	h = NewHub(nil)
	h.useTokenFile(path)
	if h.hasDeviceTokens() {
		t.Error("an unregistered token came back")
	}
	t.Setenv("STATE_DIRECTORY", "")
	if got := stateFile("x"); got != "" {
		t.Errorf("without a state directory: %q", got)
	}
}

func TestRewriteEnvFileInPlace(t *testing.T) {
	dir := t.TempDir()
	old := envPath
	envPath = filepath.Join(dir, "env")
	t.Cleanup(func() { os.Chmod(dir, 0o700); envPath = old })
	newToken := strings.Repeat("b", 64)
	os.WriteFile(envPath, []byte("# hi\nCONTINUUM_TOKEN="+strings.Repeat("a", 64)+"\nX=1\n"), 0o600)
	os.Chmod(dir, 0o500) // as /etc/continuum: the relay owns the file, not the directory
	if err := rewriteEnvFile(newToken); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(envPath); string(got) != "# hi\nCONTINUUM_TOKEN="+newToken+"\nX=1\n" {
		t.Errorf("%s", got)
	}
	os.WriteFile(envPath, []byte("CONTINUUM_TOKEN="+strings.Repeat("c", 90)+"\nX=1\n"), 0o600)
	if err := rewriteEnvFile(newToken); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(envPath); string(got) != "CONTINUUM_TOKEN="+newToken+"\nX=1\n" {
		t.Errorf("a shorter token: %s", got)
	}
}

func TestSessionStartedLaterIsNotTimedFromTheFirst(t *testing.T) {
	captureMu.Lock()
	busySince["reused"] = time.Now().Add(-3 * time.Hour)
	captureMu.Unlock()
	privateTmux(t)
	if _, err := NewHub(nil).CaptureScreenStyled("reused", 0); err == nil {
		t.Fatal("no such session")
	}
	captureMu.Lock()
	defer captureMu.Unlock()
	if _, ok := busySince["reused"]; ok {
		t.Error("still remembered")
	}
}
