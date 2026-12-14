# Retrieval experiments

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
