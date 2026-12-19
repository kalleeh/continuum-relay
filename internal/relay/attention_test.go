package relay

import (
	"strings"
	"testing"
)

func TestAttentionSteps(t *testing.T) {
	cases := []struct {
		name   string
		states []string
		want   []attentionEvent
	}{
		{"the first reading is a baseline", []string{StateWaiting, StateWaiting}, []attentionEvent{attentionNone, attentionNone}},
		{"starts asking", []string{StateWorking, StateWaiting, StateWaiting}, []attentionEvent{attentionNone, attentionAsked, attentionNone}},
		{"asks again after an answer", []string{StateWaiting, StateWorking, StateWaiting}, []attentionEvent{attentionNone, attentionNone, attentionAsked}},
		{"asks from idle", []string{StateIdle, StateWaiting}, []attentionEvent{attentionNone, attentionAsked}},
		{"finishes after real work", []string{StateIdle, StateWorking, StateWorking, StateDone, StateDone}, []attentionEvent{attentionNone, attentionNone, attentionNone, attentionFinished, attentionNone}},
		{"a one-poll blip is not finishing", []string{StateIdle, StateWorking, StateDone}, []attentionEvent{attentionNone, attentionNone, attentionNone}},
		{"done to idle says nothing", []string{StateDone, StateIdle, StateDone}, []attentionEvent{attentionNone, attentionNone, attentionNone}},
		{"working to idle says nothing", []string{StateIdle, StateWorking, StateWorking, StateIdle}, []attentionEvent{attentionNone, attentionNone, attentionNone, attentionNone}},
	}
	for _, c := range cases {
		var a attention
		for i, s := range c.states {
			if got := a.step(s); got != c.want[i] {
				t.Errorf("%s: reading %d (%s) gave %d, want %d", c.name, i, s, got, c.want[i])
			}
		}
	}
}

// The alert names the session and what happened, and carries nothing else.
func TestAttentionAlertHasNoContent(t *testing.T) {
	asked := attentionAlert("fix-auth", attentionAsked)
	if asked.Title != "fix-auth" || asked.Body != "Waiting for you" || asked.SessionID != "fix-auth" || asked.Category != "SESSION_PERMISSION" || asked.CollapseID != "ask:fix-auth" {
		t.Errorf("asked alert: %+v", asked)
	}
	done := attentionAlert("fix-auth", attentionFinished)
	if done.Body != "Finished" || done.Category != "SESSION_FINISHED" || done.CollapseID != "done:fix-auth" {
		t.Errorf("finished alert: %+v", done)
	}
}

func TestWatchesAttention(t *testing.T) {
	for _, c := range []struct {
		rec  SessionRecord
		want bool
	}{
		{SessionRecord{Name: "fix", Type: "claude", Source: "relay"}, true},
		{SessionRecord{Name: "cx-api", Type: "terminal", Source: "system"}, true},
		{SessionRecord{Name: "scratch", Type: "terminal", Source: "system"}, false},
		{SessionRecord{Name: "llama3", Type: "ollama", Source: "relay"}, false},
	} {
		if got := watchesAttention(c.rec); got != c.want {
			t.Errorf("%s: %v, want %v", c.rec.Name, got, c.want)
		}
	}
}

func TestRegisterDeviceKeepsWatchTokensApart(t *testing.T) {
	h := NewHub(nil)
	if h.hasDeviceTokens() {
		t.Fatal("a new hub has no tokens")
	}
	phone, watch := strings.Repeat("a", 64), strings.Repeat("b", 64)
	h.RegisterDevice(phone, false)
	h.RegisterDevice(watch, true)
	h.RegisterDevice(watch, true) // again: no duplicate
	if len(h.deviceTokens) != 2 || h.watchTokens[phone] || !h.watchTokens[watch] {
		t.Fatalf("tokens %v, watch %v", h.deviceTokens, h.watchTokens)
	}
	for i := 0; i < maxDeviceTokens; i++ { // pushed out by newer ones, the watch mark goes with it
		h.RegisterDevice(strings.Repeat("c", 63)+string(rune('a'+i)), false)
	}
	if h.watchTokens[watch] {
		t.Fatal("an evicted watch token is still marked")
	}
}
