# AI Workflow V3

AI Workflow V3 builds a local code index, selects evidence for coding agents, runs verification commands and records useful fixes. On the [bundled selector benchmark](#retrieval-and-quality-benchmarks), it cut estimated retrieval context by **51.7%** while keeping Recall@5 at 100%.

- **One tiny app, nothing extra to install** — a single program for Windows, macOS, Linux, and WSL (no Python, Node, or AI server needed).
- **Near-instant speed** — checks an unchanged project in ~1.6 ms and searches 100,000 code items in under a thousandth of a millisecond when kept open in memory.
- **Works with one or many projects** — handles a single repository or a parent folder containing several repositories.
- **Safe by design** — runs checks without a shell, stops runaway commands with timeouts, trims noisy logs, and keeps a verifiable record of every run.

---

## How It Works

```text
1. setup   -> Scan your folders and build a fast local map of your code
2. brief   -> Pick the right project(s) and hand your AI a small, fresh cheat sheet
3. verify  -> Run tests safely and check the final summary
4. memory  -> Save proven fixes so the AI remembers them next time
```

In plain terms:
1. **`setup`** builds a table of contents of your files and functions, along with a digital fingerprint (SHA-256 hash) for each file so it always knows if anything changed.
2. **`brief`** runs when you start a task — it searches your map, keywords, Git history, and saved notes **all at the same time**, removes duplicates, checks file fingerprints for freshness, and hands the AI a clean, bite-sized summary.
3. **`verify`** runs your tests safely with timeouts and trims long logs so errors are easy to read.
4. **`memory`** stores solutions tied to specific file fingerprints — if a file changes later, the tool knows the old note may no longer apply.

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

The installers automatically verify the download checksum (`SHA256SUMS`) before installing. You can pick a specific version with `AI_WORKFLOW_VERSION=X.Y.Z` or choose an install folder with `AI_WORKFLOW_INSTALL_DIR`. Release downloads also include GitHub build-provenance proof:

```sh
gh attestation verify "$(command -v ai-workflow)" --repo Taki7980/Ai-workflow-V3
```

**Update anytime:**

```sh
ai-workflow update
```

This downloads the latest release, checks its signature, and swaps the file in place — even if your AI editor is currently running it (just restart your editor afterward to use the new version).

---

## Quick Start

```bash
cd path/to/your-project

# 1. Scan your project folders and build the local map
ai-workflow setup

# 2. Build a focused cheat sheet for a task
ai-workflow brief "refactor payment retry" --format prompt

# 3. Run your tests safely (no shell, strict timeouts, trimmed output)
ai-workflow verify --check "go test ./..." --strict

# 4. Save a fix that worked so future tasks remember it
ai-workflow memory add --type verified-fix --keywords "payment retry" \
  --summary "retry uses jittered backoff" --file svc/retry.go
```

`brief` supports `--format json` (default), `markdown`, and `prompt`. It also tells the AI how confident the results are via `evidence_state`:
- `sufficient` — enough verified code was found to start working.
- `requires_exploration` — some clues were found, so the AI should inspect a bit more.
- `abstain` — not enough proof was found (better to ask or search than guess).

> **Upgrading from an older `symbols-v1` index?** Run `ai-workflow index` once in each workspace to refresh the map format.

---

## Connect to Your AI Agent (MCP)

Running `ai-workflow mcp` lets your AI editor call these tools directly (`brief`, `context`, `route`, `search`, `memory_search`, `memory_add`, `verify`, `handoff_validate`, `compress`). Keeping MCP running in the background also keeps the code map in memory, making repeated searches practically instant.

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

Keep tool approval turned on for `verify`, since it runs the test/check commands you pass to it.

---

## Common Commands

`brief` and `context` emit single-line JSON by default. Add `--pretty` for indented JSON with the same fields. MCP already compacts JSON responses.

| Category | Command | What it does (in plain English) |
| --- | --- | --- |
| **Daily flow** | `ai-workflow setup` | Find your code folders, create `ai-workspace/`, and map your code |
| | `ai-workflow brief "<task>"` | Build a small, up-to-date cheat sheet for a task (`--format json\|markdown\|prompt`) |
| | `ai-workflow verify --check "<cmd>"` | Run checks safely and validate the final handoff (`--strict`) |
| | `ai-workflow handoff validate` | Check that `ai-workspace/handoff/HANDOFF.md` is complete |
| | `ai-workflow memory add\|search\|list\|prune` | Save, search, list, or clean up verified notes tied to files |
| | `ai-workflow compress < noisy.log` | Shrink huge terminal logs down to the key lines |
| **Search & Map** | `ai-workflow search "<query>"` | Quickly search across function names and file contents |
| | `ai-workflow context "<task>"` | Preview the cheat sheet without saving any run files |
| | `ai-workflow route "<task>"` | See which project(s), risk level, and strategy a task would pick |
| | `ai-workflow index [--mode auto\|incremental\|full]` | Refresh the local code map (only changed files by default) |
| **Multi-project** | `ai-workflow repos list\|refresh\|include\|exclude` | Choose which code repositories are included or skipped |
| | `ai-workflow graph sync\|status` | Sync optional `code-review-graph` structure data |
| | `ai-workflow scip sync\|status` | Sync optional SCIP symbol reference data |
| **Health & Logs** | `ai-workflow stats [--recommend]` | View speed/usage stats and policy suggestions |
| | `ai-workflow replay <RUN_ID>` | Review what happened in a past run without re-running anything |
| | `ai-workflow authorize <RUN_ID> < action.json` | Check if a proposed tool action is allowed by the run's rules |
| | `ai-workflow doctor --strict` | Check your workspace setup for problems |
| | `ai-workflow update` / `version` | Update to the newest release or print the current version |

---

## Why It Finds Better Code (Not Just Random Matches)

- **Prefers active files:** Searches both function names and whole files, boosting files that were edited recently in Git instead of dead or old files.
- **Understands near-matches without heavy AI models:** Uses a built-in local ranker so slightly different wording still finds the right code, and filters out duplicate snippets so the AI sees variety.
- **Never ignores files you explicitly name:** If your prompt mentions a specific file, it verifies that file is up to date and includes it — even if it only contains settings or constants with no functions.
- **Keeps multi-project folders clean:** If you work from a parent folder containing several repos (like `RevenueOS/{admin-panel/.git, backend/.git, ai-workspace/}`), tasks automatically focus only on the relevant repo(s) so unrelated code doesn't leak in.
- **Spots partner files automatically:** When files are already edited, `brief` and `verify` suggest up to 5 other files that usually get changed alongside them in Git history.
- **Skips build junk:** Text searches automatically ignore generated folders (`dist`, `build`, `venv`, `__pycache__`, etc.).
- **Safe optional add-ons:** Supports `code-review-graph`, SCIP (`scip-go`, `scip-python`, etc.), and external tools configured only in your user-owned `providers.json`. Project files can never inject shell commands — see [`SECURITY.md`](SECURITY.md).
- **Private, tamper-evident logs:** Saves redacted traces and hash-chained run logs in `ai-workspace/generated/` (with optional opt-in OTLP export via `AI_WORKFLOW_OTLP_ENDPOINT` + `AI_WORKFLOW_OTLP_ALLOWED_HOSTS`).

---

## Retrieval and quality benchmarks

Measured against revision `f05ce66`. All 23 Go packages with tests passed. Both [retrieval fixtures](benchmarks/README.md) passed with seven positive queries and two negative controls each.

| Metric | Lexical fixture | Selector fixture before selection | Same fixture after selection |
|---|---:|---:|---:|
| Average estimated retrieval tokens | 1,900 | 1,593 | 770 |
| Recall@1 | 100% | 92.9% | 92.9% |
| Recall@5 | 100% | 100% | 100% |
| Mean reciprocal rank | 1.00 | 1.00 | 1.00 |
| File precision@5 | 49.3% | 31.4% | 57.1% |
| Relevant share of retrieved tokens | 50.2% | 28.4% | 52.7% |
| False positives on negative controls | 0/2 | 0/2 | 0/2 |

The last two columns compare the same candidate set. These estimates cover retrieved files only. Provider instructions, tools, conversation history and generated answers add to total usage.

```sh
go test ./...
go run ./cmd/retrieval-bench --fixture benchmarks/retrieval/baseline.json --enforce
go run ./cmd/retrieval-bench --fixture benchmarks/retrieval/selector.json --enforce
```

### CLI JSON token savings

`brief` and `context` now emit compact JSON by default. Use `--pretty` to restore indentation. The table sums output tokens across eight requests per command against public Go standard library code, counted locally with `o200k_base`.

| Command | Indented | Compact | Reduction |
|---|---:|---:|---:|
| `context` | 19,387 | 15,046 | 22.4% |
| `brief` | 21,424 | 16,702 | 22.0% |

The requests targeted `Cut`, `Contains`, `Trim` and `Split` in `strings`, plus `Equal`, `Grow`, `Index` and `Delete` in `slices`. Parsed context responses matched exactly. Separate brief runs differed only in run IDs, trace and journal metadata. MCP already compacted JSON. These figures cover CLI output only and do not measure provider billing or answer accuracy.

### What changed

- Explicit symbol requests need an exact name in fresh local evidence. A mention alone cannot establish where a symbol is defined. Historical memory cannot establish sufficiency by itself.
- Searches respect explicit frontend and backend scope. Selection reserves room for required evidence before ranking optional matches.
- Memory search removes duplicates before applying limits. MCP filters stale entries and compacts JSON. One sample shrank from 3,576 to 2,706 bytes with the same fields.
- Handoffs carry the goal, changed files, evidence status and brief location. Long test failures retain a diagnostic excerpt even when the error is in the middle.

In a local check of 17 real names and 17 invented variants, the evidence gate accepted all real names in both runs. Incorrect approvals fell from 17 to zero. This measures retrieval decisions. The live tests below found no measurable reduction in invented answers.

### Live public-code experiments

These small, single-run comparisons used local CLI settings. The provider profiles and benchmark harnesses are separate from this repository. Counts include cache reads once. Each arrow compares the original and experimental conditions within one row.

| Experiment | Provider | Tokens before → after | Correct before → after |
|---|---|---:|---:|
| Go API questions, updated retrieval, total tokens | Codex | 41,700 → 41,720 | 24/24 → 24/24 |
| Same comparison | Gemini via Antigravity | 60,110 → 60,337 | 23/24 → 23/24 |
| Go API questions, two requests combined into one, input tokens | Codex | 41,662 → 21,225 | 24/24 → 24/24 |
| Same comparison | Gemini | 58,607 → 29,719 | 23/24 → 24/24 |
| Python runtime predictions, focused source and fewer tools, input tokens | Codex | 48,386 → 37,642 | 12/12 → 12/12 |
| Python runtime predictions, focused source only, input tokens | Gemini | 98,363 → 88,594 | 12/12 → 12/12 |
| CPython repairs, fewer tools, input tokens | Codex | 38,979 → 34,335 | 31/31 → 31/31 |
| CPython repairs, comments and docstrings removed, input tokens | Gemini | 87,769 → 87,551 | 31/31 → 20 verified, 11 unrun |

Both providers invented zero APIs in both retrieval runs. Gemini missed one real API each time. Codex also answered 18/18 URL, path and regex questions correctly in both configurations.

The repair experiment injected one regression each into CPython 3.14.10's `unwrap`, `indent` and `filterfalse`. The broken functions passed 12/31 checks. Only patches matching the reference syntax tree were executed. Gemini's shortened `indent` prompt produced a different patch, so its behavior remains unknown and the change was rejected. Codex saved 11.9% with apps, subagents and shell tools disabled for self-contained prompts. Repository work may need those tools.

Claude had no available authenticated quota and OpenCode timed out. Neither has a score. These experiments do not establish production accuracy or savings on multi-file work.

---

## Historical speed and memory benchmarks

The earlier performance tests below were measured on an everyday Windows laptop (`amd64`, 11th Gen Intel Core i3-1125G4 @ 2.00GHz) using `go test -run=^$ -bench=. -benchmem`:

### Speed & Memory Comparison

| What it is doing | Before | After | Improvement |
| --- | --- | --- | --- |
| **Full map build** (`BenchmarkIndexFull-8`) | **1,287.38 ms** (~1.29 s)<br>478 KB, 3,366 allocs | **5.74 ms**<br>248 KB, 1,945 allocs | **~224× faster** |
| **Re-check when nothing changed** (`BenchmarkIndexIncrementalNoChange-8`) | **246.76 ms** (~0.25 s)<br>453 KB, 2,284 allocs | **1.61 ms**<br>81 KB, 555 allocs | **~153× faster** (76% fewer allocs) |
| **Update when 1 file changed** (`BenchmarkIndexIncrementalOneChanged-8`) | **399.46 ms** (~0.40 s)<br>428 KB, 2,289 allocs | **15.23 ms**<br>202 KB, 845 allocs | **~26× faster** |
| **Search 100,000 items (first time / cold)** (`BenchmarkSearch100k/cold-8`) | **1,418.75 ms** (~1.42 s)<br>167.80 MB, 1,125,823 allocs | **228.04 ms**<br>104.28 MB, 366,003 allocs | **~6.2× faster** (67% fewer allocs) |
| **Search 100,000 items (cached in MCP / warm)** (`BenchmarkSearch100k/warm-8`) | **2.81 ms**<br>1.61 MB, 12 allocs | **716.4 ns** (0.0007 ms)<br>176 B, 6 allocs | **~3,927× faster** (99.99% less memory) |

Additional measurements added after optimization:
- **Complete `brief` build (`BenchmarkBriefBuild-8`):** **135.04 ms/op** (`991 KB`, `7,413 allocs`)
- **Warm 100k search returning hits (`BenchmarkSearch100k/warm_hits-8`):** **39.48 ms/op** (`25.1 MB`, `269 allocs`)
- **Local meaning-based ranking of 10k items (`BenchmarkBuiltinSemantic10k-8`):** **18.14 ms/op** (`9.4 KB`, `79 allocs`)
- **Duplicate removal / diversity filter (`BenchmarkSelectMMR-8`):** **1.40 ms/op** (`208 KB`, `1,239 allocs`)

### Full Test Suite Runtime (`go test ./...`)

| Scope | Before | After |
| --- | --- | --- |
| **Entire test suite (`go test ./...`)** | **2m 59s** | **1m 22s** |
| `internal/brief` (cheat-sheet builder) | 93.85s | 39.66s |
| `internal/structural` (graph & SCIP checks) | 76.54s | 42.04s |
| `internal/cli` (command-line tests) | 64.73s | 25.01s |
| `internal/workspace` (repo & Git checks) | 29.41s | 7.78s |
| `internal/indexer` (code mapping & search) | 20.62s | 9.34s |

### Why It Is So Fast
- **Skips slow repeated `git` commands:** Reads `.git` branch/commit files directly and caches results during a command instead of launching external `git` processes over and over.
- **Keeps maps warm in memory:** MCP mode caches up to 8 repository setups in memory so repeated searches don't reload files from disk.
- **Does multiple steps at once:** Scans repositories, reads Git history, searches indexes, checks saved memories, and validates freshness concurrently.
- **Compact data instead of heavy text scanning:** Uses compact integer lookup tables, reusable scratch memory, and direct byte scanning instead of building thousands of temporary strings and regexes.

---

## Build from Source & Releases

Requires Go 1.26+:

```bash
go test ./...
go build -o bin/ai-workflow ./cmd/ai-workflow
```

Every push to `main` that passes CI automatically publishes the next patch release with binaries for Linux, macOS, and Windows (`amd64` / `arm64`), `SHA256SUMS`, and build-provenance attestations. Push a `vX.Y.0` tag for a minor or major release.

---

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — system design and package layout
- [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md) — V2 compatibility guarantees and testing
- [`docs/MIGRATION_FROM_V2.md`](docs/MIGRATION_FROM_V2.md) — upgrading from V2 (including `memory export` / `import`)
- [`SECURITY.md`](SECURITY.md) — trust model, sandboxing, and safety rules
- [`CONTRIBUTING.md`](CONTRIBUTING.md) — how to contribute

<details>
<summary>Research basis</summary>

- **Index coverage:** Multi-language symbol extraction (Go AST + regex patterns, optional `treesitter` build tag) inspired by [LocAgent (arXiv:2503.09089)](https://arxiv.org/abs/2503.09089).
- **File-level evidence:** Combining symbol and file-level BM25 follows [Agent Retrieval Bench (arXiv:2607.24882)](https://arxiv.org/abs/2607.24882) and BugLocator (Zhou et al., ICSE 2012).
- **Git history signals:** Co-change hints follow Zimmermann et al. (ICSE 2004) and [arXiv:2502.07067](https://arxiv.org/abs/2502.07067); time-decayed change-frequency weighting follows Sisman & Kak (MSR 2012) and [GrepRAG (arXiv:2601.23254)](https://arxiv.org/html/2601.23254v1).
- **Concise agent feedback:** Bounded context and one-line hints follow [SWE-agent (arXiv:2405.15793)](https://arxiv.org/abs/2405.15793) and [Lost in the Middle (arXiv:2307.03172)](https://arxiv.org/abs/2307.03172).

</details>

## License

MIT
