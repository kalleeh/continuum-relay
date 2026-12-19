package relay

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/continuum-app/continuum-relay/internal/apns"
)

// Attention alerts: a push when an agent starts waiting for an answer, and when it finishes a piece of work.
//
// The relay reads each agent session's screen itself (the same analysis capture_screen does for a client that
// asks), so the alert arrives with no app open: on a phone in a pocket, or on a Watch with no phone near it.
// The push says which session and which of the two happened, and nothing of what is on the screen.

type attentionEvent int

const (
	attentionNone attentionEvent = iota
	attentionAsked
	attentionFinished
)

// attention is what was last seen of one session.
type attention struct {
	state        string
	workingPolls int // how many polls in a row it has been working
}

// step takes the state a new reading shows and says whether it is worth an alert. The first reading of a
// session is only a baseline. "Finished" needs it to have been working for two readings running, so a
// one-poll blip (a spinner between two prompts) is not announced.
func (a *attention) step(now string) attentionEvent {
	prev, worked := a.state, a.workingPolls
	a.state = now
	if now == StateWorking {
		a.workingPolls++
	} else {
		a.workingPolls = 0
	}
	switch {
	case prev == "":
		return attentionNone
	case now == StateWaiting && prev != StateWaiting:
		return attentionAsked
	case now == StateDone && prev == StateWorking && worked >= 2:
		return attentionFinished
	}
	return attentionNone
}

// attentionAlert is the push for an event: the session's name and a fixed phrase, never session content.
func attentionAlert(session string, ev attentionEvent) apns.Alert {
	if ev == attentionAsked {
		return apns.Alert{Title: session, Body: "Waiting for you", SessionID: session, Category: "SESSION_PERMISSION", CollapseID: "ask:" + session}
	}
	return apns.Alert{Title: session, Body: "Finished", SessionID: session, Category: "SESSION_FINISHED", CollapseID: "done:" + session}
}

// watchesAttention says whether a session is one to read: the agents and terminals the relay runs, not the
// tmux sessions it merely found.
func watchesAttention(rec SessionRecord) bool {
	return rec.Type != "ollama" && (rec.Source != "system" || strings.HasPrefix(rec.Name, "cx-"))
}

// RunAttention reads the agent sessions' screens every poll and sends an alert when one starts asking or
// finishes. Blocks until ctx is cancelled. Without an APNs key it returns at once; with no device registered
// it reads nothing.
func (h *Hub) RunAttention(ctx context.Context, poll time.Duration) {
	if h.apnsClient == nil {
		return
	}
	seen := make(map[string]*attention)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	slog.Info("attention alerts started", "poll", poll)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !h.hasDeviceTokens() {
				clear(seen) // nobody to tell: start from a fresh baseline when somebody registers
				continue
			}
			live := make(map[string]bool)
			for _, rec := range h.ListSessions() {
				if !watchesAttention(rec) {
					continue
				}
				live[rec.Name] = true
				screen, err := h.CaptureScreenStyled(rec.Name, 0)
				if err != nil {
					continue
				}
				a := seen[rec.Name]
				if a == nil {
					a = &attention{}
					seen[rec.Name] = a
				}
				if ev := a.step(screen.State); ev != attentionNone {
					h.sendAlert(attentionAlert(rec.Name, ev))
				}
			}
			for name := range seen {
				if !live[name] {
					delete(seen, name)
				}
			}
		}
	}
}
