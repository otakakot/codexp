# codexp

codexp is a Go proxy for the Agent Client Protocol (ACP). For eligible prompts, an LLM in a separate Codex session assesses the task's difficulty and selects a model and reasoning level from the options available to the conversation. The conversation stays in the same `codex-acp` session.

```text
ACP client ── ACP ── codexp ── ACP ── codex-acp ── Codex
                       └── codex exec ── model selection
```

## Setup

You need Go 1.26 or later, the Codex CLI, and `codex-acp`. The module specifies Go toolchain 1.27.5; the Go command may download it automatically. The npm distribution also requires Node.js. [codex-acp installation](https://github.com/agentclientprotocol/codex-acp)

From the repository root, run:

```sh
go install .
npm install -g @agentclientprotocol/codex-acp
codex login
```

Go installs `codexp` in the directory printed by `go env GOBIN`. If that output is empty, use the `bin` directory under the first path printed by `go env GOPATH` (typically `$HOME/go/bin`).

Register `codexp` as a custom agent in an ACP client that supports launching local agents over standard input and output. Use the absolute path to the installed binary.

### Zed configuration example

Add the `CodexP` entry under `agent_servers` in your Zed settings. Then select **CodexP** when starting a new thread in the Agent Panel. [Zed custom agent documentation](https://zed.dev/docs/ai/external-agents#custom-agents)

```json
{
  "agent_servers": {
    "CodexP": {
      "type": "custom",
      "command": "/absolute/path/to/go/bin/codexp",
      "args": [
        "--adapter", "/absolute/path/to/codex-acp",
        "--codex", "/absolute/path/to/codex"
      ]
    }
  }
}
```

If Node.js is unavailable on the client's `PATH`, pass the absolute path to the Node.js executable as `--adapter` and append `"--", "/absolute/path/to/codex-acp"` to the argument list.

## Model selection

- Use `--classifier-model MODEL` to select a classifier available on your plan. Codex uses its default model when you omit this flag.
- Routing requires an idle session, text that does not start with `/`, a supported ACP protocol version, and advertised model choices. Other prompts are forwarded without classification.
- The default timeout for classification and configuration changes is `--timeout 20s`. If classification fails or the selected model is unavailable, codexp forwards the original prompt once using the adapter's current settings.
- codexp sends a `CodexP · Model: … · Reasoning: …` line at the start of the live reply for each idle-session text turn with known settings, including fallback to the adapter's current settings. The line includes the reasoning level when the adapter reports it. If a configuration write is still awaiting confirmation at timeout, codexp forwards the prompt without a model label and pauses automatic selection for that session until the settings are confirmed.
- Use `--history 0` to give the classifier only the current prompt. The flag accepts values from 0 to 8 and defaults to 3. The classifier receives up to the first 12 KB of the current prompt text and the first 2 KB of each retained recent user message in the same session. Image and resource ACP blocks pass through to the original Codex session.
- Classification runs in an ephemeral Codex session with tools disabled and a temporary working directory. When you sign in with ChatGPT, both classification and execution count toward your plan's usage allowance. codexp logs model selections to standard error and omits prompt text.
- codexp removes `OPENAI_API_KEY` and `CODEX_API_KEY` from the environment of both the classifier and adapter. Sign in with `codex login` before use.

## Protocol support

codexp supports model and reasoning level settings in ACP v1 and v2. It forwards permission requests and response streams between the adapter and the ACP client. This release implements per-turn model selection. Draft evaluation and parallel review for the same prompt remain unimplemented.

The classifier architecture draws on Codex Smart Router, the ACP configuration flow on acp-openai-proxy, and the editor integration on co:op. [Codex Smart Router](https://github.com/giovannimirarchi420/codex-smart-router) · [acp-openai-proxy](https://github.com/jetnet/acp-openai-proxy) · [co:op](https://coop.dryga.com/integrations.html)
