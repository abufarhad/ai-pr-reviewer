# ai-pr-reviewer

An AI code reviewer for GitHub PRs. When someone opens or updates a PR into `dev`, it reviews the diff with an LLM and posts **one PR review with inline comments**, with GitHub suggestion blocks the author can apply in one click.

It's written in Go and uses only the standard library, so it has no dependencies and builds in seconds in CI. The same binary also runs as an **MCP server**, so you can ask Claude to review a PR directly.

## How it reviews

**1. Understand the codebase.** It downloads the repository at the PR's head commit (one tarball request, no checkout needed) and indexes it with Go's own parser: every package, file, type, function and method signature, plus README, CLAUDE.md, AGENTS.md and `docs/`. From that repo map and the docs, a first model call writes an **architecture brief**: what the service does, its layers (handler > service > repository), key types, data flow, and the conventions a change must follow. The brief is cached. To write it yourself, commit `.github/ai-review-architecture.md` and that file is used instead.

**2. Understand the PR.** Description, commit messages, every changed file and, for large PRs, an overview pass across all diffs.

**3. Review each file in context.** The model gets the architecture brief, the repo map, the diff with line numbers, the full file, and **related code from the rest of the repo**:
- definitions (with doc comments) of every function, type and constant the changed lines use, even from other packages
- callers and other uses of every function or type the change modifies

So it can catch a change that breaks a caller in another package, violates a contract documented elsewhere, bypasses your layering, or duplicates a helper that already exists.

## What it does

- Reviews for bugs, security, concurrency and resource leaks, data and performance (N+1, missing transactions), and breaking API or migration changes. It skips formatting nits.
- **Understands the PR before judging it:** the model gets the description, commit messages, the list of every changed file, each diff with line numbers, and the full file after the change. For large PRs that need several calls, a first pass over all files writes an overview that every later call receives.
- **Comments on the exact line:** every finding cites a line number *and* quotes that line's code. If the number is slightly off, the comment is moved to the line that actually contains the quoted code. Multi-line ranges are supported.
- **Can comment on deleted lines** too (a removed nil check, a dropped validation), not just added ones.
- Findings that can't be placed on a diff line go into a collapsible section of the summary instead of being lost.
- **Short, actionable comments:** a title, one or two sentences on what breaks, and a code example of the fix. When the fix replaces the commented lines, it is a GitHub suggestion the author applies in one click; otherwise it is a short **Fix:** snippet.

Example comment:

> 🟠 **Major**: Error from Save ignored
>
> If the insert fails, the API still returns 201 and the order is lost.
>
> **Fix:**
> ```go
> if err := s.repo.Save(ctx, o); err != nil {
> 	return fmt.Errorf("save order: %w", err)
> }
> ```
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

## Use it from Claude (MCP server)

The same binary is an MCP server, so Claude can review PRs on request ("review acme/ms-order#42"). It exposes three tools:

| Tool | What it does |
|---|---|
| `get_pr_for_review` | Read-only. Returns the diff with line numbers, full file context, team guidelines and the review rubric. **Claude does the review itself, so no LLM key is needed.** |
| `post_pr_review` | Posts Claude's findings as one GitHub review with inline comments and suggestions. It checks every line against the diff. Supports `dry_run`. |
| `review_pr` | Runs the full pipeline with the server's own LLM key, the same way the GitHub Action does. |
| `search_code` | Regex search across the whole repo at the PR head (optional path glob). Claude uses it to find callers, implementations and existing helpers. |
| `read_repo_file` | Reads any file in the repo at the PR head, with line numbers. |

With these, Claude can read the codebase itself before reviewing: `get_pr_for_review` returns the docs, repo map and related code, and Claude can open anything else it needs.

`pr` accepts a PR URL, `owner/repo#123`, or a number plus `repo`. A GitHub token is read from `GITHUB_TOKEN`, or from `gh auth token` if you're logged in with the GitHub CLI.

### Install

```bash
go install github.com/abufarhad/ai-pr-reviewer@latest
```

### Claude Code

```bash
claude mcp add ai-pr-reviewer -- ai-pr-reviewer mcp
# or with an explicit token:
claude mcp add ai-pr-reviewer -e GITHUB_TOKEN=ghp_xxx -- ai-pr-reviewer mcp
```

### Claude Desktop

Add the server to `claude_desktop_config.json` (Settings > Developer > Edit Config), then restart:

```json
{
  "mcpServers": {
    "ai-pr-reviewer": {
      "command": "/Users/you/go/bin/ai-pr-reviewer",
      "args": ["mcp"],
      "env": { "GITHUB_TOKEN": "ghp_xxx" }
    }
  }
}
```

### claude.ai custom connector (hosted, for your team)

claude.ai connects from the cloud, so the server needs a public HTTPS URL:

```bash
docker build -t ai-pr-reviewer .
docker run -p 8080:8080 \
  -e GITHUB_TOKEN=ghp_xxx \
  -e MCP_AUTH_TOKEN=$(openssl rand -hex 24) \
  ai-pr-reviewer
```

Deploy it anywhere with HTTPS (Fly.io, Railway, Cloud Run, or your Kubernetes cluster behind an ingress). Then in claude.ai, add a custom connector with the URL `https://your-host/mcp/<MCP_AUTH_TOKEN>`. Clients that can send headers can use `https://your-host/mcp` with `Authorization: Bearer <MCP_AUTH_TOKEN>` instead.

**Always set `MCP_AUTH_TOKEN` when hosting.** Anyone who can reach the server can post reviews using its GitHub token. Use a fine-grained token limited to your repos, with *Pull requests: read and write* and *Contents: read*.

## Run locally (CLI)

Set `REPO_DIR=/path/to/checkout` to use a local clone (checked out at the PR head) instead of downloading the tarball.


```bash
export GITHUB_TOKEN=$(gh auth token) ANTHROPIC_API_KEY=sk-ant-...
go run . -repo your-org/ms-order -pr 123 -dry-run   # prints the review, posts nothing
go run . -repo your-org/ms-order -pr 123            # posts it
go run . -repo your-org/ms-order -pr 123 -full      # ignore previous reviews
```

## Notes

- **PRs from forks** don't get repository secrets, so they won't be reviewed. Internal team branches are unaffected.
- **Cost:** one cached architecture call per codebase version, plus one review call per roughly 150K characters of diff and context. A typical small PR is 2 calls.
- **Languages:** repo map, definitions and callers are Go-aware. Other languages get the file list, docs, full changed files and `search_code`.
- **Privacy:** the PR's code is sent to the LLM provider you configure. Use a self-hosted model through `base-url` if code can't leave your infrastructure.

## Layout

```
main.go      CLI, config, pipeline (Prepare > ReviewWithLLM > Publish)
codebase.go  repo loading (tarball/dir), Go AST index, repo map, docs, related code, search
mcp.go       MCP server: stdio + Streamable HTTP, 3 tools
github.go    GitHub REST client (PR, files, compare, contents, reviews)
llm.go       Anthropic + OpenAI-compatible clients with retry
diff.go      patch parsing, line mapping, ignore globs, batching
review.go    prompt, JSON parsing, comment and summary rendering
action.yml   composite GitHub Action
Dockerfile   hosted MCP server image
```
