package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type Finding struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	StartLine  int    `json:"start_line,omitempty"`
	Severity   string `json:"severity"`
	Category   string `json:"category"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Suggestion string `json:"suggestion,omitempty"`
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
- Each diff line starts with its line number in the NEW file, then "+" (added), " " (context) or "-" (removed, no number).
- "line" must be a numbered line from the diff, preferably an added line. For a multi-line issue set "start_line" and "line" to the range (same hunk).
- "suggestion" is optional: the exact replacement code for lines start_line..line (or just line), no markdown fences, correct indentation. Only include it when you are confident it compiles and is a drop-in replacement.
- Severity: "critical" (must fix: security hole, data loss, crash in prod), "major" (likely bug or serious problem), "minor" (should fix), "nit" (small improvement).
- Keep "body" short and concrete: what is wrong, why it matters, how to fix.
- "summary": 2 to 4 sentences on what this change does and its overall risk.`

const jsonInstruction = `Respond with ONLY this JSON, no other text:
{"summary": "...", "findings": [{"path": "...", "line": 0, "start_line": 0, "severity": "major", "category": "bug|security|concurrency|performance|api|maintainability|tests", "title": "...", "body": "...", "suggestion": "..."}]}
If there are no issues, return an empty findings array.`

const basePrompt = "You are a senior software engineer reviewing a pull request for your team.\n\n" + reviewRules + "\n\n" + jsonInstruction

func SystemPrompt(guidelines string) string {
	if strings.TrimSpace(guidelines) == "" {
		return basePrompt
	}
	return basePrompt + "\n\nTeam guidelines for this repository (follow them, and flag violations):\n" + guidelines
}

func UserPrompt(pr *PullRequest, files []FileItem, incremental bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "PR #%d: %s\nBranch: %s -> %s\n", pr.Number, pr.Title, pr.Head.Ref, pr.Base.Ref)
	if d := strings.TrimSpace(pr.Body); d != "" {
		fmt.Fprintf(&b, "Description:\n%s\n", truncate(d, 3000))
	}
	if incremental {
		b.WriteString("\nThis PR was reviewed before. The diffs below only contain the NEW commits since that review.\n")
	}
	for _, f := range files {
		fmt.Fprintf(&b, "\n### FILE: %s (%s)\n<diff>\n%s</diff>\n", f.Path, f.Status, f.Diff)
		if f.Content != "" {
			fmt.Fprintf(&b, "<full_file_after_change>\n%s\n</full_file_after_change>\n", f.Content)
		}
	}
	return b.String()
}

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

// BuildComments turns findings into inline comments on valid diff lines.
// Findings that cannot be placed inline (or exceed max) are returned as outside.
func BuildComments(findings []Finding, valid map[string]map[int]int, minSeverity string, max int) ([]ReviewComment, []Finding) {
	minRank := rank(minSeverity)
	sort.SliceStable(findings, func(i, j int) bool { return rank(findings[i].Severity) > rank(findings[j].Severity) })

	var inline []ReviewComment
	var outside []Finding
	seen := map[string]bool{}
	for _, f := range findings {
		if rank(f.Severity) < minRank || strings.TrimSpace(f.Body) == "" {
			continue
		}
		key := fmt.Sprintf("%s:%d:%s", f.Path, f.Line, f.Title)
		if seen[key] {
			continue
		}
		seen[key] = true

		lines := valid[f.Path]
		hunk, ok := lines[f.Line]
		if !ok || len(inline) >= max {
			outside = append(outside, f)
			continue
		}
		c := ReviewComment{Path: f.Path, Line: f.Line, Side: "RIGHT", finding: f}
		if f.StartLine > 0 && f.StartLine < f.Line {
			if h, ok := lines[f.StartLine]; ok && h == hunk {
				c.StartLine, c.StartSide = f.StartLine, "RIGHT"
			} else {
				f.Suggestion = "" // range not placeable, suggestion would replace wrong lines
			}
		}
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
	if f.Category != "" {
		fmt.Fprintf(&b, " · %s", f.Category)
	}
	if f.Title != "" {
		fmt.Fprintf(&b, ": %s", f.Title)
	}
	fmt.Fprintf(&b, "\n\n%s", strings.TrimSpace(f.Body))
	if withSuggestion && strings.TrimSpace(f.Suggestion) != "" {
		fmt.Fprintf(&b, "\n\n```suggestion\n%s\n```", strings.TrimRight(f.Suggestion, "\n"))
	}
	return b.String()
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
			fmt.Fprintf(&b, "**`%s:%d`** %s\n\n", f.Path, f.Line, commentBody(f, false))
		}
		b.WriteString("</details>\n")
	}

	b.WriteString("\n<sub>Automated review. Verify before acting; reply or resolve as you would with a human reviewer.</sub>\n")
	b.WriteString(marker(head))
	return b.String()
}
