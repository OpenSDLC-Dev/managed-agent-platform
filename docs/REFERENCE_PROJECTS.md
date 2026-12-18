# Reference projects

Local reference paths are relative to the repository root.

```
https://github.com/anthropics/anthropic-sdk-go, ../../anthropic-sdk-go
https://github.com/anthropics/anthropic-cli, ../../anthropic-cli
https://github.com/anthropics/claude-cookbooks, ../../claude-cookbooks
https://github.com/anthropics/cwc-workshops, ../../cwc-workshops
https://github.com/anthropics/claude-code, ../../claude-code-source
https://github.com/google/adk-go, ../../adk-go
https://github.com/deepseek-ai/deepseek-harness, ../../deepseek-harness
https://github.com/openai/codex, ../../codex
```

## Roles and authority order

For the public Managed Agents wire contract, use these sources in order.

1. Anthropic's public documentation.
2. The Go SDK's request and response types at the tested releases. Its `tools/agenttoolset` supplies the host tools used by `ant beta:worker`.
3. The `ant` CLI source for client defaults, headers, polling and stream handling.
4. A recording from the real CLI for ordering, framing or other behavior the preceding sources leave open. Record unresolved inferences in the [compatibility register](./DIVERGENCES.md).

The gateway's OpenAI surfaces use `openai-go` at the repository pin. For Gemini, consult the `google.golang.org/genai` release named in the register and the REST reference for wire field names. Read the tagged source in the Go module cache.

Consult `adk-go`, `deepseek-harness`, `openai/codex` and the Claude Code snapshot for harness design ideas. Implement independently against the public contracts. The local Claude Code snapshot has no Git remote. Its upstream URL identifies the project.

## Client coverage

The [client matrix](../acceptance/client_compat_test.go) starts at a baseline pair and samples later releases. Keep the baseline when adding a pair. The [client scenario](../acceptance/testdata/client.go) combines [prompt rollback](https://github.com/anthropics/claude-cookbooks/blob/6456e20168a6041444f863c702f8b742497b27a1/managed_agents/CMA_prompt_versioning_and_rollback.ipynb) with [incident triage and cleanup](https://github.com/anthropics/cwc-workshops/tree/2c65d16c6de16f8f24117d539a712ea706b5dee7/ship-your-first-managed-agent).

The [root module](../go.mod) pins the SDK for builds and the [wire differential suite](../acceptance/wire_differential_test.go). Each client pair builds separately. Check registry citations at their recorded tags in the module cache or with `git show <tag>:<path>`.

## Bumping a pin

Run `make sdk-bump-report` when a dependency pin or citation changes. Review each reported transition at its cited tag. If a symbol disappeared, verify its spelling and document the removal beside each affected claim. If an absent symbol returned, remove the stale absence clause and reconsider the claim. Move a `since` or `checked against` stamp only after reading the source at the new tag. A surviving symbol can still change behavior. [Citation grammar](../tools/sdkref/spec.go) · [transition checks](../tools/sdkref/guard_test.go) · [CI workflow](../.github/workflows/sdk-bump.yml)
