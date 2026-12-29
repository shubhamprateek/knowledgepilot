# KnowledgePilot

A mobile-friendly AI-native document workspace in Go. Upload a text-readable
PDF, DOCX, TXT or Markdown file, index it asynchronously, and ask questions
across selected documents. Answers include exact retrieved passages and a
read-only tool execution timeline.

**Status:** Initial single-workspace MVP. No paid cloud services, live AI
accounts, GPU rentals or deployments are provisioned by this repository.
Mock inference is the default: it returns an extractive answer rather than
pretending to be a real LLM.

## Architecture

    Static UI (Go server or GitHub Pages)
               | REST + workspace access token (TLS remotely)
               v
        Go HTTP API --- PostgreSQL + pgvector
               |        private documents, chunks, allowance ledger
               |
        Ingestion worker -> parser -> page chunks -> embeddings
               |
        Agent orchestrator -> bounded read-only tool registry
               |              search + read retrieved passages
               v
        Model adapter: mock or explicit hosted-free
        Groq gpt-oss-20b + Cloudflare Qwen3-Embedding-0.6B

The database is the durable queue and index; original file bytes are retained
only until indexing succeeds or terminally fails. No object store is needed
for this bounded prototype. Larger deployments should isolate parsers in
resource-limited containers and use authenticated object storage.

## Local development: zero hosted inference

Requires Go 1.25+, PostgreSQL with pgvector, and pdftotext (Poppler) for PDF
extraction. Start a disposable local database using Compose:

    export KP_DEMO_DB_PASSWORD="$(openssl rand -hex 24)"
    docker compose up -d db
    export KP_DATABASE_URL="postgres://kp:${KP_DEMO_DB_PASSWORD}@127.0.0.1:55432/knowledgepilot_demo?sslmode=disable"
    go run .

Open http://127.0.0.1:8080. Connect to the same origin, upload a synthetic
file, wait for Ready, select it and ask. Mock mode uses deterministic
token-hash vectors and extractive answers. Different embedding profiles
require a new empty database and reindex; the app rejects mixed profiles.

Public GitHub Pages can publish the docs/ directory without a build step.
It serves the static interface only. Connect the exact HTTPS private backend
origin and its workspace access token to use document features. Pages does not
store or process documents, run Go, or hold secrets. The app token is held
in browser session memory rather than local storage.

## Hosted-free integration (optional, off by default)

Use exclusively provider free-plan accounts with **no payment method, paid
credits, automatic upgrades or paid overage**. Free quotas and models may
change. Application limits cannot guarantee billing behavior on an unverified
provider account. If excess usage does not hard-stop, leave hosted mode off.
Do not reuse a paid organization key.

Exact HTTPS provider endpoints have no redirects or paid fallbacks. The
database reserves allowance before each attempted call, including failures:
40 chat and 60 embedding calls/day, conservative serialized request byte
budgets (180,000 chat, 240,000 embedding, with extra chat output allowance).
These are safety throttles, not exact provider billing. The orchestrator
caps model turns at three and additional tool calls at three; completion
tokens at 1,200. HTTP 402/429 stops the request.

Runtime environment variables (values only in private backend secrets):

| Variable | Purpose |
|---|---|
| KP_DATABASE_URL | Dedicated PostgreSQL URL; verified TLS remotely |
| KP_ACCESS_TOKEN | Random private workspace token, 24+ bytes |
| KP_ALLOWED_HOST | Exact API hostname, including port if used |
| KP_UI_ORIGIN | Optional exact HTTPS frontend origin, no path |
| KP_AI_MODE | mock (default) or hosted-free |
| KP_FREE_ACCOUNTS_CONFIRMED | Explicit true after verifying free-only accounts |
| GROQ_API_KEY | Groq free account API key |
| CLOUDFLARE_ACCOUNT_ID | Cloudflare account identifier |
| CLOUDFLARE_API_TOKEN | Cloudflare token scoped to AI inference |

Provider tokens and database credentials stay server-side; never enter
them in GitHub Pages, URL, source code, committed env files, Docker image,
screenshot or logs. Only retrieved chunks and questions are sent to hosted
inference. Upload only material permitted to be shared with these providers;
open weights alone do not imply data privacy. For sensitive documents use
mock mode, or develop a private Ollama/vLLM adapter later.

Free-hosting candidate: GitHub Pages (static client), Render Free Docker
web service (Go), dedicated Neon Free database (pgvector). Check plan quotas
at setup and do not attach billing, paid disks, or workers. Render free
instances sleep; the in-process worker runs while awake, and unfinished jobs
resume on the next wake. No artificial keepalive requests. No such services
are created by the application.

References:
- [Groq gpt-oss-20b](https://console.groq.com/docs/model/openai/gpt-oss-20b)
- [Groq limits](https://console.groq.com/docs/rate-limits)
- [Cloudflare pricing](https://developers.cloudflare.com/workers-ai/platform/pricing/)
- [Cloudflare Qwen embeddings](https://developers.cloudflare.com/workers-ai/models/qwen3-embedding-0.6b/)
- [GitHub Pages](https://docs.github.com/en/pages/getting-started-with-github-pages/what-is-github-pages)
- [Render Free](https://render.com/docs/free)
- [Neon plans](https://neon.com/docs/introduction/plans)

## Implementation and boundaries

- 20 documents, 2 MiB/file, 100 pages, 180 chunks/document, 900 Unicode code
  points/chunk with overlap. PDF extraction has fixed arguments, private
  temp file, bounded output and timeout; no OCR. DOCX reads bounded main
  document XML only, never extracts embedded files.
- Content hash deduplication; transactional claims with row locks, lease and
  version fencing. Index publication is atomic after commit. Failed files
  can be deleted and reuploaded. At-least-once ingestion, not exactly-once.
- Single dedicated workspace, authenticated remotely; exact Host and CORS
  checks and bounded requests. No multi-tenant claim.
- Exact pgvector cosine and full-text search with reciprocal rank fusion and
  selected-document filter. Similarity threshold is heuristic, not a
  calibrated confidence score. No ANN index or performance guarantee.
- Typed read-only handlers: search documents, read retrieved passage. No
  arbitrary SQL, shell or network execution. Untrusted document text is
  explicitly separated from instructions. Final cited IDs must resolve to
  retrieved evidence. This is not a guarantee of claim entailment.
- Each question is independent; answer and trace return together. Streaming,
  conversational history, richer tool set, reranking and evaluation next.
- Delete removes document and chunks transactionally. Provider requests
  already sent and backups cannot be recalled.

## Test

    go test -race ./...
    go vet ./...
    go build .
    node --check docs/app.js

For integration testing, create a fresh disposable loopback PostgreSQL
database named knowledgepilot_test_... with pgvector available. Supply its
URL using KP_TEST_DATABASE_URL; never use an existing private database.
Tests verify deduplication, indexing, search scope, deletion, lease fences,
concurrent allowance enforcement, auth and CORS. Provider contract tests
use mock HTTP transport, never real keys or live inference.
