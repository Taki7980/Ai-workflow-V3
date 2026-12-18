# Retrieval benchmark

This directory contains small, deterministic evaluation fixtures for AI Workflow V3 retrieval.

The initial fixture is intentionally **not** a claim of state-of-the-art quality. It freezes the current lexical baseline so later PRs can prove that MMR, structural retrieval, semantic retrieval, or context selection improve useful evidence without silently increasing context cost.

## Metrics

- **Recall@1 / Recall@K** — fraction of required files retrieved.
- **MRR** — reciprocal rank of the first required file.
- **File precision / F1** — relevance of the deduplicated file set.
- **Context yield** — estimated relevant-file tokens divided by total retrieved-file tokens.
- **Average retrieved tokens** — estimated context cost for positive cases.
- **No-gold false-positive rate** — fraction of no-gold/counterfactual queries that still retrieve files.

The fixture task labels follow repository-retrieval patterns used in 2026 evaluation work: `code2test`, `comment2context`, `trace2code`, and explicit no-gold/counterfactual controls.

Run:

```bash
go run ./cmd/retrieval-bench --fixture benchmarks/retrieval/baseline.json
```

Enforce the frozen baseline thresholds:

```bash
go run ./cmd/retrieval-bench --fixture benchmarks/retrieval/baseline.json --enforce
```

Evaluate the deterministic MMR selector against the raw lexical candidate set:

```bash
go run ./cmd/retrieval-bench --fixture benchmarks/retrieval/selector.json --enforce
```

Selector fixtures report the selected metrics in `metrics` and retain the pre-selection lexical metrics in `raw_metrics`. The gate requires no Recall@K or MRR regression, at least 0.10 absolute context-yield improvement, and selected context cost at no more than 75% of the raw candidate cost for the bundled selector fixture.

Both fixtures require abstention on the two negative queries, including the frontend request against a backend repository. These are retrieval checks, not measurements of generated answers.

## Benchmark policy

1. Do not change a threshold just to make a PR green.
2. If a fixture is wrong, explain the correction in the PR.
3. Retrieval PRs must include before/after metrics.
4. Context-cost increases require a measured quality benefit.
5. Heavy public benchmarks may be run outside normal CI, but a deterministic smoke fixture stays in CI.
