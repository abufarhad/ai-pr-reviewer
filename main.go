// Command ai-pr-reviewer reviews GitHub pull requests with an LLM and posts
// the findings as one PR review with inline comments.
//
//	ai-pr-reviewer -repo owner/repo -pr 123 [-dry-run] [-full]   CLI / GitHub Action
//	ai-pr-reviewer mcp [-http :8080]                             MCP server (stdio or HTTP)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	GitHubToken string
	GitHubAPI   string

	Provider string // anthropic | openai
	Model    string
	APIKey   string
	BaseURL  string
	LLMErr   error // set when no usable LLM is configured

	MinSeverity string
	MaxComments int
	Ignore      []string
}

var defaultIgnore = []string{
	"vendor/**", "**/mocks/**", "*.pb.go", "*_gen.go", "*.gen.go",
	"go.sum", "*.lock", "package-lock.json", "pnpm-lock.yaml",
	"*.min.js", "*.svg", "*.png", "*.jpg", "*.jpeg", "*.gif", "*.ico", "*.pdf",
	"docs/docs.go", "docs/swagger.json", "docs/swagger.yaml",
}

func main() {
	log.SetFlags(0)
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		runMCP(os.Args[2:])
		return
	}
	if err := runCLI(); err != nil {
		log.Fatalf("review failed: %v", err)
	}
}

func runCLI() error {
	repo := flag.String("repo", os.Getenv("GITHUB_REPOSITORY"), "owner/repo")
	prNum := flag.Int("pr", envInt("PR_NUMBER", 0), "pull request number")
	dry := flag.Bool("dry-run", envBool("DRY_RUN"), "print the review instead of posting it")
	full := flag.Bool("full", envBool("FULL_REVIEW"), "review the whole PR even if it was reviewed before")
	flag.Parse()

	if *prNum == 0 {
		*prNum = prFromEvent(os.Getenv("GITHUB_EVENT_PATH"))
	}
	owner, name, ok := strings.Cut(*repo, "/")
	if !ok || owner == "" || name == "" {
		return errors.New("set -repo owner/repo or GITHUB_REPOSITORY")
	}
	if *prNum == 0 {
		return errors.New("set -pr or PR_NUMBER (or run from a pull_request event)")
	}
	cfg := loadConfig()
	if cfg.GitHubToken == "" && !*dry {
		return errors.New("GITHUB_TOKEN is required")
	}
	if cfg.LLMErr != nil {
		return cfg.LLMErr
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	gh := NewGitHub(cfg.GitHubAPI, cfg.GitHubToken)

	job, err := Prepare(ctx, cfg, gh, owner, name, *prNum, *full)
	if err != nil {
		return err
	}
	if job.PR.Draft {
		log.Printf("PR #%d is a draft, skipping", *prNum)
		return nil
	}
	if job.UpToDate {
		log.Printf("head %s already reviewed, nothing to do", short(job.Head()))
		return nil
	}
	res, err := ReviewWithLLM(ctx, NewLLM(cfg), cfg.Model, job)
	if err != nil {
		return err
	}
	out, err := Publish(ctx, cfg, gh, owner, name, *prNum, job.Head(), res, job.Valid, *dry)
	if err != nil {
		return err
	}
	if *dry {
		fmt.Println(out)
	} else {
		log.Print(out)
	}
	return nil
}

// loadConfig reads everything except the target PR from the environment.
func loadConfig() Config {
	cfg := Config{
		GitHubToken: githubToken(),
		GitHubAPI:   envOr("GITHUB_API_URL", "https://api.github.com"),
		Provider:    os.Getenv("LLM_PROVIDER"),
		Model:       os.Getenv("LLM_MODEL"),
		BaseURL:     os.Getenv("LLM_BASE_URL"),
		MinSeverity: envOr("MIN_SEVERITY", "minor"),
		MaxComments: envInt("MAX_COMMENTS", 25),
		Ignore:      append(defaultIgnore, splitList(os.Getenv("REVIEW_IGNORE"))...),
	}
	if cfg.Provider == "" {
		switch {
		case os.Getenv("ANTHROPIC_API_KEY") != "":
			cfg.Provider = "anthropic"
		case os.Getenv("OPENAI_API_KEY") != "":
			cfg.Provider = "openai"
		default:
			cfg.LLMErr = errors.New("no LLM configured: set ANTHROPIC_API_KEY or OPENAI_API_KEY")
			return cfg
		}
	}
	switch cfg.Provider {
	case "anthropic":
		cfg.APIKey = os.Getenv("ANTHROPIC_API_KEY")
		if cfg.Model == "" {
			cfg.Model = "claude-sonnet-5-5"
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.anthropic.com"
		}
	case "openai":
		cfg.APIKey = os.Getenv("OPENAI_API_KEY")
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.openai.com/v1"
		}
		if cfg.Model == "" {
			cfg.LLMErr = errors.New("LLM_MODEL is required for the openai provider")
		}
	default:
		cfg.LLMErr = fmt.Errorf("unknown LLM_PROVIDER %q (use anthropic or openai)", cfg.Provider)
	}
	return cfg
}

// Job is everything needed to review one PR.
type Job struct {
	PR          *PullRequest
	Valid       map[string]PatchInfo // commentable lines per file (full PR diff)
	Commits     []string             // commit message subjects
	AllFiles    []string             // every changed file with status, for context
	Items       []FileItem           // files to review
	Skipped     []string             // ignored or generated files
	Guidelines  string               // .github/ai-review.md
	Codebase    *Codebase            // whole repository at head (nil if it could not be loaded)
	RepoMap     string               // compact map of the repository for review prompts
	Arch        string               // architecture brief (LLM pass, cached, or team-written)
	Incremental bool
	UpToDate    bool // head already reviewed
}

func (j *Job) Head() string { return j.PR.Head.SHA }

func Prepare(ctx context.Context, cfg Config, gh *GitHub, owner, repo string, n int, full bool) (*Job, error) {
	pr, err := gh.GetPR(ctx, owner, repo, n)
	if err != nil {
		return nil, fmt.Errorf("get PR: %w", err)
	}
	job := &Job{PR: pr}
	head := pr.Head.SHA

	prFiles, err := gh.ListPRFiles(ctx, owner, repo, n)
	if err != nil {
		return nil, fmt.Errorf("list PR files: %w", err)
	}
	job.Valid = validLines(prFiles)
	for _, f := range prFiles {
		job.AllFiles = append(job.AllFiles, fmt.Sprintf("%s (%s)", f.Filename, f.Status))
	}
	job.Commits, _ = gh.ListCommitSubjects(ctx, owner, repo, n)

	toReview := prFiles
	if !full {
		if last := gh.LastReviewedSHA(ctx, owner, repo, n); last == head {
			job.UpToDate = true
			return job, nil
		} else if last != "" {
			files, err := gh.Compare(ctx, owner, repo, last, head)
			if err != nil {
				log.Printf("incremental compare failed (%v), reviewing the full PR", err)
			} else {
				toReview, job.Incremental = onlyPRFiles(files, job.Valid), true
				log.Printf("incremental review: %s..%s", short(last), short(head))
			}
		}
	}

	// Understand the whole repository, not just the diff.
	if cb, err := LoadCodebase(ctx, gh, owner, repo, head); err != nil {
		log.Printf("could not load the codebase (%v); reviewing with diff context only", err)
	} else {
		job.Codebase = cb
		job.RepoMap = cb.RepoMap(maxPromptRepoMap)
		log.Printf("loaded codebase: %d files, %d Go declarations", len(cb.Files), len(cb.Defs))
	}

	if job.Codebase != nil {
		job.Guidelines = job.Codebase.Text[".github/ai-review.md"]
	} else {
		job.Guidelines, _ = gh.GetContent(ctx, owner, repo, ".github/ai-review.md", head)
	}

	for _, f := range toReview {
		if f.Status == "removed" || f.Patch == "" {
			continue
		}
		if Ignored(f.Filename, cfg.Ignore) {
			job.Skipped = append(job.Skipped, f.Filename)
			continue
		}
		patch := ParsePatch(f.Patch)
		item := FileItem{Path: f.Filename, Status: f.Status, Diff: patch.Annotated}
		var content string
		var err error
		if text, ok := job.Codebase.file(f.Filename); ok {
			content = text
		} else {
			content, err = gh.GetContent(ctx, owner, repo, f.Filename, head)
		}
		if (err == nil && IsGenerated(content)) || (err != nil && IsGenerated(f.Patch)) {
			job.Skipped = append(job.Skipped, f.Filename)
			continue
		}
		if err == nil && len(content) <= maxContextFileBytes {
			item.Content = content
		}
		if job.Codebase != nil {
			item.Related = job.Codebase.Related(f.Filename, patch.Added)
		}
		job.Items = append(job.Items, item)
	}
	return job, nil
}

func ReviewWithLLM(ctx context.Context, llm LLM, model string, job *Job) (ReviewResult, error) {
	var all ReviewResult
	if len(job.Items) == 0 {
		all.Summary = "No reviewable changes (only ignored, generated, or removed files)."
		return all, nil
	}
	// Understand the codebase first: architecture brief from the repo map and docs.
	if job.Codebase != nil {
		job.Arch = Architecture(ctx, llm, model, job.Codebase)
	}

	batches := Batch(job.Items, maxBatchChars)

	// Large PRs are reviewed in several calls. A first pass over every diff
	// gives each call an understanding of the whole change.
	overview := ""
	if len(batches) > 1 {
		log.Printf("understanding pass over %d files", len(job.Items))
		var diffs []FileItem
		for _, it := range job.Items {
			diffs = append(diffs, FileItem{Path: it.Path, Status: it.Status, Diff: truncate(it.Diff, 20_000)})
		}
		in := UserPrompt(job, diffs, "")
		if out, err := llm.Complete(ctx, overviewPrompt, truncate(in, maxBatchChars)); err == nil {
			overview = out
		} else {
			log.Printf("understanding pass failed (%v), continuing without it", err)
		}
	}

	for i, b := range batches {
		log.Printf("reviewing batch %d/%d (%d files) with %s", i+1, len(batches), len(b), model)
		out, err := llm.Complete(ctx, SystemPrompt(job.Guidelines), UserPrompt(job, b, overview))
		if err != nil {
			return all, fmt.Errorf("llm batch %d: %w", i+1, err)
		}
		res, err := ParseResult(out)
		if err != nil {
			log.Printf("batch %d: could not parse model output: %v", i+1, err)
			continue
		}
		if res.Summary != "" {
			all.Summary = strings.TrimSpace(all.Summary + "\n\n" + res.Summary)
		}
		all.Findings = append(all.Findings, res.Findings...)
	}
	return all, nil
}

// Publish posts the review (or renders it when dryRun) and returns a
// human-readable report of what was posted.
func Publish(ctx context.Context, cfg Config, gh *GitHub, owner, repo string, n int, head string, res ReviewResult, valid map[string]PatchInfo, dryRun bool) (string, error) {
	inline, outside := BuildComments(res.Findings, valid, cfg.MinSeverity, cfg.MaxComments)
	body := ReviewBody(res, inline, outside, head)

	if dryRun {
		var b strings.Builder
		b.WriteString("DRY RUN, nothing posted.\n\n" + body)
		for _, c := range inline {
			fmt.Fprintf(&b, "\n\n--- inline %s:%d ---\n%s", c.Path, c.Line, c.Body)
		}
		return b.String(), nil
	}

	err := gh.CreateReview(ctx, owner, repo, n, head, body, inline)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == 422 && len(inline) > 0 {
		log.Printf("inline comments rejected (%s), posting as a single comment", apiErr.Body)
		body = ReviewBody(res, nil, append(commentsAsFindings(inline), outside...), head)
		inline, outside = nil, append(commentsAsFindings(inline), outside...)
		err = gh.CreateReview(ctx, owner, repo, n, head, body, nil)
	}
	if err != nil {
		return "", fmt.Errorf("post review: %w", err)
	}
	return fmt.Sprintf("Posted review on %s/%s#%d: %d inline comments, %d in summary.\nhttps://github.com/%s/%s/pull/%d",
		owner, repo, n, len(inline), len(outside), owner, repo, n), nil
}

func validLines(files []PRFile) map[string]PatchInfo {
	valid := map[string]PatchInfo{}
	for _, f := range files {
		if f.Patch != "" {
			valid[f.Filename] = ParsePatch(f.Patch)
		}
	}
	return valid
}

func onlyPRFiles(files []PRFile, valid map[string]PatchInfo) []PRFile {
	var out []PRFile
	for _, f := range files {
		if _, ok := valid[f.Filename]; ok {
			out = append(out, f)
		}
	}
	return out
}

// githubToken uses GITHUB_TOKEN / GH_TOKEN, else the logged-in gh CLI.
func githubToken() string {
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if t := os.Getenv(k); t != "" {
			return t
		}
	}
	if out, err := exec.Command("gh", "auth", "token").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func prFromEvent(path string) int {
	if path == "" {
		return 0
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var ev struct {
		Number      int `json:"number"`
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return 0
	}
	if ev.PullRequest.Number != 0 {
		return ev.PullRequest.Number
	}
	return ev.Number
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}

func envBool(k string) bool {
	b, _ := strconv.ParseBool(os.Getenv(k))
	return b
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
