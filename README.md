# codexp

codexp is a Go proxy for the Agent Client Protocol (ACP). For each eligible turn it scores the task, then chooses a model, reasoning effort and execution pattern from a configurable routing policy. The live conversation and its tools stay in the same `codex-acp` session.

```text
ACP client ── ACP ── codexp ── ACP ── codex-acp ── Codex
                       └── codex exec ── classification, drafts and reviews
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

## Routing a turn

Run `codexp --effort high` to enable multi-model workflows in an ACP client. In the Zed example, add `"--effort", "high"` to `args`. The Fusion effort level controls how much work the router may schedule. Each role can also have its own model reasoning effort.

| Effort | Default decision table |
| --- | --- |
| `standard` (default) | Single model. Routine turns may use an explicitly configured local model. |
| `high` | Single for most turns, Cascade for demanding debugging or implementation, Critique for complex design and implementation. |
| `max` | Includes Critique at a lower design threshold. Simple conversational turns still use Single. |

The classifier scores reasoning, code generation, debugging and tool use. It also estimates relative model strength and identifies model families from the choices advertised by the adapter. Explicit policy metadata takes precedence. Automatic Cascade requires a draft with a known strength below the root. It receives up to 12 KB of the current prompt text and bounded excerpts of recent turns, including assistant replies and tool titles. `--history` accepts 0–8 previous turns and defaults to 3. Use `--classifier-model MODEL` to override the classifier's model. The classifier uses its model's default reasoning effort.

Routing requires an idle session, a supported ACP version, text that does not start with `/`, and adapter-advertised model choices. Images, resources, prompts longer than the classifier excerpt and requests with an idempotency key retain their original prompt blocks and use a single live execution. Slash commands and busy turns pass through. The internal `fast` policy entry is reserved for integrations that can identify a latency-sensitive turn.

### Execution patterns

- **Single** configures the live adapter and forwards the original prompt.
- **Cascade** asks an efficient model for a draft and a read-only judge for a score from 1 to 5. At 3 or higher, the live root receives the draft for adoption. Below 3, it receives a repair request. Both branches use a final live call so the adapter owns the answer and any tool effects. Budget for that call on accepted drafts too.
- **Critique** drafts with the root model in isolation, then runs up to three critics outside its model family in parallel. Each critic sees the current task and draft. The live root revises the answer with its full session context.

Drafting and review run in temporary, read-only Codex sessions with workspace and external tools disabled. The configured `--codex` executable must support the role model IDs passed to it. In particular, cross-family Critique requires accessible models from more than one family. The live adapter receives one prompt, streams its final output over ACP and handles all workspace changes and permission requests. codexp preserves the model and reasoning label at the start of the live reply.

For a reviewed turn, codexp attaches the review to the adapter prompt as an assistant-directed text block. It filters marked blocks and intact review text from ACP user-message echoes and replay. The adapter's own stored model input includes this block. An adapter that rewrites or splits it and drops its metadata may expose review text on replay. The client’s idempotency key and prompt must remain stable across retries. [ACP prompt lifecycle](https://agentclientprotocol.com/protocol/v2/prompt-lifecycle)

### Policy and cache

Pass `--policy path/to/policy.json` to override the embedded defaults. Settings are validated at startup. The first matching rule wins. Supplying `rules` replaces the ordered table and requires an unconditional Single rule for every level, including internal `fast`. Rules can use literal catalog IDs or the selectors in the default table. [Default decision table](internal/policy/default.json)

For example, this policy allows a local model for routine Standard turns. Replace the example IDs with choices your adapter actually advertises.

```json
{
  "version": 1,
  "local_routing": true,
  "models": {
    "my-local-model": {"family": "local", "local": true, "strength": 0.2, "context_window": 32768},
    "my-cloud-model": {"family": "openai", "strength": 0.9}
  },
  "allowlist": {"standard": ["my-local-model", "my-cloud-model"]}
}
```

The allowlist limits automatic model selection. A configured local model requires `local_routing` and Standard effort. Selecting a local execution model still runs classification with the configured classifier. When the adapter reports its context window, codexp caps the displayed size at the smallest known capacity among eligible candidates.

The router keeps a warm root and its workflow when a small change in task score does not justify switching. It uses reported context token counts when available and otherwise estimates history size from observed text. With `prices.input` and `prices.cached` configured for the relevant models in the same currency per million tokens, it uses the incremental input cost of rebuilding the prefix. Otherwise the penalty increases up to `history_scale_bytes` (default 12000). The default TTL is 300 seconds and `switch_threshold` is 0.2. Set it to 0 to disable retention. Cache expiry, completed compaction and confirmed root changes clear the retention preference.

### Timeouts and availability

`--timeout` defaults to 20 seconds for classification and adapter configuration. `--workflow-timeout` defaults to 2 minutes for the draft and review together. If classification fails, codexp prefers the current eligible model. Missing roles and failed reviews fall back to an eligible Single plan. Model health is inferred from observed failures. A failed role or recognized upstream server error opens that model's circuit for one minute. An eligible routed turn with no healthy allowed choice receives an ACP error. Once the live prompt is dispatched, the adapter owns it through completion.

Standard error records the selected rule and models, fallback events, role latency, and the input, cached-input and output token counts reported by the auxiliary processes. Classifier and review calls count toward the signed-in plan's usage. codexp removes `OPENAI_API_KEY` and `CODEX_API_KEY` from the environment of the adapter and auxiliary processes. Use `codex login` before starting the proxy.

The classifier architecture draws on Codex Smart Router, the ACP configuration flow on acp-openai-proxy, and the editor integration on co:op. [Codex Smart Router](https://github.com/giovannimirarchi420/codex-smart-router) · [acp-openai-proxy](https://github.com/jetnet/acp-openai-proxy) · [co:op](https://coop.dryga.com/integrations.html)
