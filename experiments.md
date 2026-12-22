# Retrieval experiments

This is a dated journal. Each section records the code, constants and server of its date, and later sections can replace earlier ones. `ops.go` holds the current constants.

Harness: `GRAPHANN_EVAL=1 go test -run TestEvalRetrieval -v .` — live GraphANN, throwaway
tenant/index, 24-memory corpus, 32 queries (`eval_test.go`).
Gate metric: MRR@5 (higher is better), accept a mutation only if it does not lower MRR@5
and improves a secondary metric it targets. Secondary: junk (no-answer queries returning any
hit, lower is better), distinct (share of unique documents in top 5, higher is better).

| id | mutation | MRR@5 | junk | distinct | verdict |
|----|----------|-------|------|----------|---------|
| 01 | baseline: raw dense top-k | 0.980 | 1.00 | 0.912 | base |
| 02 | oversample x4 + collapse chunks per document | 0.980 | 1.00 | 1.000 | KEEP (distinct +0.088) |
| 03 | hybrid (BM25 fusion) | 0.980 | 1.00 | 0.912 | REVERT: scores identical to dense, live server ignores the flag |
| 04 | min score 0.25 | 0.980 | 0.75 | 1.000 | superseded |
| 05 | min score 0.30 | 0.980 | 0.25 | 1.000 | superseded |
| 06 | min score 0.35 | 0.980 | 0.00 | 1.000 | KEEP (junk -1.00, MRR unchanged) |
| 07 | min score 0.40 | 0.900 | 0.00 | 0.920 | REVERT: drops weak-but-correct hits (tz, vue) |
| 08 | min score 0.45 | 0.900 | 0.00 | 0.920 | REVERT: same |

Score gap on the live index: highest no-answer top score 0.321, lowest correct top score 0.370.
The floor applies to `memory_recall` only; `memory_search` shows all results with scores.

## Dedup gate (memory_store)

Metric: exact duplicates caught out of 3 live cases (higher is better), false skips must stay 0.
Contradicting statements ("spaces over tabs") score 0.95 against each other, so the lexical
word-bigram check decides; the score only pre-filters.

| id | mutation | dups caught | false skips | verdict |
|----|----------|-------------|-------------|---------|
| 09 | baseline: score >= 0.92 (tag prefix dilutes short exact dups to 0.85-0.87) | 1/3 | 0 | base |
| 10 | score >= 0.75 + lexical check | 3/3 | 0 | KEEP |

## Live feature probe (2026-12-14)

Command: `GRAPHANN_PROBE=1 GRAPHANN_URL=http://127.0.0.1:38899 go test -run TestProbeLiveFeatures -count=1 -v .`
Run time: 2026-12-14, 09:47Z. Instance: `http://10.0.1.21:38888`.
The run went through a loopback forwarder, because a local firewall delays connections from new Go test binaries.
Server version: unknown. The server has no version endpoint, and `/health` returns only `status`.
The probe created one throwaway tenant, wrote only into it, and deleted it. The delete was confirmed by a 404 on read.
Client: `graphann-client-go` v0.13.0. Canary durations: health 4 ms, create tenant 9 ms, health 3 ms.

| item | result | evidence |
|------|--------|----------|
| 1 server version | no | Version is unknown. No endpoint, header or client method reports it. |
| 2 metadata write and read | yes | A search hit returns `kind`, `tags`, `source` and `created`. A list entry returns the same four keys. `GetDocument` returns no metadata. |
| 3 `metadata_filter` equality | yes | `kind=fact` over 3 documents returned exactly 1 document. |
| 4 `$exists` filter | yes | `$exists:true` on `superseded_by` returned the 1 marked document. `$exists:false` returned the other 2. |
| 5 upsert by external id | yes | After two adds with the same id, 1 entry remained with the new text. The old text was not searchable. The numeric id changed from 3 to 4. |
| 6 read by external id and numeric id | no | `GetDocument` works by numeric id only. No call reads by external id. A `ListDocuments` prefix returned the entry. |
| 7 hybrid search | no | On the 4-document probe index, scores and order matched dense search. See the note below. |
| 8 rerank | yes | All 4 results carried `rerank_score`. Scores and order differed. The response did not report `rerank_applied`. |
| 9 recency, min score, context budget, citations | yes | All four request fields exist. All four changed the response. `min_score=0.95` dropped 4 results to 0. |
| 10 dedup score of an exact duplicate | yes | Clean text scored 0.9675. Text with the `[kind:.. tags:.. source:..]` prefix scored 0.9600. |
| 11 two indexes in one tenant | yes | Both indexes report dimension 768 and no model name. The same text and query scored 0.8842 in both. |
| 12 creation time | no | No system creation time came back on a search hit or a document read. Only the user key `created` came back. |
| 13 tenant delete | yes | The delete succeeded. A read of the tenant returned `404 not_found`. |

Eval rerun with client v0.13.0 (`GRAPHANN_EVAL=1`, same instance, 09:47Z): `DEFAULT (tools)` MRR@5 0.980, junk 1.00, distinct 1.000.
MRR@5 holds the guard of 0.980. Junk is 1.00 at every floor up to 0.45, where table rows 06 to 08 recorded lower values.
In the same run, hybrid gave MRR@5 0.807 and collapse+hybrid gave 0.807, so the flag now has an effect on the 24-memory corpus.
The cause of the junk change is not known. In the probe, a one-word query scored an unrelated document at 0.74, well above the 0.35 floor.

### What this means

- Metadata can replace the text prefix. The server stores `kind`, `tags` and `source`, and returns them on search hits. The comment in `slug.go` that the server drops metadata is wrong for this instance.
- The prefix does not lower the duplicate score here. The test texts differ, so the comparison is not exact. The 0.85 figure in row 09 is not reproduced.
- `$exists:false` on a `superseded_by` key can select memories that no newer memory replaced. The probe wrote the key itself, so it did not test removing a key later.
- Upsert replaces a memory in place under the same external id, and the numeric id changes. Code that stores the numeric id must store the external id instead.
- A shared index does not show its embedding model through the API. Both indexes reported dimension 768 and no model name, and `embed_space_state` was `unknown`. The probe cannot say whether a shared index needs its own embedding check.
- The hybrid result is ambiguous. The probe saw no effect on 4 documents. The eval saw an effect on 24 documents. Row 03 may have been true on an older server.
- The score scale on this instance differs from rows 04 to 08. The recall floor of 0.35 no longer rejects unrelated queries in the eval.

## Evaluation set v2 (2026-12-14)

Ticket: GRAPH-396. The set gates the work of GRAPH-417. The 24-memory set above stays unchanged as a guard.

### Contents

The corpus has 60 memories in two invented projects: a payments API in Go (`pay`) and a mobile app in TypeScript (`app`).
Each project has 30 memories and its own index in one throwaway tenant. Eight memories have 500 to 900 characters, so chunking matters.
The set has 60 queries. The split into `dev` and `holdout` is fixed in `eval_corpus_test.go`.

| class | dev | holdout | meaning |
|-------|-----|---------|---------|
| paraphrase | 9 | 9 | one stored fact, asked in other words |
| superseded | 3 | 3 | the newer of two memories is the answer, and its text gives a later date |
| contradicted | 2 | 2 | two memories disagree and both are expected |
| multi-answer | 4 | 4 | two or three memories answer |
| no-answer | 8 | 8 | nothing answers: 4 same-domain, 2 short, 2 unrelated in each part |
| cross-project | 4 | 4 | a question about one project, asked in the index of the other project |

No memory is a target in both parts. Within a part, one memory serves two queries only as the source of a cross-project query.
A cross-project source is always a paraphrase target of the same part. The offline tests check this.

### Command

```
GRAPHANN_EVALSET=1 GRAPHANN_EVALSET_PART=dev|holdout|all GRAPHANN_URL=http://127.0.0.1:38899 go test -run 'TestEvalSet$' -count=1 -v .
```

Output lines have the form `EVALSET <part> <config> <class> key=value`. The config ids are `default-tools`, `dense-nofloor`, `rerank` and `server-min-score`.
The run went through the loopback forwarder, as in the live feature probe. Client: `graphann-client-go` v0.13.0.
The `dev` run happened first, then one `all` run for this record. Both created one tenant, wrote only into it, and deleted it.
Rerank and `min_score` requests are built inside the test, because `queryOpts` cannot express them.
Both rows use the same oversample and per-document grouping as `Query`.

### Baseline: `DEFAULT (tools)`

`DEFAULT (tools)` is `defaultQueryOpts`: collapse and a floor of 0.35. Recall@5 is the share of expected memories in the top 5.
Junk is the share of queries that return at least one result. A no-answer query and a cross-project query must return none.

| class | part | MRR@5 | recall@5 | junk | newer first | older returned |
|-------|------|-------|----------|------|-------------|----------------|
| paraphrase | dev | 0.694 | 1.000 | | | |
| paraphrase | holdout | 0.926 | 1.000 | | | |
| superseded | dev | 1.000 | 1.000 | | 1.000 | 1.000 |
| superseded | holdout | 0.567 | 1.000 | | 0.333 | 0.667 |
| contradicted | dev | 1.000 | 1.000 | | | |
| contradicted | holdout | 1.000 | 1.000 | | | |
| multi-answer | dev | 0.750 | 0.667 | | | |
| multi-answer | holdout | 0.875 | 0.875 | | | |
| no-answer | dev | | | 1.000 | | |
| no-answer | holdout | | | 1.000 | | |
| cross-project | dev | | | 1.000 | | |
| cross-project | holdout | | | 1.000 | | |

The older memory ranked above the newer one in 0 of 3 dev queries and in 1 of 3 holdout queries.
Over all 60 queries, MRR@5 is 0.827 for `DEFAULT (tools)` and 0.825 for plain dense. Rerank gives 0.850. The server `min_score` row matches `DEFAULT (tools)`.
The dev numbers of the `dev` run and the `all` run are identical.

### Score gap

The gap uses the plain dense configuration with no floor. The top score is the score of the first result of each query.
No-answer and cross-project queries count as empty. All other queries count as answered.

| part | highest top score, empty | lowest top score, answered |
|------|--------------------------|----------------------------|
| dev | 0.8433 | 0.8040 |
| holdout | 0.8440 | 0.7884 |
| all | 0.8440 | 0.7884 |

Highest top score by group over all 60 queries: no-answer domain 0.8440, no-answer short 0.8242, no-answer unrelated 0.7644, cross-project 0.8091.
Lowest top score of the unrelated no-answer group is 0.7227.

Queries on the wrong side of a floor, over all 60 queries (24 empty, 36 answered):

| floor | empty above | answered below |
|-------|-------------|----------------|
| 0.30 to 0.70 | 24 | 0 |
| 0.75 | 21 | 0 |
| 0.80 | 13 | 2 |
| 0.85 | 0 | 26 |
| 0.90 and 0.95 | 0 | 36 |

No single dense floor separates the two groups. The ranges overlap between 0.7884 and 0.8440.
Rerank scores overlap in the same way: the highest empty score is -0.3701 and the lowest answered score is -8.0943.
No rerank floor from -6 to 6 in steps of 1 drops every empty query and keeps every answered query.
Floor -2 leaves 2 empty queries above it and loses 19 answered queries. Floor 0 drops every empty query but loses 28 of 36 answered queries.

### What the baseline shows

- The floor of 0.35 rejects no no-answer query and no cross-project query. The lowest top score in the set is 0.7227.
- Dense scores of answered and empty queries overlap. A same-domain question with no stored answer scores up to 0.8440, and the weakest correct match scores 0.7884.
- Rerank ranks slightly better than dense (MRR@5 0.850 against 0.825). It does not remove the overlap.
- Rerank also lowers the share of superseded queries with the newer memory first, from 0.667 to 0.500.
- In the holdout part, the newer memory ranked first in 1 of 3 superseded queries, and the older memory came back in 2 of 3.

The `dev` part was scored twice (the `dev` run and the `all` run). The holdout part was scored once, for this record.
Holdout must not be used for tuning.

### Baseline of commit `76d95de`

`git diff 76d95de..HEAD -- ops.go` shows changes in `Forget`, `Get`, `ListRecent`, the `Hit` struct and the forget constants.
It shows no change in `Query`, `selectHits`, `toHit`, `defaultQueryOpts`, `recallMinScore`, `oversample` or the collapse code.
The stored text prefix in `slug.go` did not change. The client changed from v0.12.0 to v0.13.0 in `go.mod`, and the 32-query eval gave identical numbers with both on 2026-12-14 (task brief).
Thus the current code gives the baseline of `76d95de` for the retrieval path. This claim rests on the diff and on the 32-query eval. This run did not build `76d95de`.

## Signal analysis for the recall rejection (2026-12-14, dev part only)

Command: `GRAPHANN_EVALSIGNALS=1 GRAPHANN_URL=http://127.0.0.1:38899 go test -run '^TestEvalSignals$' -count=1 -v .`
Test: `TestEvalSignals` in `eval_signals_test.go`. It stores the 60 memories of the evaluation set in a throwaway tenant and deletes the tenant at the end.
It scores the 30 dev queries only: 18 with an answer and 12 without (`no-answer` and `cross-project`). The holdout part was not used.
This step measures signals. It changes no production code and no constant, and it records no keep-or-revert trial.
Each query gives up to 20 documents, one chunk per document, with no score floor. A signal is "higher means more likely to have an answer".
A query passes a threshold if its signal is greater than or equal to the threshold. The grid holds the observed values.

Signals:

- `top1`: dense top score of the query.
- `margin12`: top1 minus the second document score.
- `margin1k`: top1 minus the mean of ranks 2 to 5.
- `zscore`: (top1 minus mean) divided by the population standard deviation of the top 20 scores.
- `relmedian`: top1 minus the median of the top 20 scores.
- `overlap`: share of the query content words in the text of the top hit. `overlap_best` takes the maximum over the top 5 hits.
- `idf_overlap`: the same share, with each query word weighted by ln((N+1)/(df+1)) over the 60 memories.
- `hybrid_top1`: top score of the hybrid search. `hybrid_agree`: 1 if the hybrid top document equals the dense top document.
- `rerank_top1`, `rerank_margin12`: top rerank score, and the gap between the first two rerank scores.
- `short`: number of content words in the query (a control).

Content words: lower case, split on non-letters and non-digits, drop words shorter than 3 characters and the fixed stop-word list, strip one trailing `s`.

Result of the first run, sorted by AUC. Counts: `junk` is unanswered queries that pass (of 12). `lost` is answered queries that fail (of 18).

| signal | AUC | best threshold | junk / lost | strict junk (lost 0) |
|--------|-----|----------------|-------------|----------------------|
| rerank_top1 | 0.8796 | -6.1299 | 5 / 0 | 5 |
| top1 | 0.8704 | 0.8040 | 5 / 0 | 5 |
| relmedian | 0.8657 | 0.0408 | 1 / 3 | 10 |
| margin1k | 0.8519 | 0.0179 | 3 / 2 | 7 |
| hybrid_top1 | 0.7917 | 0.7981 | 5 / 3 | 10 |
| zscore | 0.7500 | 2.0242 | 7 / 0 | 7 |
| overlap | 0.7106 | 0.2000 | 2 / 6 | 12 |
| margin12 | 0.7083 | 0.0123 | 2 / 6 | 10 |
| overlap_best | 0.6991 | 0.1667 | 6 / 3 | 12 |
| rerank_margin12 | 0.6991 | 2.0336 | 2 / 5 | 10 |
| idf_overlap | 0.6875 | 0.1268 | 4 / 5 | 12 |
| hybrid_agree | 0.6250 | 1 | 5 / 6 | 12 |
| short | 0.4537 | 4 | 9 / 0 | 9 |

Two-signal rules over `rerank_top1`, `top1` and `relmedian` (the three best by AUC; `top1` is already among them). Thresholds come from a grid on the dev queries.

| rule | strict (lost 0): thresholds | strict junk | best overall: junk / lost |
|------|-----------------------------|-------------|---------------------------|
| rerank_top1 AND top1 | -6.5901, 0.8040 | 3 | 3 / 0 |
| rerank_top1 OR top1 | -5.3431, 0.8075 | 4 | 4 / 0 |
| rerank_top1 AND relmedian | -6.1299, 0.0175 | 4 | 4 / 0 |
| rerank_top1 OR relmedian | -5.3431, 0.0380 | 4 | 4 / 0 |
| top1 AND relmedian | 0.8040, 0.0170 | 4 | 4 / 0 |
| top1 OR relmedian | 0.8055, 0.0380 | 4 | 4 / 0 |

The best strict rule is `rerank_top1 >= -6.5901 AND top1 >= 0.8040`: 3 of 12 unanswered queries pass and no answered query fails.
Unanswered dev queries that pass this rule:

- same-domain: "what is the maximum refund window in days for card payments", "how long does a watering reminder snooze last"
- short: "latency"

No strict rule rejects "how long does a watering reminder snooze last". All cross-project and unrelated dev queries fall below the best strict rule.

### Reading

- The dense top score and the rerank top score carry the most information. Both reach AUC 0.87 to 0.88. Neither separates the groups alone, because 5 of 12 unanswered queries pass at the strict threshold.
- Together, the two scores reject 9 of 12 unanswered queries with no lost answer. The thresholds sit on single dev queries, so they probably fit these 30 queries too closely.
- The lexical overlap signals and the hybrid signals do not help. The one-word query "latency" shares its only word with a stored memory, so every overlap signal passes it.
- Same-domain questions without a stored answer stay unsolved: one of them scores 0.8433 on the dense score and passes every strict rule.
- The numbers come from about 30 dev queries, so small differences are not reliable. The holdout part was not used.
- A second run did not give identical numbers. The `top1` and `rerank_top1` values matched to four decimals. Small drifts appeared in `margin12`, `zscore` and the hybrid scores. The `zscore` threshold moved from 2.0242 to 2.0219. `hybrid_top1` gave AUC 0.7778 and a different best threshold. The order of the other signals and all `RULE` lines stayed the same.

## Recall rejection (GRAPH-417, 2026-12-14)

Protocol, fixed before the first trial:

- Metric `junk`: share of the 12 unanswered dev queries for which recall returns at least one result. Lower is better. Target: 0.25 or less.
- Guard `lost`: answered dev queries for which recall returns none of the expected memories that the baseline returned. It must stay 0.
- Guard `dev_mrr`: MRR@5 over the answered dev queries. It must not fall below the baseline.
- Guard `guard32_mrr`: MRR@5 of the `DEFAULT (tools)` row of `TestEvalRetrieval`. It must not fall below 0.980.
- Budget per trial: one full dev pass of `TestEvalSet`. One sample per trial, because dense and rerank scores were identical in two runs (trial 01 and 02).
- Journal: `experiments/graph-417.jsonl`, written with `journal.py`. The journal verdict decides keep or revert. The holdout part ran once, after the last decision.

Every live command used `GRAPHANN_URL=http://127.0.0.1:38899`. The test runs used 12 live runs and 12 throwaway tenants. Each tenant was deleted and confirmed gone.

### Trials

| id | mutation | class | junk | lost | dev_mrr | guard32_mrr | verdict |
|----|----------|-------|------|------|---------|-------------|---------|
| 01 | baseline: dense floor 0.35, no rerank | baseline | 1.0000 | 0 | 0.7917 | 0.9800 | base |
| 02 | control: no code change | control | 1.0000 | 0 | 0.7917 | 0.9800 | revert (gain 0) |
| 03 | sensitivity: dense floor 0.90 | sensitivity | 0.0000 | 17 | 0.0000 | 0.1200 | revert (guards broke, as expected) |
| 04 | A: dense floor 0.8040 | score-floor | 0.4167 | 3 | 0.6991 | 0.6400 | revert (three guards broke) |
| 05 | A2: dense floor lowered to 0.75 | score-floor | 0.9167 | 0 | 0.7917 | 0.9800 | KEEP |
| 06 | B: rerank request, drop rerank below -6.5901 | rerank-gate | 0.3333 | 2 | 0.7963 | 0.8400 | revert (lost and guard32 broke) |
| 07 | B2: rerank floor lowered to -8.94 | rerank-gate | 0.7500 | 0 | 0.8009 | 0.9800 | KEEP |

Trial C (order the results by rerank score) did not run. Only 12 live runs were allowed, and trial C needs two.
The target of 0.25 was not reached. The best kept value is 0.75.

How each value was measured:

- Trials 01 to 04, 06: one dev pass each. Guard `guard32_mrr` of trial 04 and 06 came from a `TestEvalRetrieval` run with the trial code.
- Trial 03: `guard32_mrr` is the row `collapse floor=0.90` of the baseline `TestEvalRetrieval` run. The options are the same as the trial.
- Trial 05: `guard32_mrr` is the row `collapse floor=0.75` of the trial 04 run of `TestEvalRetrieval`. No separate run happened.
- Trial 07: dev values come from the per-result scores of the `recall-ungated` configuration (dense floor 0.75, rerank requested, no rerank floor), through a script. `guard32_mrr` is the `DEFAULT (tools)` row of a run with the final code.
- Trial 07 values were confirmed by the final run on the `all` part: dev `junk` 0.7500, `lost` 0, `dev_mrr` 0.8009.
- The journal `verify` step (interleaved A/B of built artifacts) did not run. No live runs were left.

Trial 04 broke `lost` because correct memories can score below 0.8040. Answered queries `q03` and `q01` have their best expected memory at dense 0.7937 and 0.7982.
Trial 06 broke `lost` and `guard32_mrr` because correct memories can have low rerank scores. On the dev part, the best expected memory of `q03` has rerank -8.9321 and that of `q02` has -8.9151.
On the 32-query set, `guard32_mrr` falls to 0.940 at floor -8.0 and to 0.840 at -7.0.

### Final thresholds

| constant | value | source |
|----------|-------|--------|
| `recallMinScore` | 0.75 | highest 0.05 step with `guard32_mrr` 0.980 (0.80 gives 0.720) |
| `recallMinRerank` | -8.94 | highest 2-decimal value with dev `lost` 0 (-8.9321 is the lowest best expected score) |

Overrides: the flags `-recall-min-score` and `-recall-min-rerank`, and the variables `GRAPHANN_RECALL_MIN_SCORE` and `GRAPHANN_RECALL_MIN_RERANK`. A flag wins over its variable.
A result without a rerank score passes on the dense rule alone.

### Weak-match band

| constant | value | meaning |
|----------|-------|---------|
| `recallWeakDense` | 0.8433 | highest dense score among the 9 unanswered dev queries that pass the final rule (`q31`) |
| `recallWeakRerank` | -0.3701 | highest rerank score among the same queries (`q33`) |

A result is weak if its dense score is below the first value, or its rerank score is below the second.
The band is wide. In the final run, 109 of 115 dev results and 101 of 104 holdout results carry `match:weak`.
Thus the label separates few results. Only results with a dense score of 0.8433 or more and a rerank score of -0.3701 or more are strong.

### Holdout (one run, final code)

The run used `GRAPHANN_EVALSET_PART=all`, so it printed dev and holdout in one invocation. The holdout part was scored once.

| part | config | junk | lost | MRR@5 | R@5 |
|------|--------|------|------|-------|-----|
| dev | `DEFAULT (tools)` | 1.000 | 0 | 0.792 | 0.926 |
| dev | `RECALL (tools)` | 0.750 | 0 | 0.801 | 0.907 |
| holdout | `DEFAULT (tools)` | 1.000 | 0 | 0.863 | 0.972 |
| holdout | `RECALL (tools)` | 0.750 | 1 | 0.838 | 0.861 |

On the holdout part, recall lost the expected memory of answered query `q16` (rerank -9.3512, below the floor of -8.94). Recall returned 9 of 12 unanswered holdout queries.
At that time `TestEvalSet` failed on the dev part, because junk 0.750 was above the target of 0.25. Round 3 replaced that check with a regression guard (see below).

### Time cost of the rerank request

Median and maximum of one recall over the 30 dev queries, through the forwarder, in one live run. The run used the same code path as the tool.

| path | median | maximum |
|------|--------|---------|
| recall with the rerank request | 83.1 ms | 101.0 ms |
| recall without it (dense floor only) | 0.7 ms | 8.6 ms |
| first pass, dense only (`default-tools`) | 18.4 ms | 33.8 ms |

The server caches repeated queries. The first configuration of the run pays the query embedding, so the first row is the cost of a cold dense query.
The second row is a warm repeat. The rerank request cost about 80 ms more than a warm dense query. The final run, with 60 queries, gave a median of 75.6 ms and a maximum of 129.9 ms with rerank.
This cost was not optimised.

### What stays unsolved

Nine of the 12 unanswered dev queries still return a result:

- `q29` (no-answer): "what is the maximum refund window in days for card payments"
- `q30` (no-answer): "which payment provider handles Apple Pay tokens"
- `q31` (no-answer): "how long does a watering reminder snooze last"
- `q32` (no-answer): "which crash reporting service does the app use on Android"
- `q33` (no-answer): "latency"
- `q34` (no-answer): "dark mode"
- `q45` (cross-project): "which header makes a repeated charge request safe to retry"
- `q47` (cross-project): "which tool runs the goose migration job before a deploy"
- `q48` (cross-project): "which languages does the interface support through i18next"

The rule from the signal analysis (top rerank score of the query at -6.5901 or more, and top dense score at 0.8040 or more) passes 3 of 12 with no lost answer. That rule judges the query, not each result.
The recall code drops single results instead, and a correct memory can score below the first result. This run did not try a rule on the query.

### Round 2: a rule on the whole query (GRAPH-417)

Cause of the miss in round 1: the gate worked on each result, but the lever from the signal analysis works on the whole query.
A correct memory can score below the first result of its query, so a gate on single results rejected correct memories.

The first holdout part was seen once, in round 1, and was not used again. `TestEvalSet` now accepts only `dev` and `holdout2`.
Round 2 added the part `holdout2` (19 answered and 14 unanswered queries) in commit `7da6340`, before the first live run of the round.

#### Joint measurement (live run 1 of 10)

Test: `TestEvalGate`. Command: `GRAPHANN_EVALGATE=1 GRAPHANN_URL=http://127.0.0.1:38899 go test -run '^TestEvalGate$' -count=1 -v .`
Each of the 30 dev queries and the 32 queries of `TestEvalRetrieval` got one search with rerank on, no floor and the per-document collapse.
A query scores its best dense score and its best rerank score. The 46 answered queries (18 dev, 28 in the 32-query set) must all pass.
Of the 16 unanswered queries, 12 are dev queries and 4 belong to the 32-query set.

| rule | dev junk | 32-set junk | answered rejected |
|------|----------|-------------|-------------------|
| dense only, 0.7701 or more | 10 of 12 | 1 of 4 | 0 |
| rerank only, -7.5737 or more | 8 of 12 | 0 of 4 | 0 |
| dense 0.7701 or more AND rerank -7.5737 or more | 7 of 12 | 0 of 4 | 0 |
| best OR rule (the test prints dense 0.8075 or rerank -7.1517) | 7 of 12 | 0 of 4 | 0 |

The best constrained rule passes 7 of 12 unanswered dev queries. That is a junk of 0.583. The target is 0.25.
The seven queries are `q29`, `q31`, `q32`, `q33`, `q34`, `q45` and `q48`.

Answered queries of the 32-query set bind the thresholds:

- Dense 0.7701: query `g11`. The next answered queries are `g13` at 0.7837 and `g09` at 0.7855.
- Rerank -7.5737: query `g04`. The next ones are `g17` at -7.1517 and `g11` at -7.0426.
- The nearest rejected unanswered values are 0.7644 (dev `q35`) and -7.6746 (dev `q30`).
- Midpoints: dense 0.7672, with margin 0.0028 to `g11`; rerank -7.6241, with margin 0.0504 to `g04`.

On the dev part alone, the best rule passes 3 of 12 (dense 0.8055 or more, or rerank -2.6549 or more). It rejects 32-query answers, because those answers score lower.
The two evaluation sets do not share one score scale for answered queries. Thus no single query rule reaches the target on both.

Decision: step 1 gave a junk above 0.25, so round 2 implements no gate and records no trial 08.

#### State left for landing

- The per-result gates of round 1 stay where the journal kept them: dense floor 0.75 (trial 05) and rerank floor -8.94 (trial 07).
- The weak-match label is gone. Measured on dev with the final rule, it marked 14 of 18 answered queries and all 9 passing unanswered queries. The limit was 6 of 18.
- Recall still shows the dense score of each result and the message for a rejected query.
- The live check of `TestEvalSet` stays. Round 3 set it to the level that recall reached (see below).

The rerank gate of trial 07 costs about 80 ms per recall. It also lost one answered query of the first holdout part in round 1.
The journal kept it because it lowered junk from 0.9167 to 0.75 and kept the guards on dev and on the 32-query set. Removing it is a design choice for the coordinator.

#### Second holdout (live run 2 of 10, final code, one run)

| config | junk | lost | MRR@5 | R@5 |
|--------|------|------|-------|-----|
| `DEFAULT (tools)` | 1.000 | 0 | 0.921 | 0.974 |
| `RECALL (tools)` | 0.786 | 0 | 0.912 | 0.974 |

Recall returned a result for 11 of 14 unanswered `holdout2` queries (junk 0.786). It lost no answered query.
Command: `GRAPHANN_EVALSET=1 GRAPHANN_EVALSET_PART=holdout2 GRAPHANN_URL=http://127.0.0.1:38899 go test -run '^TestEvalSet$' -count=1 -v .`
No code or constant changed after this run.

#### Time cost of the rerank search (`holdout2` run, 33 queries)

| path | median | maximum |
|------|--------|---------|
| recall with the rerank request | 92.2 ms | 139.7 ms |
| recall without it (dense floor only, warm) | 0.9 ms | 1.2 ms |
| first dense pass (`default-tools`, cold) | 19.7 ms | 49.8 ms |

The server caches repeated queries, so the second row is a warm repeat. The rerank request adds about 90 ms. This cost was not optimised.

#### What stays unsolved

- Nine of 12 unanswered dev queries and 11 of 14 unanswered `holdout2` queries still return a result.
- A rule on the query does not help on these two sets. The answered queries with the lowest scores sit at or below the scores of most unanswered ones.
- An answered query scores a dense 0.7701 and a rerank -7.5737 at the lowest. Unanswered dev queries reach 0.8433 and -0.3701.
- The rerank order gave the best MRR@5 in the `holdout2` run (0.974 against 0.921). Trial 09 (order by rerank score) did not run, because no gate exists to build on.

### Round 3: live check and rerank order (GRAPH-417)

Operator decision of 2026-12-14: land the rerank floors, set the live check to the level reached, then test the rerank order.

#### Live check

The first target of 0.25 was not reachable. `TestEvalSet` on the dev part now fails if junk is above 0.80 or if recall loses an answered query.
These levels are what recall reached on 2026-12-14. They guard against a regression and are not a target.
One live dev run with the code of the branch gave junk 0.7500, lost 0 and dev MRR@5 0.8009. The check passed.

#### Trial 09: order the results by rerank score

Mutation: recall returns the passing results in rerank order, highest first, when every result has a rerank score. Equal scores keep the dense order. Without rerank scores the order is dense.
The journal calls this trial 08, because round 2 recorded none. The journal cannot keep it on the metric, because a reorder cannot change junk.
Rule fixed before the trial: keep the order if junk and lost stay the same, `guard32_mrr` stays at 0.980 or more, and `dev_mrr` rises by at least 0.02 over trial 07 (0.8009, so 0.8209 or more).

| id | mutation | class | junk | lost | dev_mrr | guard32_mrr | verdict |
|----|----------|-------|------|------|---------|-------------|---------|
| 09 | order the passing results by rerank score | rerank-order | 0.7500 | 0 | 0.7981 | 0.9300 | revert |

`dev_mrr` fell by 0.0028 and `guard32_mrr` fell by 0.050. The journal also reverts it, on the guard. The code is reverted, and no feat commit exists.
Observation only, not a basis for a decision: in the `holdout2` run, the plain rerank configuration scored MRR@5 0.974 against 0.921 for the dense order. That run is not repeated.

#### Final state

Recall does one search with rerank on. It keeps a result with a dense score of 0.75 or more and a rerank score of -8.94 or more, in dense order, and it shows the dense score of each result.
It costs about 80 to 90 ms more than a warm dense search, and 92 ms at the median on `holdout2`. A server without rerank scores gets the dense rule alone.
The live check guards junk 0.80 and 0 lost answers, which is the level reached (junk 0.75 on dev, 0.786 on `holdout2`).
Unanswered queries still get a result, for 9 of 12 dev queries and 11 of 14 `holdout2` queries.
Scores cannot solve this on these sets, because the answered queries with the lowest scores sit at or below the scores of most unanswered ones, and a rule on the query did not help (round 2).

## Metadata storage (GRAPH-403, 2026-12-14)

Ticket: GRAPH-403. The ticket adds a write format that stores the text clean and puts kind, tags, source and creation time in metadata.
The format is behind `-store-metadata` and is off by default. This section measures it. It tunes nothing. GRAPH-423 uses these numbers.

### Command

```
GRAPHANN_EVALSET=1 GRAPHANN_EVALSET_PART=dev GRAPHANN_EVALSET_STORE=prefix|metadata GRAPHANN_URL=http://127.0.0.1:38899 go test -run 'TestEvalSet$' -count=1 -v .
```

`prefix` is the default. Each run created one throwaway tenant, wrote only into it, and deleted it. The test confirmed that each tenant was gone.
The first tenant was `t_eval-1797250199953684000` (`prefix`). The second was `t_eval-1797250213711545000` (`metadata`).
The run went through the loopback forwarder. Client: `graphann-client-go` v0.13.0. Each format ran once on the `dev` part, so the noise floor is not measured.
The `metadata` run kept its metadata on the server. The first store of the process read its record back by external id, and no fallback to the prefix happened.
The live check of the test (junk at most 0.80, no lost answer) applies to `prefix` only. The `metadata` run prints the numbers.

### Result

The recall configuration is the one the tools use: dense floor 0.75, rerank floor -8.94.
The two top-score rows come from the configuration `dense, no floor`. The unanswered group holds 12 dev queries, and the answered group holds 18.

| measure | prefix | metadata |
|---------|--------|----------|
| junk of recall | 0.750 | 0.750 |
| lost answers of recall | 0 | 1 |
| MRR@5 of recall | 0.8009 | 0.7824 |
| highest top score of an unanswered query | 0.8433 | 0.8407 |
| lowest top score of an answered query | 0.8040 | 0.8023 |
| answered minimum minus unanswered maximum | -0.0393 | -0.0384 |
| same, rerank score | -5.7598 | -5.7544 |
| exact duplicate of a stored memory: minimum, mean, maximum (60 memories) | 0.9209, 0.9732, 0.9915 | 0.9222, 0.9781, 0.9945 |

The lost answer of the `metadata` run is `q03`. In the `prefix` run, its answer `pay-migrate` had dense score 0.7937 and rerank score -8.9321, which is 0.008 above the rerank floor.
In the `metadata` run, recall returned no result for `q03`. Query `q55` is missed in both runs.

### Reading

Clean text does not change the gap between the two groups: the lowest answered top score stays below the highest unanswered one, by 0.0393 with the prefix and by 0.0384 without it.
The difference of 0.0009 is far inside the noise that one run per format can show, so the data does not support a different floor for clean text.
The mean score of an exact duplicate rises by 0.005, so the dedup threshold of 0.75 keeps its margin.

## Replaced memories (GRAPH-404, 2026-12-14)

Ticket: GRAPH-404. `memory_store` takes `replaces`, the document id of an outdated memory. The old memory stays in the index with the metadata keys `superseded_by` and `superseded_at`. `memory_recall` leaves a marked memory out. This section measures the effect on the evaluation set. It tunes nothing.

### Command

```
GRAPHANN_EVALSET=1 GRAPHANN_EVALSET_PART=dev GRAPHANN_EVALSET_STORE=prefix|metadata GRAPHANN_EVALSET_REPLACE=0|1 GRAPHANN_URL=http://127.0.0.1:38899 go test -run 'TestEvalSet$' -count=1 -v .
```

With `GRAPHANN_EVALSET_REPLACE=1`, the corpus stores the older memory of each of the 6 superseded pairs first. It then stores the newer memory with `replaces` set to the document id of the older one. The test reads that id from the index, because a retire gives the older memory a new document id.
Three runs on the `dev` part, each with its own throwaway tenant. The test confirmed that each tenant was gone.

| run | switches | tenant |
|-----|----------|--------|
| 1 | `prefix`, replace off | `t_eval-1797251306135072000` |
| 2 | `prefix`, replace on | `t_eval-1797251313346548000` |
| 3 | `metadata`, replace on | `t_eval-1797251326909085000` |

The run went through the loopback forwarder. Client: `graphann-client-go` v0.13.0. Each configuration ran once, so the noise floor is not measured.

### Result

The `superseded` class has 3 pairs in the `dev` part, so each share is 0, 1/3, 2/3 or 1, and the numbers are small.
The table uses the recall configuration, which the tool `memory_recall` runs. "Newer first" is the share of pairs where the newer memory ranks first. "Older returned" is the share where the older memory is in the result.
The `metadata` before-value comes from the GRAPH-403 run of 2026-12-14, which used the same corpus and no replace.

| measure | prefix, before | prefix, after | metadata, before | metadata, after |
|---------|----------------|---------------|------------------|-----------------|
| superseded: newer first | 1.000 | 1.000 | 1.000 | 1.000 |
| superseded: older returned | 1.000 | 0.000 | 1.000 | 0.000 |
| whole dev part: junk | 0.750 | 0.750 | 0.750 | 0.750 |
| whole dev part: lost answers | 0 | 0 | 1 | 1 |
| whole dev part: MRR@5 | 0.8009 | 0.8102 | 0.7824 | 0.7917 |

The lost answer of the `metadata` columns is `q03`, which GRAPH-403 already recorded. Replace does not cause it.
The live check (junk at most 0.80, no lost answer) held in run 2. It applies to the `prefix` format only.
The configuration `DEFAULT (tools)`, which stands for `memory_search`, still returns the older memory in all three pairs, as intended.

### Marker on the live server

After the corpus was stored, the test searched for the text of each of the 6 retired memories and checked the marker on the top hit.

| storage format of the older memory | retired | marker on the search hit |
|------------------------------------|---------|--------------------------|
| prefix (`mem_` id, rewritten as a marked copy under a `mem2_` id) | 6 | 6 |
| metadata (`mem2_` id, upserted in place) | 6 | 6 |

### Reading

Replace removes the older memory from recall in all 3 dev pairs and costs no answer: junk and lost answers stay the same, and MRR@5 rises by 0.009. (Inferred from the removed older memories, not measured: a replaced memory no longer takes a rank.)
The newer memory already ranked first in all 3 dev pairs, so the data does not show that replace helps ranking. The holdout pairs, where the newer memory ranked first in 1 of 3, were not run.

## Recall floor margins (GRAPH-425, 2026-12-14)

Ticket: GRAPH-425. The floors of GRAPH-417 had no margin. The rerank floor of -8.94 sat 0.008 below the rerank score of a correct memory (`q03`, `pay-migrate`, -8.9321), and rerank scores move between runs. In some runs recall lost `q03`: the `metadata` runs of GRAPH-403 and GRAPH-404 lost it, and so did the first run with a shared index (GRAPH-402). The dense floor of 0.75 came from the same rule, "the highest value that loses no answer".

### Method

All runs used the `dev` part, the prefix format, no replace and no shared index, and one throwaway tenant each. Each run was deleted and confirmed gone.
Three new runs used the harness that prints the dense and rerank score of the top 20 candidates of each query before any floor (`EVALSET dev pair ...`) and the keys that the baseline returned (`EVALSET dev base-keys ...`):

| run | tenant | pairs |
|-----|--------|-------|
| n1 | `t_eval-1797252655790373000` | top 5 by rerank score |
| n2 | `t_eval-1797252663474864000` | top 5 by rerank score |
| w | `t_eval-1797252714776404000` | top 20 by rerank score |

The first two runs ran before the harness printed 20 candidates, so only run `w` has the full pool. Three earlier no-shared runs add pairs with a dense score of 0.75 or more, from the `recall-ungated` lines: the GRAPH-403 prefix run, the GRAPH-404 baseline run and the GRAPH-402 baseline run. That gives 6 runs. A script (not in the repository) replays the recall rule on the pairs. On run `w` it gives junk 0.750 and lost 0 at the old floors, the same as the live run, and junk 0.833 and lost 0 at a dense floor of 0.78, again the same as the live run.
"Correct memory" means a memory that the baseline returned for an answered dev query. Junk is the share of the 12 unanswered dev queries that return a result.

### Noise

Over 1,836 comparisons of one (query, memory) pair between two runs:

| score | largest change | median change | comparisons that changed |
|-------|----------------|---------------|--------------------------|
| dense | 0.0004 | 0 | 59 |
| rerank | 0.0751 (`q48`, `pay-go-old`, GRAPH-404 baseline run) | 0 | 62 |

Most scores did not change at all. A few rerank scores moved by a few hundredths. In the run with a shared index, 110 pairs that also appear in the baseline run moved by up to 0.0875 in rerank score and 0.0002 in dense score. The extra move is the likely cause of the lost `q03`, but it is not proven.

### Floors tried

Cells show junk/lost for runs n1, n2 and w. The pools of n1 and n2 hold only the top 5 by rerank score.

| rerank floor (dense floor 0.75) | n1 | n2 | w |
|---------------------------------|----|----|---|
| -8.94 | 0.750/0 | 0.750/0 | 0.750/0 |
| -9.0 | 0.750/0 | 0.750/0 | 0.750/0 |
| -9.2 | 0.750/0 | 0.750/0 | 0.750/0 |
| -9.5 | 0.750/0 | 0.750/0 | 0.750/0 |
| -10.0 | 0.750/0 | 0.750/0 | 0.750/0 |
| -11.0 | 0.833/0 | 0.833/0 | 0.833/0 |
| none | 0.917/0 | 0.917/0 | 0.917/0 |

| dense floor (no rerank floor) | n1 | n2 | w |
|-------------------------------|----|----|---|
| 0.80 | 0.417/2 | 0.417/2 | 0.417/2 |
| 0.78 | 0.833/0 | 0.833/0 | 0.833/0 |
| 0.76 | 0.917/0 | 0.917/0 | 0.917/0 |
| 0.75 | 0.917/0 | 0.917/0 | 0.917/0 |
| 0.74 | 0.917/0 | 0.917/0 | 0.917/0 |
| 0.72 | 1.000/0 | 1.000/0 | 1.000/0 |
| 0.70 | 1.000/0 | 1.000/0 | 1.000/0 |

No pair crossed any of the rerank floors between n1, n2 and w. These three runs do not show a flap. The flap that lost `q03` happened in other runs, which printed no pair scores.

### Rule and result

Rule, fixed before the numbers: floor = (lowest score of a correct dev memory over all runs) - 3 times (largest change of that score type), rounded away from the answers, to one decimal for rerank and two decimals for dense.

| score | lowest correct dev memory | 3 times the largest change | raw floor | floor |
|-------|---------------------------|----------------------------|-----------|-------|
| rerank | -10.3586 (`app-build-sign`, `q56`) | 0.2253 | -10.5839 | -10.6 |
| dense | 0.7907 (`app-build-sign`, `q56`) | 0.0012 | 0.7895 | 0.78 |

Decision on the rerank request. With the new floors (dense 0.78), dev junk is 0.833 with a rerank floor of -10.6 and 0.833 without one, in every run: the gain is 0.000. With the old dense floor of 0.75, the gain is 0.083 (0.833 against 0.917). Both are below 0.10, so the rule removes the rerank request. Recall now asks for no rerank scores and applies the dense floor only. The variable `GRAPHANN_RECALL_MIN_RERANK` and the flag `-recall-min-rerank` are retired. A start with either one logs one warning.

Guard on the 32-query set (`TestEvalRetrieval`, tenant `t_eval-1797252905084572000`): at 0.78, MRR@5 is 0.9400 (it misses `tz`), below the guard of 0.980. At 0.77 it is 0.9800, and so it is at 0.76, 0.74, 0.72 and 0.70. Junk on that set is 0.25 at 0.76 and 0.77, and 1.00 at 0.74 and below. The rule lowers the floor until the guard holds, so the dense floor is **0.77**. On the dev part, 0.77 gives the same result as 0.78 (junk 0.833, lost 0, MRR@5 0.7917) when the pairs of run `w` are replayed.

New live check of `TestEvalSet`: dev junk at most 0.85 (the highest dev junk at the new floors is 0.833, rounded up to the next 0.05), and no lost answer. Before, the limit was 0.80.
Confirming run (tenant `t_eval-1797252907812840000`): at a dense floor of 0.78, the check passed with junk 0.8333, lost 0 and MRR@5 0.7917. No live run was left for 0.77, so the replay of run `w` gives the result at 0.77.

The numbers are small: the dev part has 12 unanswered and 18 answered queries, and each configuration ran a few times.
Recall without the rerank request is also faster: the dense search takes the median of 18.9 ms of the `DEFAULT (tools)` row, against 73.9 ms for a recall with the rerank request.

## Shared memory (GRAPH-402, 2026-12-14)

Ticket: GRAPH-402. `memory_store` takes `scope: shared`, and recall also reads one shared index per tenant. This section records the measurement. It tunes nothing.

### Command

```
GRAPHANN_EVALSET=1 GRAPHANN_EVALSET_PART=dev GRAPHANN_EVALSET_SHARED=0|1 GRAPHANN_URL=http://127.0.0.1:38899 go test -run 'TestEvalSet$' -count=1 -v .
```

With the switch on, the test stores 6 invented rules in the shared index of the evaluation tenant. They are general preferences and tool conventions, not about `pay` or `app`. It then restarts both project memories, as a new process would, so they find the shared index. Each project asks the 6 shared queries with recall. The existing dev queries stay as they were.
Two runs, one tenant each, both confirmed deleted: `t_eval-1797252493660034000` (no shared index) and `t_eval-1797252499802352000` (shared index). Both ran under the floors of GRAPH-417 (dense 0.75, rerank -8.94). No live run was left to repeat the shared run under the floors of GRAPH-425.

### Result

| measure | no shared index | shared index |
|---------|-----------------|--------------|
| shared queries from `pay`: recall@5, MRR@5 | n/a | 1.000, 1.000 |
| shared queries from `app`: recall@5, MRR@5 | n/a | 1.000, 0.806 |
| project queries: junk | 0.750 | 0.750 |
| project queries: lost answers | 0 | 1 (`q03`) |
| project queries: MRR@5 | 0.8009 | 0.7824 |
| results of project queries that are shared memories | 0 | 8 of 118 results, in 7 of 30 queries |
| median time of a recall | 73.9 ms (1 search) | 79.4 ms (2 searches, at the same time) |

The live check failed in the shared run because of the lost `q03`. That answer sat 0.008 above the rerank floor, and this is the floor defect of GRAPH-425. The shared index does not remove `q03`: recall keeps the project results and adds the shared ones. The recall times include the rerank request, which GRAPH-425 removed.
The numbers are small: 6 shared queries, 30 dev queries, one run each.

### Known cost of a shared index

A shared memory competes with the project memories for the same result slots. In the shared run 8 of 118 recall results were shared memories, in 7 of the 30 dev queries. Three of those queries have no answer in the project index: `q34` (no-answer) returned `shared-secret`, and `q45` and `q47` (cross-project) returned `shared-small` and `shared-checks`. A shared memory that scores above the floor is returned even when the project has no answer, so the junk rate of those queries does not fall. The server keeps the merge by score and does not hide the shared results. The header of each such block says that a shared memory can be wrong for this project.

## Chunks of a long memory (GRAPH-416, 2026-12-14)

Ticket: GRAPH-416. A search hit is one chunk of a memory, and `memory_get` joined chunks with a space. The probe stores one long memory in a throwaway tenant, reads it back with `GetDocument`, and compares the chunks with the text that was sent.

### Command

```
GRAPHANN_CHUNKS=1 GRAPHANN_URL=http://127.0.0.1:38899 go test -run 'TestChunkProbe$' -count=1 -v .
```

The run went through the loopback forwarder. Client: `graphann-client-go` v0.13.0. `DocumentChunk` has the fields `Start` and `End`.
Two runs, one tenant each, both confirmed deleted: `t_eval-1797255238102001000` (text of 2,464 bytes, ASCII only) and `t_eval-1797255267665700000` (text with `é`, `—`, `ï` and Japanese characters: 2,436 bytes and 2,316 characters in the prefix format). Each run stored the memory in the prefix format and in the metadata format. The text held double spaces, a blank line, a tab and a trailing space before a line break.

### Result

| item | prefix, ASCII | metadata, ASCII | prefix, non-ASCII | metadata, non-ASCII |
|------|---------------|-----------------|-------------------|---------------------|
| stored bytes | 2,464 | 2,452 | 2,436 | 2,424 |
| chunks | 7 | 7 | 6 | 6 |
| chunk lengths (bytes) | 360, 399 x4, 401 x2 | 348, 399 x4, 401 x2 | 414, 453 x4, 455 | 402, 453 x4, 455 |
| chunks overlap | yes, 49 bytes | yes, 49 bytes | yes, 49 bytes | yes, 49 bytes |
| chunks concatenated with no separator equal the text | no | no | no | no |
| chunks carry offsets | yes | yes | yes | yes |
| `text[Start:End]` equals the chunk, with bytes | yes | yes | yes | yes |
| same, with characters | yes (ASCII) | yes (ASCII) | no | no |

The offsets are byte offsets. Each chunk is an exact slice of the stored text, white space included. The chunks cover the whole text, and each starts 49 bytes before the end of the one before. No chunk breaks a character. In the prefix format the stored text includes the prefix, so the first chunk holds it.

### What this means

- The chunks lose no content and no white space. The overlap is the only difference from the stored text. `memory_get` now removes the overlap by byte offset and returns the stored text exactly. If a chunk list has no usable offsets, or an overlap that does not match, `memory_get` joins with a space as before and shows one fixed line that says so.
- The metadata format needs no second copy of the text.
- A chunk of about 400 bytes is shorter than the 400-character search limit in many cases, so a hit from a long memory is often not cut. A hit from a later chunk is therefore marked as a part of a longer memory. A hit from the first chunk cannot be told from a short memory, because the hit carries no chunk count. This is a known limit.
- Two runs show one chunking. The numbers are small: one memory of each kind.

## Metadata storage as the default (GRAPH-424, 2026-12-22)

Ticket: GRAPH-424. Metadata mode is now the default. `-store-metadata=false` or `GRAPHANN_STORE_METADATA=0` keeps the prefix format.

### Command

```
GRAPHANN_EVALSET=1 GRAPHANN_EVALSET_PART=dev|holdout2 GRAPHANN_EVALSET_STORE=prefix|metadata GRAPHANN_URL=http://10.0.1.21:38888 go test -run 'TestEvalSet$' -count=1 -v .
```

Four runs, one throwaway tenant each, each deleted and confirmed gone. The server reported dimension 768 for a new index. Each configuration ran once, so the noise floor is not measured.

### Result

| measure | dev prefix | dev metadata | holdout2 prefix | holdout2 metadata |
|---------|------------|--------------|-----------------|-------------------|
| search: MRR@5, recall@5 | 0.852, 1.000 | 0.852, 1.000 | 0.974, 1.000 | 0.974, 1.000 |
| recall at floor 0.77: lost answers | 12 | 12 | 18 | 17 |
| recall at floor 0.77: junk | 0.083 | 0.083 | 0.000 | 0.000 |
| exact duplicate: minimum, mean | 0.9050, 0.9556 | 0.9045, 0.9813 | 0.9045, 0.9557 | 0.9048, 0.9812 |
| superseded, no replace: newer first (dev, 3 pairs) | 0.667 | 0.333 | not measured | not measured |

### Reading

Search ranks the two formats the same. Recall loses as many answers or one less with clean text. One superseded pair of three ranks the older memory first with clean text, when the store does not use `replaces`.

The recall floor of 0.77 is not valid on this server, for either format. On 2026-12-14 the lowest answered dev top score was about 0.80 and recall lost no answer. In these runs it is 0.65, and recall loses 12 of 18 dev answers. (Inferred from the new dimension, not proven: the server now uses a different embedding model.) The floor needs a new measurement. This change does not move it.

## Recall floor after the model change (GRAPH-576, 2026-12-22)

The floor of 0.77 lost 12 of 18 dev answers and 17 or 18 of 19 `holdout2` answers. The new floor is **0.61**.

### Cause

The same (query, memory) pairs score lower than on 2026-12-14. In the prefix format, `q03`/`pay-migrate` scored 0.7937 then and 0.694 now. `q56`/`app-build-sign` scored 0.7907 then and 0.640 now. The largest change between two runs was 0.0004 then, so the move is not noise. The embedding changed.
The dimension does not show this: the server reported 768 on 2026-12-14 and reports 768 now. The server metric `graphann_embedder_info` names backend `openai` and model `smartrouter/embeddings`. That name is a gateway alias, so the model behind it can change while the name and the dimension stay the same. Which model was behind it on each date is not known.

### Provenance

Commit `bea0b78`. Server `v4.172.4` (`648074a1`). Corpus: evaluation set v2 (60 memories, dev 18 answered and 12 unanswered queries, `holdout2` 19 and 14) and the 32-query set. Client `graphann-client-go` v0.17.0. Every run used a throwaway `eval-` tenant and deleted it.

### Scores on dev (metadata format, run 1)

| group | n | min | p25 | median | p75 | max |
|-------|---|-----|-----|--------|-----|-----|
| relevant pairs | 26 | 0.643 | 0.684 | 0.716 | 0.771 | 0.824 |
| irrelevant pairs | 574 | 0.449 | 0.563 | 0.593 | 0.620 | 0.820 |
| top score of an unanswered query | 12 | 0.550 | 0.614 | 0.643 | 0.680 | 0.820 |

Noise: two runs of each format on dev. The largest change of a pair was 0.0033, and about 9 of 10 pairs changed.

### Rule and choice (dev and the 32-query set)

The rule is the margin rule of GRAPH-425: floor = (lowest correct score) - 3 x (largest change), rounded down to two decimals.
The lowest correct score is 0.622, query `tz` of the 32-query set. It passes a floor of 0.622 and fails 0.623. On dev the lowest is 0.640. The floor is 0.612, rounded down to 0.61.

A relative rule (floor 0.55 to 0.60, and at most 0.05 to 0.15 below the top score) dropped one or more expected memories in every variant that was tried, and did not reduce junk below the absolute floor. It was rejected.

### Result at 0.61

`holdout2` ran after the floor was fixed, once per format. `lost` is an answered query for which recall returns no expected memory. Junk is an unanswered query that returns a result.

| set | format | lost | expected memories returned | junk | irrelevant pairs above the floor | MRR@5 |
|-----|--------|------|----------------------------|------|----------------------------------|-------|
| dev | metadata | 0 of 18 | 26 of 26 | 10 of 12 | 179 of 574 | 0.852 |
| dev | prefix | 0 of 18 | 26 of 26 | 9 of 12 | 184 of 574 | 0.852 |
| `holdout2` | metadata | 0 of 19 | 25 of 25 | 10 of 14 | 174 of 635 | 0.974 |
| `holdout2` | prefix | 0 of 19 | 25 of 25 | 10 of 14 | 198 of 635 | 0.974 |

At 0.77 the same runs lose 12 (dev) and 17 to 18 (`holdout2`) answers, with 1 and 0 junk queries. The 32-query set gives MRR@5 0.96 at 0.61, the same as with no floor, and junk 0.

The false-positive rate is high. No score floor separates the groups: an unanswered dev query reaches 0.820, above most correct memories. A floor of 0.65 would cut dev junk to 5 or 6 of 12, but it loses `tz` and `vue` of the 32-query set.

The floor of forget candidates and related memories (0.35) is below every score of these runs, so it now removes nothing. This change does not move it.

### Guard against the next model change

`testdata/recall_floor.json` holds the provenance and five canary pairs with their scores. `TestRecallFloorMatchesItsRecord` runs offline and fails when the constant and the record disagree. `TestEvalRecallCanary` needs `GRAPHANN_EVAL=1` and a live server. It fails when a canary score moves by more than three times the noise. CI has no live server, so CI does not run the canary.
`TestEvalSet` now uses the metadata format by default and applies its dev check to both formats. Before, the check skipped the default format of the tools.
