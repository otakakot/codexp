package classifier

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Usage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	Reported          bool  `json:"-"`
}

// readUsage discards transcripts as they arrive. In particular a large draft
// event must not stop the reader before the small turn.completed event.
func readUsage(output io.Reader) Usage {
	reader := bufio.NewReader(output)
	var total Usage
	for {
		line, partial, err := reader.ReadLine()
		if err != nil {
			return total
		}
		if partial {
			for partial && err == nil {
				_, partial, err = reader.ReadLine()
			}
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Usage *Usage `json:"usage"`
		}
		if json.Unmarshal(line, &event) == nil && event.Type == "turn.completed" && event.Usage != nil {
			total.Reported = true
			total.InputTokens += event.Usage.InputTokens
			total.CachedInputTokens += event.Usage.CachedInputTokens
			total.OutputTokens += event.Usage.OutputTokens
		}
	}
}

// RunIsolated invokes a one-shot, read-only Codex session outside the live
// workspace. Only its schema-constrained final message reaches the caller.
func RunIsolated(ctx context.Context, executable, model, effort, instruction string, schema []byte) ([]byte, Usage, error) {
	dir, err := os.MkdirTemp("", "codexp-role-")
	if err != nil {
		return nil, Usage{}, err
	}
	defer os.RemoveAll(dir)
	schemaPath := filepath.Join(dir, "response.schema.json")
	if err := os.WriteFile(schemaPath, schema, 0600); err != nil {
		return nil, Usage{}, err
	}
	outputPath := filepath.Join(dir, "response.json")
	args := []string{
		"--ask-for-approval", "never", "exec", "--ephemeral", "--ignore-user-config",
		"--skip-git-repo-check", "--cd", dir, "--sandbox", "read-only",
		"--disable", "shell_tool", "--disable", "apps", "--disable", "plugins",
		"--disable", "multi_agent", "--disable", "multi_agent_v2", "--disable", "memories",
		"--disable", "unified_exec", "--disable", "hooks", "--disable", "computer_use",
		"--disable", "browser_use", "--disable", "in_app_browser", "--disable", "image_generation",
		"--disable", "view_image", "--enable", "skip_host_skill_discovery",
		"-c", `web_search="disabled"`,
		"--json", "--output-schema", schemaPath, "--output-last-message", outputPath,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(effort))
	}
	cmd := exec.CommandContext(ctx, executable, append(args, "-")...)
	cmd.WaitDelay = time.Second
	cmd.Env = SubscriptionEnv(os.Environ())
	cmd.Stdin = strings.NewReader(instruction)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, Usage{}, err
	}
	if err := cmd.Start(); err != nil {
		return nil, Usage{}, err
	}
	// Killing the child on cancellation can leave a descendant holding stdout.
	stopRead := context.AfterFunc(ctx, func() { stdout.Close() })
	usage := readUsage(stdout)
	stopRead()
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, usage, ctx.Err()
		}
		return nil, usage, fmt.Errorf("codex exec: %w", err)
	}
	f, err := os.Open(outputPath)
	if err != nil {
		return nil, usage, errors.New("missing final role output")
	}
	defer f.Close()
	const limit = 64 * 1024
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(data) > limit {
		return nil, usage, errors.New("final role output exceeds 64 KiB")
	}
	return data, usage, err
}
