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
