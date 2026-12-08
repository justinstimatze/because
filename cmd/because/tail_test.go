package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lastTurnTextForward is the original whole-file implementation, kept as the oracle.
func lastTurnTextForward(path string) string {
	f, _ := os.Open(path)
	defer f.Close()
	var parts []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		isPrompt, texts := turnEntry(sc.Bytes())
		if isPrompt {
			parts = nil
		}
		parts = append(parts, texts...)
	}
	return strings.Join(parts, "\n")
}

func jl(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }

func asst(text string) string {
	return jl(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}})
}
func prompt(text string) string {
	return jl(map[string]any{"type": "user", "message": map[string]any{"content": text}})
}
func toolResult(text string) string {
	return jl(map[string]any{"type": "user", "message": map[string]any{"content": []map[string]any{{"type": "tool_result", "content": text}}}})
}

func TestLastTurnTextMatchesForwardReadOnASmallFixture(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	body := asst("old") + prompt("first") + asst("a1") + toolResult("ok") + asst("a2") + prompt("second") + asst("b1") + toolResult("ok") + asst("b2") + "{torn"
	os.WriteFile(p, []byte(body), 0o644)
	want := lastTurnTextForward(p)
	if want != "b1\nb2" {
		t.Fatalf("oracle gave %q", want)
	}
	got, err := lastTurnText(p)
	if err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	// Tiny windows force the grow-and-retry path and the partial-first-line drop.
	for _, w := range []int64{16, 64, 200} {
		got, _ := lastTurnTextWindow(p, w, 1<<20)
		if got != want {
			t.Fatalf("window %d: got %q want %q", w, got, want)
		}
	}
}

func TestLastTurnTextWithoutAPromptInReachReturnsTheTextInTheCappedWindow(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	os.WriteFile(p, []byte(prompt("p")+asst("early")+strings.Repeat(asst("filler"), 50)+asst("late")), 0o644)
	got, _ := lastTurnTextWindow(p, 100, 400)
	if !strings.HasSuffix(got, "late") || strings.Contains(got, "early") {
		t.Fatalf("got %q", got)
	}
}

func TestLastTurnTextOnAHalfGigabyteTranscriptFinishesUnderASecond(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a large file")
	}
	p := filepath.Join(t.TempDir(), "big.jsonl")
	f, _ := os.Create(p)
	w := bufio.NewWriterSize(f, 1<<20)
	w.WriteString(prompt("old prompt") + asst("OLD TURN"))
	filler := toolResult(strings.Repeat("x", 1<<20))
	for i := 0; i < 400; i++ {
		w.WriteString(filler)
	}
	w.WriteString(prompt("latest") + toolResult(strings.Repeat("y", 1<<20)) + asst("the last reply"))
	w.Flush()
	f.Close()
	start := time.Now()
	got, err := lastTurnText(p)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
	if err != nil || got != "the last reply" {
		t.Fatalf("got %q, %v", got, err)
	}
}
