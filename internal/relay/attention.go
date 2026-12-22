package relay

import (
	"context"
	"errors"
	"log/slog"
	"sort"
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
	case (now == StateDone || now == StateIdle) && prev == StateWorking && worked >= 2:
		// Idle too: a reply longer than the screen has no first line left to recognise it by.
		return attentionFinished
	}
	return attentionNone
}

// attentionAlert is the push for an event: the session's name and a fixed phrase, never session content.
// glance (every watched session's name and state) rides along for the Watch's face.
func attentionAlert(session string, ev attentionEvent, glance map[string]any) apns.Alert {
	if ev == attentionAsked {
		return apns.Alert{Title: session, Body: "Waiting for you", SessionID: session, Category: "SESSION_PERMISSION", CollapseID: "ask:" + session, Extra: glance}
	}
	return apns.Alert{Title: session, Body: "Finished", SessionID: session, Category: "SESSION_FINISHED", CollapseID: "done:" + session, Extra: glance}
}

// glanceEntry is one session on the Watch's face: its name and state.
type glanceEntry struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// maxGlance bounds the list so the push stays small.
const maxGlance = 12

// glancePayload wraps the list the way the Watch app reads it.
func glancePayload(entries []glanceEntry) map[string]any {
	if entries == nil {
		entries = []glanceEntry{} // JSON [], which the Watch can read; it cannot read null
	}
	if len(entries) > maxGlance {
		entries = entries[:maxGlance]
	}
	return map[string]any{"ghost": map[string]any{"sessions": entries}}
}

// glanceKey is the list as one string, to tell whether it changed.
func glanceKey(entries []glanceEntry) string {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.Name)
		b.WriteByte('=')
		b.WriteString(e.State)
		b.WriteByte(';')
	}
	return b.String()
}

// glanceQuiet is the least time between two silent pushes of the glance. Apple asks for no more than two or
// three an hour and holds back or drops the rest, so changes are gathered up. Alerts carry the glance too and
// are neither held back nor counted, so the first change after one still goes out at once.
const glanceQuiet = 25 * time.Minute

// sendGlance pushes the list silently to the registered Watch apps.
func (h *Hub) sendGlance(entries []glanceEntry) {
	h.tokenMu.Lock()
	tokens := make([]string, 0, len(h.watchTokens))
	for t := range h.watchTokens {
		tokens = append(tokens, t)
	}
	h.tokenMu.Unlock()
	payload := glancePayload(entries)
	for _, tok := range tokens {
		tok := tok
		go func() {
			if err := h.apnsClient.SendBackground(tok, ".watchkitapp", "ghost-glance", payload); errors.Is(err, apns.ErrTokenInvalid) {
				h.dropDevice(tok)
			} else if err != nil {
				slog.Warn("glance push failed", "err", err, "token_suffix", tok[max(0, len(tok)-8):])
			}
		}()
	}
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
	sentGlance, silentAt := "", time.Time{}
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
				sentGlance = ""
				continue
			}
			live := make(map[string]bool)
			var glance []glanceEntry
			type event struct {
				name string
				ev   attentionEvent
			}
			var events []event
			found, err := discoverTmux()
			if err != nil {
				continue // tmux did not answer: that is not the same as every session being gone
			}
			for _, rec := range mergeDiscovered(h.relayRecords(), found) {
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
				glance = append(glance, glanceEntry{Name: rec.Name, State: screen.State})
				if ev := a.step(screen.State); ev != attentionNone {
					events = append(events, event{rec.Name, ev})
				}
			}
			// the session list comes in no fixed order: sorted, so the same states always make the same list
			sort.Slice(glance, func(i, j int) bool { return glance[i].Name < glance[j].Name })
			key := glanceKey(glance)
			for _, e := range events {
				h.sendAlert(attentionAlert(e.name, e.ev, glancePayload(glance)))
			}
			if len(events) > 0 {
				sentGlance = key
			} else if key != sentGlance && time.Since(silentAt) >= glanceQuiet {
				h.sendGlance(glance)
				sentGlance, silentAt = key, time.Now()
			}
			for name := range seen {
				if !live[name] {
					delete(seen, name)
				}
			}
		}
	}
}
