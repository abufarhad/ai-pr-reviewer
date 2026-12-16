package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Finding struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	StartLine  int    `json:"start_line,omitempty"`
	Side       string `json:"side,omitempty"` // RIGHT (new code, default) or LEFT (removed line)
	Code       string `json:"code,omitempty"` // exact text of the commented line, used to re-anchor
	Severity   string `json:"severity"`
	Category   string `json:"category"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Suggestion string `json:"suggestion,omitempty"`
	Fix        string `json:"fix,omitempty"` // short example of the fix when it is not a drop-in replacement
}

type ReviewResult struct {
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

var severityRank = map[string]int{"critical": 4, "major": 3, "minor": 2, "nit": 1}
var severityIcon = map[string]string{"critical": "🔴", "major": "🟠", "minor": "🟡", "nit": "⚪"}

func rank(s string) int {
	if r, ok := severityRank[strings.ToLower(s)]; ok {
		return r
	}
	return 2
}

const reviewRules = `Focus on problems that matter, in this order:
1. Bugs and wrong behaviour: logic errors, nil/null dereference, off-by-one, wrong error handling, ignored errors, broken edge cases.
2. Security: injection (SQL, command), missing auth/permission checks, secrets in code, unsafe input handling, data leaks in logs or responses.
3. Concurrency and resources: data races, goroutine/connection/file leaks, missing context propagation or cancellation, deadlocks, unbounded growth.
4. Data and performance: N+1 queries, missing indexes implied by new queries, missing transactions, loading unbounded rows, inefficient loops on hot paths.
5. API and compatibility: breaking changes to public APIs, DB migrations that lock tables or lose data, changed behaviour callers rely on.
6. Maintainability, only when clearly worth it: confusing code, duplicated logic, missing tests for risky logic.

Rules:
- Only report real, specific issues you can justify from the code shown. No praise, no generic advice, no restating what the code does.
- Skip pure formatting and anything a linter or gofmt would catch.
- If unsure whether something is a bug, say what you would verify instead of asserting it.
- Understand before judging. You get, in this order: an architecture brief of the whole codebase, a map of the repository (packages, files, declarations), the PR description and commits, and for each changed file its diff, its full content and related code from elsewhere in the repo (definitions the change uses, and callers of what it changes). Work out what the change is trying to do and how it fits the codebase before writing any finding.
- Use the codebase context: flag changes that break or silently change behaviour for callers shown in the related code, that bypass the layering or conventions described in the brief, or that duplicate a helper that already exists in the repo map. Name the other file when you rely on it.
- Related code from other files is context only: do not anchor findings on it.
- Diff line format: added "   12 + code", unchanged "   13   code", removed "  o40 - code" (o40 = line 40 of the OLD file).
- Anchor every finding on the exact line where the problem is (the line a developer must change), never on a function signature or blank line when the issue is inside the body.
  - For added or unchanged code: "line" = its number, "side" = "RIGHT".
  - For a problem caused by REMOVING code (deleted nil check, lost validation, dropped error handling): "line" = the o-number without the "o", "side" = "LEFT".
  - For a multi-line issue set "start_line" and "line" to the range, both in the same hunk and same side.
  - "code" = the exact text of the "line" line copied from the diff (without the number and marker). It is used to verify the anchor, so copy it precisely.
- Do not invent line numbers. An issue that is not on any diff line (e.g. a needed change in an untouched file) goes in a finding with line 0; it is shown in the summary.
- Every finding must show how to fix it, with code:
  - "suggestion": when the fix is a drop-in replacement of lines start_line..line (RIGHT side only): the exact new code for those lines, original indentation, no markdown fences. The author can apply it with one click, so it must compile.
  - "fix": otherwise (fix spans other lines or files, or the finding is on a removed line): a SHORT code example of the solution, at most 8 lines, no markdown fences. Show only the relevant lines, not the whole function.
  - Give one of the two, not both.
- Severity: "critical" (must fix: security hole, data loss, crash in prod), "major" (likely bug or serious problem), "minor" (should fix), "nit" (small improvement).
- Be to the point. "title": under 10 words. "body": 1 or 2 short sentences: what is wrong and what breaks. No filler ("Consider...", "It might be good to..."), no restating the code, no explaining the fix in prose when the code shows it.
- "summary": at most 3 short sentences: what this change does and its overall risk.`

const jsonInstruction = `Respond with ONLY this JSON, no other text:
{"summary": "...", "findings": [{"path": "...", "line": 0, "start_line": 0, "side": "RIGHT", "code": "exact text of line", "severity": "major", "category": "bug|security|concurrency|performance|api|maintainability|tests", "title": "...", "body": "...", "suggestion": "...", "fix": "..."}]}
If there are no issues, return an empty findings array.`

const basePrompt = "You are a senior software engineer reviewing a pull request for your team.\n\n" + reviewRules + "\n\n" + jsonInstruction

func SystemPrompt(guidelines string) string {
	if strings.TrimSpace(guidelines) == "" {
		return basePrompt
	}
	return basePrompt + "\n\nTeam guidelines for this repository (follow them, and flag violations):\n" + guidelines
}

// UserPrompt renders the PR context plus the files of one batch. overview is
// an optional first-pass summary of the whole PR (for multi-batch PRs).
func UserPrompt(job *Job, files []FileItem, overview string) string {
	pr := job.PR
	var b strings.Builder
	if a := strings.TrimSpace(job.Arch); a != "" {
		b.WriteString("## Codebase architecture brief\n" + a + "\n\n")
	}
	if m := strings.TrimSpace(job.RepoMap); m != "" {
		b.WriteString("## Repository map (at PR head)\n" + m + "\n\n")
	}
	b.WriteString("## Pull request\n")
	fmt.Fprintf(&b, "PR #%d: %s\nBranch: %s -> %s\n", pr.Number, pr.Title, pr.Head.Ref, pr.Base.Ref)
	if d := strings.TrimSpace(pr.Body); d != "" {
		fmt.Fprintf(&b, "\nDescription:\n%s\n", truncate(d, 3000))
	}
	if len(job.Commits) > 0 {
		b.WriteString("\nCommits:\n")
		for _, c := range job.Commits {
			b.WriteString("- " + c + "\n")
		}
	}
	if len(job.AllFiles) > 0 {
		b.WriteString("\nAll files changed in this PR:\n")
		for _, f := range job.AllFiles {
			b.WriteString("- " + f + "\n")
		}
	}
	if o := strings.TrimSpace(overview); o != "" {
		b.WriteString("\nPR overview (from a first pass over every file; use it to understand how these files fit in):\n" + o + "\n")
	}
	if job.Incremental {
		b.WriteString("\nThis PR was reviewed before. The diffs below only contain the NEW commits since that review.\n")
	}
	if len(files) < len(job.Items) {
		fmt.Fprintf(&b, "\nReview ONLY the %d file(s) below; the other files are reviewed separately.\n", len(files))
	}
	for _, f := range files {
		fmt.Fprintf(&b, "\n### FILE: %s (%s)\n<diff>\n%s</diff>\n", f.Path, f.Status, f.Diff)
		if f.Content != "" {
			fmt.Fprintf(&b, "<full_file_after_change>\n%s\n</full_file_after_change>\n", f.Content)
		}
		if f.Related != "" {
			fmt.Fprintf(&b, "<related_code_elsewhere_in_repo>\n%s</related_code_elsewhere_in_repo>\n", f.Related)
		}
	}
	return b.String()
}

const architecturePrompt = `You are a staff engineer onboarding a code reviewer to this repository. From the repository map (packages, files, declaration signatures) and the docs, write an architecture brief, at most about 60 lines of markdown bullets:
- what the project does
- layout: what each main directory or package is responsible for, and the layering (e.g. handler -> service -> repository)
- key types, interfaces and entry points
- how data flows for a typical request or job
- conventions a change must follow: error handling, logging, DB access and transactions, auth and permissions, config, testing, naming
- external dependencies (databases, queues, caches, other services)
Only state what the material supports; say "unclear" rather than guessing.`

// Architecture returns a brief of the whole codebase: the team's own
// .github/ai-review-architecture.md if present, else an LLM pass over the
// repo map and docs, cached on disk by content.
func Architecture(ctx context.Context, llm LLM, model string, cb *Codebase) string {
	if s := strings.TrimSpace(cb.Text[".github/ai-review-architecture.md"]); s != "" {
		return s
	}
	docs := cb.Docs(maxArchInput / 4)
	in := "## Docs\n" + docs + "\n\n## Repository map\n" + cb.RepoMap(maxArchInput-len(docs))
	sum := sha256.Sum256([]byte(model + "\x00" + in))
	cache := filepath.Join(cacheRoot(), "arch-"+hex.EncodeToString(sum[:8])+".md")
	if b, err := os.ReadFile(cache); err == nil {
		return string(b)
	}
	log.Printf("understanding the codebase (architecture pass over %d files)", len(cb.Files))
	out, err := llm.Complete(ctx, architecturePrompt, in)
	if err != nil {
		log.Printf("architecture pass failed (%v), continuing without it", err)
		return ""
	}
	os.WriteFile(cache, []byte(out), 0o644)
	return out
}

const overviewPrompt = `You are a senior software engineer about to review a pull request. Read the whole change and write a short overview a reviewer can use as context while reviewing each file separately. Plain text bullets, at most 12:
- what the PR is trying to do
- the main pieces changed and how the files relate (who calls what, new types, changed signatures, schema changes)
- risky areas a reviewer should check carefully, naming the file
No findings, no line numbers, no praise.`

func ParseResult(s string) (ReviewResult, error) {
	var r ReviewResult
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return r, errors.New("no JSON object in response")
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &r); err != nil {
		return r, err
	}
	return r, nil
}

// BuildComments turns findings into inline comments anchored on diff lines.
// Findings that cannot be placed inline (or exceed max) are returned as outside.
func BuildComments(findings []Finding, valid map[string]PatchInfo, minSeverity string, max int) ([]ReviewComment, []Finding) {
	minRank := rank(minSeverity)
	sort.SliceStable(findings, func(i, j int) bool { return rank(findings[i].Severity) > rank(findings[j].Severity) })

	var inline []ReviewComment
	var outside []Finding
	seen := map[string]bool{}
	for _, f := range findings {
		if rank(f.Severity) < minRank || strings.TrimSpace(f.Body) == "" {
			continue
		}
		patch, known := valid[f.Path]
		hunk, ok := 0, false
		if known {
			hunk, ok = patch.Anchor(&f)
		}
		key := fmt.Sprintf("%s:%s:%d:%s", f.Path, f.Side, f.Line, f.Title)
		if seen[key] {
			continue
		}
		seen[key] = true

		if !ok || len(inline) >= max {
			outside = append(outside, f)
			continue
		}
		c := ReviewComment{Path: f.Path, Line: f.Line, Side: f.Side}
		if f.StartLine > 0 && f.StartLine < f.Line {
			lines := patch.Lines
			if f.Side == "LEFT" {
				lines = patch.Old
			}
			if h, ok := lines[f.StartLine]; ok && h == hunk {
				c.StartLine, c.StartSide = f.StartLine, f.Side
			} else {
				f.demoteSuggestion() // range not placeable: one-click apply would replace wrong lines
			}
		}
		c.finding = f
		c.Body = commentBody(f, true)
		inline = append(inline, c)
	}
	return inline, outside
}

func commentBody(f Finding, withSuggestion bool) string {
	sev := strings.ToLower(f.Severity)
	icon := severityIcon[sev]
	if icon == "" {
		icon = "🟡"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s **%s**", icon, strings.ToUpper(sev[:min(1, len(sev))])+sev[min(1, len(sev)):])
	if f.Title != "" {
		fmt.Fprintf(&b, ": %s", f.Title)
	}
	if body := strings.TrimSpace(f.Body); body != "" {
		fmt.Fprintf(&b, "\n\n%s", body)
	}
	switch suggestion, fix := strings.TrimRight(f.Suggestion, "\n "), strings.TrimRight(f.Fix, "\n "); {
	case suggestion != "" && withSuggestion:
		fmt.Fprintf(&b, "\n\n```suggestion\n%s\n```", suggestion)
	case suggestion != "" || fix != "":
		if fix == "" {
			fix = suggestion // outside the diff: show it as a plain example
		}
		fmt.Fprintf(&b, "\n\n**Fix:**\n```%s\n%s\n```", codeLang(f.Path), fix)
	}
	return b.String()
}

// demoteSuggestion turns a suggestion that can't be applied in one click
// into a plain fix example, so the fix is not lost.
func (f *Finding) demoteSuggestion() {
	if f.Fix == "" {
		f.Fix = f.Suggestion
	}
	f.Suggestion = ""
}

// codeLang picks a markdown code fence language from the file extension.
func codeLang(p string) string {
	switch ext := strings.TrimPrefix(filepath.Ext(p), "."); ext {
	case "go", "py", "java", "kt", "rs", "rb", "php", "sql", "sh", "yaml", "json", "proto", "swift", "scala", "c", "cpp", "tsx", "jsx":
		return ext
	case "yml":
		return "yaml"
	case "ts":
		return "typescript"
	case "js":
		return "javascript"
	case "h", "cc", "hpp":
		return "cpp"
	case "cs":
		return "csharp"
	}
	return ""
}

func commentsAsFindings(cs []ReviewComment) []Finding {
	out := make([]Finding, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.finding)
	}
	return out
}

func ReviewBody(res ReviewResult, inline []ReviewComment, outside []Finding, head string) string {
	var b strings.Builder
	b.WriteString("## 🤖 AI Review\n\n")
	if s := strings.TrimSpace(res.Summary); s != "" {
		b.WriteString(s + "\n\n")
	}

	counts := map[string]int{}
	for _, c := range inline {
		counts[strings.ToLower(c.finding.Severity)]++
	}
	for _, f := range outside {
		counts[strings.ToLower(f.Severity)]++
	}
	if len(inline)+len(outside) == 0 {
		b.WriteString("✅ No issues found.\n")
	} else {
		var parts []string
		for _, s := range []string{"critical", "major", "minor", "nit"} {
			if counts[s] > 0 {
				parts = append(parts, fmt.Sprintf("%s %d %s", severityIcon[s], counts[s], s))
			}
		}
		b.WriteString("**Findings:** " + strings.Join(parts, " · ") + "\n")
	}

	if len(outside) > 0 {
		b.WriteString("\n<details><summary>Findings not attached to a diff line</summary>\n\n")
		for _, f := range outside {
			loc := f.Path
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
			}
			fmt.Fprintf(&b, "**`%s`** %s\n\n", loc, commentBody(f, false))
		}
		b.WriteString("</details>\n")
	}

	b.WriteString("\n<sub>Automated review. Verify before acting; reply or resolve as you would with a human reviewer.</sub>\n")
	b.WriteString(marker(head))
	return b.String()
}
