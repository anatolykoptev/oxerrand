# Golden-set research eval

`cmd/eval` replays `cmd/eval/golden.jsonl` (20 timeless queries, 3 rubric points each) against a
go-search REST bridge (`POST /api/tools/research`), has a judge decide which rubric points each answer
conveys, and gates on **point coverage** against a ratchet. Run it with `make eval` against your own REST bridge.

## What is gated

- **point coverage** = covered points / total points over judged cases. FETCH_ERROR cases (the engine
  failed to answer) count with every point uncovered; JUDGE_ERROR cases are excluded.
- The gate **FAILs** (exit 1) when `point_coverage < baseline - tolerance`, both from
  `cmd/eval/baseline.json`.
- The run is **INCONCLUSIVE** (exit 3, distinct message, not a quality failure) when more than 20% of
  the cases that reached the judge ended as JUDGE_ERROR, or when nothing was measurable.
- The count of cases that covered all 3 points is printed and written to the report as
  `all_points_cases`. It is informational and never gated.

## Judge robustness

A verdict is valid only if `covered` and `missing` are disjoint and together name every expected point
exactly once (case, whitespace and `1.` list numbering are normalised). `{}`, a dropped point, an
invented point or a duplicate is an invalid verdict, never a pass. A judge string that matches no point
exactly is mapped onto one only if exactly one point has word-overlap (Jaccard) similarity >= 0.6 with
it and that point is not already claimed; anything ambiguous stays invalid. The retry after an invalid
verdict carries a corrective prompt listing what was wrong and the exact expected strings. Each case gets up to 3 judge
attempts (backoff 2 s, 4 s) on timeout, 429, 5xx, empty completion or invalid verdict; per-call timeout
is 120 s. The go-engine LLM client retries 429/5xx on its own inside each attempt. After the last
attempt the case is JUDGE_ERROR.

## Report artifact (`--output`)

Run level: `point_coverage`, `covered_points`, `total_points`, `baseline`, `tolerance`, `floor`,
`judge_error_rate`, `judge_errors`, `fetch_errors`, `all_points_cases`, `gate`, `reason`.
Per case: `query`, `status` (JUDGED / JUDGE_ERROR / FETCH_ERROR), `answer` (first 4 KB),
`source_urls`, `judge_raw` (last attempt), `points` (per-point verdicts), `judge_attempts`.

## The ratchet

`baseline.json` holds `point_coverage`, `tolerance`, `measured_at`, `source_runs` and a `note` with the
method. The initial numbers are the median and 2x the standard deviation of the point coverage of 34
past nightly runs (see the `note`).

- **Raising** the baseline: after a measured improvement (a merged change to retrieval/synthesis, then
  several dispatched eval runs), set `point_coverage` to the median of those runs and `tolerance` to
  about 2x their standard deviation. State the runs and the method in the PR.
- **Lowering** the baseline or widening the tolerance: never without the owner. A failing gate is a
  regression to fix, not a number to move.
- Changing `golden.jsonl` changes what is measured: re-measure the baseline in the same PR.

## Flags

The binary refuses a `--target-url` outside `http://10.x.x.x:PORT` (it sends `GOSEARCH_TOKEN` there)
unless `--allow-any-target` is passed for local runs; `--depth` must be empty, `fast`, `medium` or
`deep` and defaults to `$EVAL_DEPTH`. The workflow validates both dispatch inputs in a step before the
eval runs and never passes `--allow-any-target`.

`--target-url`, `--golden`, `--baseline`, `--output`, `--depth` (applies to every case; a case's own
`depth` field overrides it), `--timeout`, `--limit`, `--judge llm|jeff`.
