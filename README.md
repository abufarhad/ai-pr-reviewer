# ai-pr-reviewer

An AI code reviewer for GitHub PRs. When someone opens or updates a PR into `dev`, it reviews the diff with an LLM and posts **one PR review with inline comments**, with GitHub suggestion blocks the author can apply in one click.

It's written in Go and uses only the standard library, so it has no dependencies and builds in seconds in CI.

## What it does

- Reviews for bugs, security, concurrency and resource leaks, data and performance (N+1, missing transactions), and breaking API or migration changes. It skips formatting nits.
- Sends the model the **annotated diff plus the full file after the change**, so it can see context such as callers, struct fields and imports.
- Posts comments only on lines GitHub accepts. Findings it can't place on a line go into a collapsible section of the summary.
- **Incremental:** on each new push it reviews only the commits added since its last review, so nobody gets duplicate comments. Force-pushes fall back to a full review.
- Skips drafts, lock files, `vendor/`, mocks, images, swag docs, and any file with a `Code generated ... DO NOT EDIT` header (sqlc, protoc, mockgen).
- Reads optional team rules from `.github/ai-review.md` in the reviewed repo.
- Always posts as `COMMENT`. It never approves or blocks a PR; humans still decide.
- Works with Claude (default) or any OpenAI-compatible API: OpenAI, OpenRouter, Groq, or a self-hosted Ollama or vLLM.

## Setup (once)

1. Push this repo to GitHub as `abufarhad/ai-pr-reviewer` and tag a release:
   ```bash
   git tag v1 && git push origin v1
   ```
   If the repo is **private**, open it on GitHub and go to Settings > Actions > General > Access, then allow access from repositories in your org or account.
2. In each service repo (or once at the org level), add the secret `ANTHROPIC_API_KEY`.
3. Copy `examples/ai-review.yml` to `.github/workflows/ai-review.yml` in each service repo.
4. Optional: copy `examples/ai-review-guidelines.md` to `.github/ai-review.md` and edit it for that service.

From then on, every PR targeting `dev` gets reviewed automatically. To skip one, add the label `skip-ai-review`.

## Options

| Input | Default | Notes |
|---|---|---|
| `anthropic-api-key` / `openai-api-key` | | Provide one of the two |
| `provider` | auto | `anthropic` or `openai` |
| `model` | `claude-sonnet-5-5` | Required when the provider is `openai` |
| `base-url` | provider default | e.g. `https://openrouter.ai/api/v1`, `http://my-ollama:11434/v1` |
| `min-severity` | `minor` | `critical`, `major`, `minor`, `nit` |
| `max-comments` | `25` | Extra findings go into the summary |
| `ignore` | | Comma-separated globs: `*.sql`, `migrations/**`, `**/testdata/**` |
| `full-review` | `false` | `true` re-reviews the whole PR on every push |

## Run locally

```bash
export GITHUB_TOKEN=$(gh auth token) ANTHROPIC_API_KEY=sk-ant-...
go run . -repo your-org/ms-order -pr 123 -dry-run   # prints the review, posts nothing
go run . -repo your-org/ms-order -pr 123            # posts it
go run . -repo your-org/ms-order -pr 123 -full      # ignore previous reviews
```

## Notes

- **PRs from forks** don't get repository secrets, so they won't be reviewed. Internal team branches are unaffected.
- **Cost:** a PR costs one LLM call per roughly 120K characters of diff plus context. A typical small PR is one call.
- **Privacy:** the PR's code is sent to the LLM provider you configure. Use a self-hosted model through `base-url` if code can't leave your infrastructure.

## Layout

```
main.go      config, flow (fetch > filter > batch > review > post)
github.go    GitHub REST client (PR, files, compare, contents, reviews)
llm.go       Anthropic + OpenAI-compatible clients with retry
diff.go      patch parsing, line mapping, ignore globs, batching
review.go    prompt, JSON parsing, comment and summary rendering
action.yml   composite GitHub Action
```
