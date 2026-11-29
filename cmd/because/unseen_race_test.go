package main

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"
)

// Parallel tool calls fire their PostToolUse hooks at the same moment, so two
// processes can both read the seen file before either appends. One session
// must still see a row once.
func TestParallelHooksInOneSessionInjectOnce(t *testing.T) {
	setup(t, sample)
	in, _ := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": "race", "tool_name": "Bash",
		"tool_input":    map[string]any{"command": "gh run view 1 --log-failed"},
		"tool_response": map[string]any{"stdout": "HTTP 403: Dependabot alerts are disabled for this repository."},
	})
	const n = 16
	var wg sync.WaitGroup
	outs := make([]string, n)
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var out bytes.Buffer
			_ = runHook(bytes.NewReader(in), &out, today)
			outs[i] = out.String()
		}()
	}
	close(start)
	wg.Wait()
	shown := 0
	for _, o := range outs {
		if o != "" {
			shown++
		}
	}
	if shown != 1 {
		t.Fatalf("%d of %d parallel hooks injected the row, want 1", shown, n)
	}
}
