package relay

import (
	"errors"
	"testing"
)

const askA = "Bash command\n\n  npm test\n\nDo you want to proceed?\n ❯ 1. Yes\n   2. No\n"

func TestPromptIDNamesTheQuestion(t *testing.T) {
	id := func(s string) string {
		t.Helper()
		screen := parseScreen(s)
		if screen.State != StateWaiting || screen.Prompt == "" {
			t.Fatalf("not a question: %+v", screen)
		}
		return screen.Prompt
	}
	a := id(askA)
	if b := id("Bash command\n\n  npm test\n\nDo you want to proceed?\n   1. Yes\n ❯ 2. No\n   3. Maybe\n"); b == a {
		t.Error("another option is another question")
	}
	if b := id("Bash command\n\n  npm test\n\nDo you want to proceed?\n ❯ 1. Yes\n   2. No\n\n"); b != a {
		t.Error("empty lines count")
	}
	if b := id("Bash command\n\n  rm -rf build\n\nDo you want to proceed?\n ❯ 1. Yes\n   2. No\n"); b == a {
		t.Error("the same question about another command has the same id")
	}
	three := "Proceed?\n ❯ 1. Yes\n   2. Always\n   3. No\n"
	moved := "Proceed?\n   1. Yes\n ❯ 2. Always\n   3. No\n"
	if id(three) != id(moved) {
		t.Error("moving the cursor made it another question")
	}
	if s := parseScreen("$ ls\nfile\n$\n"); s.Prompt != "" {
		t.Errorf("a prompt with no question: %+v", s)
	}
}

func TestAKeyOnlyAnswersTheQuestionThatWasSeen(t *testing.T) {
	ctx := privateTmux(t)
	ask := func(name, command string) {
		t.Helper()
		if out, err := tmuxCommand(ctx, "new-session", "-d", "-s", name, command).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	ask("q", `printf 'Run one?\n ❯ 1. Yes\n   2. No\n'; read x; clear; printf 'Run two?\n ❯ 1. Yes\n   2. No\n'; cat`)
	h := NewHub(nil)
	var first Screen
	eventually(t, "the first question", func() bool { first, _ = h.captureStyledNow("q", 300); return first.State == StateWaiting })
	if now, _ := h.captureStyledNow("q", 0); now.Prompt != first.Prompt {
		t.Error("the id depends on the scrollback asked for")
	}
	if err := h.SendKeyFor("q", "enter", "", true); !errors.Is(err, errPromptChanged) {
		t.Errorf("a key for no question answered one: %v", err)
	}
	if err := h.SendKeyFor("q", "enter", first.Prompt, false); err != nil {
		t.Fatal(err)
	}
	var second Screen
	eventually(t, "the second question", func() bool {
		second, _ = h.captureStyledNow("q", 0)
		return second.State == StateWaiting && second.Prompt != first.Prompt
	})
	if err := h.SendKeyFor("q", "enter", first.Prompt, false); !errors.Is(err, errPromptChanged) {
		t.Errorf("the first answer went to the second question: %v", err)
	}
	if err := h.SendKeyFor("q", "y", second.Prompt, false); err != nil {
		t.Error(err)
	}
	if err := h.SendKeyFor("q", "y", "", false); err != nil { // an older client says nothing of what it saw
		t.Error(err)
	}
}
