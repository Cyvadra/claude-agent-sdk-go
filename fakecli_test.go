package claude

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// fakeCLIEnv selects fake-CLI mode when the test binary re-executes itself as
// the Claude CLI. Its value picks the behavior:
//
//	"normal"            answer control requests with success; answer each user
//	                    turn with an assistant message and a result
//	"exit_on_interrupt" exit without replying when an interrupt arrives
//	"ignore_stdin"      answer initialize, then stop reading stdin entirely
const fakeCLIEnv = "CLAUDE_SDK_GO_FAKE_CLI"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeCLIEnv); mode != "" {
		runFakeCLI(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeCLIOptions returns options that run this test binary as the CLI.
func fakeCLIOptions(t *testing.T, mode string) *types.ClaudeAgentOptions {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return types.NewClaudeAgentOptions().
		WithCLIPath(exe).
		WithEnv(map[string]string{fakeCLIEnv: mode})
}

func runFakeCLI(mode string) {
	out := bufio.NewWriter(os.Stdout)
	emit := func(v interface{}) {
		data, _ := json.Marshal(v)
		_, _ = out.Write(append(data, '\n'))
		_ = out.Flush()
	}

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1024*1024), 10*1024*1024)
	for in.Scan() {
		var msg map[string]interface{}
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "control_request":
			req, _ := msg["request"].(map[string]interface{})
			subtype, _ := req["subtype"].(string)
			if subtype == "interrupt" && mode == "exit_on_interrupt" {
				return
			}
			emit(map[string]interface{}{
				"type": "control_response",
				"response": map[string]interface{}{
					"subtype":    "success",
					"request_id": msg["request_id"],
					"response":   map[string]interface{}{},
				},
			})
			if subtype == "initialize" && mode == "ignore_stdin" {
				time.Sleep(time.Hour) // never read stdin again
			}
		case "user":
			emit(map[string]interface{}{
				"type":    "assistant",
				"message": map[string]interface{}{"role": "assistant", "model": "fake", "content": []interface{}{map[string]interface{}{"type": "text", "text": "ok"}}},
			})
			emit(map[string]interface{}{
				"type": "result", "subtype": "success", "duration_ms": 1, "duration_api_ms": 1,
				"is_error": false, "num_turns": 1, "session_id": fmt.Sprint(msg["session_id"]),
			})
		}
	}
}
