# AI Workflow V3

**Give AI coding agents the exact code context they need — fast, fresh, and verified — without bloating the prompt.**

AI Workflow V3 is a single native Go binary that sits between your repositories and AI coding agents (Claude Code, Cursor, Codex, Windsurf, and others). Instead of dumping whole files into an agent's context window, it finds only the most relevant code, tracks freshness with SHA-256 hashes, verifies changes safely, and remembers verified fixes for future tasks.

- **Single binary, zero runtime dependencies** — works on Windows, macOS, Linux, and WSL (no Python or model server needed).
- **Fast local retrieval** — sub-millisecond warm search on 100k symbols and millisecond incremental indexing.
- **Multi-repo ready** — works in a single Git repo or a non-Git parent folder containing multiple repos.
- **Safe by default** — no shell execution, strict timeouts, bounded outputs, and verifiable run journals.

---

## How It Works

```text
1. setup   -> Discover repos and build a local symbol index
2. brief   -> Route the task and return a small, fresh context packet
3. verify  -> Run checks safely (no shell) and validate the agent handoff
4. memory  -> Save verified fixes so future tasks reuse them
```

---

## Install

**Linux / macOS:**

```sh
curl -fsSL https://raw.githubusercontent.com/Taki7980/Ai-workflow-V3/main/install.sh | sh
```

**Windows (PowerShell):**

```powershell
irm https://raw.githubusercontent.com/Taki7980/Ai-workflow-V3/main/install.ps1 | iex
```

**With Go 1.26+:**

```sh
go install github.com/Taki7980/ai-workflow-v3/cmd/ai-workflow@latest
```

The install scripts verify the downloaded binary against `SHA256SUMS` before installing. You can pin a version with `AI_WORKFLOW_VERSION=X.Y.Z` or pick a folder with `AI_WORKFLOW_INSTALL_DIR`. Release binaries also include GitHub build-provenance attestations:

```sh
gh attestation verify "$(command -v ai-workflow)" --repo Taki7980/Ai-workflow-V3
```

**Update anytime:**

```sh
ai-workflow update
```

This verifies the new release checksum and replaces the binary in place — even while an MCP server is running (restart your agent afterward to pick up the new version).

---

## Quick Start

```bash
cd path/to/your-project

# 1. Discover repos, write config, and build local indexes
ai-workflow setup

# 2. Build a focused context brief for a task
ai-workflow brief "refactor payment retry" --format prompt

# 3. Verify your changes safely (no shell, bounded output, timeouts)
ai-workflow verify --check "go test ./..." --strict

# 4. Save a verified fix so future briefs remember it
ai-workflow memory add --type verified-fix --keywords "payment retry" \
  --summary "retry uses jittered backoff" --file svc/retry.go
```

`brief` supports `--format json` (default), `markdown`, and `prompt`. It reports an `evidence_state` (`sufficient`, `requires_exploration`, or `abstain`) so the agent knows whether it has enough verified context to start editing.

> **Upgrading from an older `symbols-v1` index?** Run `ai-workflow index` once in each workspace to refresh the index format.

---

## Connect to Your AI Agent (MCP)

`ai-workflow mcp` exposes the workflow as native [MCP](https://modelcontextprotocol.io) tools over stdio (`brief`, `context`, `route`, `search`, `memory_search`, `memory_add`, `verify`, `handoff_validate`, `compress`). Keeping the MCP server running also keeps decoded indexes and BM25 structures cached in memory.

**Claude Code:**

```sh
claude mcp add ai-workflow -- ai-workflow --root /path/to/project mcp
```

**Cursor, Codex, Windsurf, and other MCP clients:**

```json
{
  "mcpServers": {
    "ai-workflow": {
      "command": "ai-workflow",
      "args": ["--root", "/path/to/project", "mcp"]
    }
  }
}
```

Keep tool approval enabled for `verify`, since it executes the check commands passed to it.

---

## Common Commands

| Category | Command | What it does |
| --- | --- | --- |
| **Daily loop** | `ai-workflow setup` | Discover repos, initialize `ai-workspace/`, and index code |
| | `ai-workflow brief "<task>"` | Build a bounded, fresh context brief (`--format json\|markdown\|prompt`) |
| | `ai-workflow verify --check "<cmd>"` | Run check commands safely and validate handoff (`--strict`) |
| | `ai-workflow handoff validate` | Check `ai-workspace/handoff/HANDOFF.md` |
| | `ai-workflow memory add\|search\|list\|prune` | Manage verified, file-fresh durable memory |
| | `ai-workflow compress < noisy.log` | Trim noisy command output to a compact budget |
| **Search & Index** | `ai-workflow search "<query>"` | Fast symbol + file-level BM25 search across indexed repos |
| | `ai-workflow context "<task>"` | Build an evidence packet without writing workspace state |
| | `ai-workflow route "<task>"` | Inspect lane, risk, and retrieval-intent routing |
| | `ai-workflow index [--mode auto\|incremental\|full]` | Rebuild or incrementally refresh symbol indexes |
| **Multi-repo & Graph** | `ai-workflow repos list\|refresh\|include\|exclude` | Control which discovered repos are indexed and searched |
| | `ai-workflow graph sync\|status` | Sync optional `code-review-graph` structural data |
| | `ai-workflow scip sync\|status` | Sync optional SCIP symbol reference indexes |
| **Audit & Diagnostics** | `ai-workflow stats [--recommend]` | Summarize run metrics and policy recommendations |
| | `ai-workflow replay <RUN_ID>` | Inspect recorded decision history without re-executing anything |
| | `ai-workflow authorize <RUN_ID> < action.json` | Gate a model-proposed tool action against a run's policy |
| | `ai-workflow doctor --strict` | Check workspace health and configuration |
| | `ai-workflow update` / `version` | Self-update or print the installed version |

---

## What Makes Retrieval Effective

- **Symbol + file-level BM25 with Git recency:** Searches combine symbol matches, whole-file matches, and a recency-decayed Git change-history prior so active files naturally break ties over stale ones.
- **Built-in local semantic ranking & diversity:** Ships with a dependency-free hybrid token + trigram ranker (`builtin-local`) and MMR selection to avoid redundant snippets.
- **Explicit file targeting:** Files named directly in a task are verified for freshness and included even if they contain no extracted symbols.
- **Multi-repository routing:** Works from a non-Git parent directory (for example `RevenueOS/{admin-panel/.git, backend/.git, ai-workspace/}`). Tasks automatically target only the relevant repositories based on edited files, task mentions, and `ai-workspace/config/repository-graph.json`.
- **Co-change hints:** When files are already edited, `brief` and `verify` suggest up to 5 files that historically change together with them in Git history.
- **Optional structural & external providers:** Supports `code-review-graph`, SCIP (`scip-go`, `scip-python`, etc.), and trusted external retrievers configured exclusively in the user-owned provider registry (`providers.json`). Repository config can never inject shell commands or binaries — see [`SECURITY.md`](SECURITY.md).
- **Privacy-preserving traces & run journals:** Mutation briefs (or `--trace`) record redacted traces and hash-chained run journals under `ai-workspace/generated/`, with optional opt-in OTLP export (`AI_WORKFLOW_OTLP_ENDPOINT` + `AI_WORKFLOW_OTLP_ALLOWED_HOSTS`).

---

## Performance

Measured on Windows (`amd64`, Intel Core i3-1125G4) with `go test -run=^$ -bench=. -benchmem`:

| Operation | Latency | Allocations |
| --- | --- | --- |
| Full index build (`BenchmarkIndexFull`) | **5.74 ms/op** | 248 KB, 1,945 allocs |
| Incremental index, no changes (`BenchmarkIndexIncrementalNoChange`) | **1.61 ms/op** | 81 KB, 555 allocs |
| Incremental index, 1 file changed (`BenchmarkIndexIncrementalOneChanged`) | **15.23 ms/op** | 202 KB, 845 allocs |
| 100k-symbol cold BM25 search (`BenchmarkSearch100k/cold`) | **228.04 ms/op** | 104 MB, 366k allocs |
| 100k-symbol warm MCP search (`BenchmarkSearch100k/warm`) | **716 ns/op** | 176 B, 6 allocs |
| 10k-symbol local semantic rank (`BenchmarkBuiltinSemantic10k`) | **18.14 ms/op** | 9.4 KB, 79 allocs |
| MMR diversity selection (`BenchmarkSelectMMR`) | **1.40 ms/op** | 208 KB, 1,239 allocs |

Why it stays fast:
- Dense inverted-index BM25 with zero-allocation byte scanning and an in-memory MRU cache for warm MCP queries.
- Direct `.git` ref reading (`HEAD`, loose refs, `packed-refs`, worktrees) with request-scoped caching to avoid redundant `git` subprocess spawns.
- Parallelized repository discovery, indexing, and `brief` context gathering with deterministic result merging.

---

## Build from Source & Releases

Requires Go 1.26+:

```bash
go test ./...
go build -o bin/ai-workflow ./cmd/ai-workflow
```

Every push to `main` that passes CI automatically publishes the next patch release with cross-compiled binaries (Linux, macOS, Windows × amd64/arm64), `SHA256SUMS`, and build-provenance attestations. Push a `vX.Y.0` tag for a minor or major release.

---

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — system architecture and pipeline design
- [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md) — V2 contract parity and differential testing
- [`docs/MIGRATION_FROM_V2.md`](docs/MIGRATION_FROM_V2.md) — migrating from V2 (including `memory export` / `import`)
- [`SECURITY.md`](SECURITY.md) — trust model, provider sandboxing, and capability gating
- [`CONTRIBUTING.md`](CONTRIBUTING.md) — development guidelines

<details>
<summary>Research basis</summary>

- **Index coverage:** Multi-language symbol extraction (Go AST + regex patterns, optional `treesitter` build tag) inspired by [LocAgent (arXiv:2503.09089)](https://arxiv.org/abs/2503.09089).
- **File-level evidence:** Combining symbol and file-level BM25 follows [Agent Retrieval Bench (arXiv:2607.24882)](https://arxiv.org/abs/2607.24882) and BugLocator (Zhou et al., ICSE 2012).
- **Git history signals:** Co-change hints follow Zimmermann et al. (ICSE 2004) and [arXiv:2502.07067](https://arxiv.org/abs/2502.07067); time-decayed change-frequency weighting follows Sisman & Kak (MSR 2012) and [GrepRAG (arXiv:2601.23254)](https://arxiv.org/html/2601.23254v1).
- **Concise agent feedback:** Bounded context and one-line hints follow [SWE-agent (arXiv:2405.15793)](https://arxiv.org/abs/2405.15793) and [Lost in the Middle (arXiv:2307.03172)](https://arxiv.org/abs/2307.03172).

</details>

## License

MIT
