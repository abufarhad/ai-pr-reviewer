// Command ai-pr-reviewer reviews a GitHub pull request with an LLM and posts
// the findings as one PR review with inline comments.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Owner, Repo string
	PR          int

	GitHubToken string
	GitHubAPI   string

	Provider string // anthropic | openai
	Model    string
	APIKey   string
	BaseURL  string

	MinSeverity string
	MaxComments int
	Ignore      []string
	DryRun      bool
	FullReview  bool
}

var defaultIgnore = []string{
	"vendor/**", "**/mocks/**", "*.pb.go", "*_gen.go", "*.gen.go",
	"go.sum", "*.lock", "package-lock.json", "pnpm-lock.yaml",
	"*.min.js", "*.svg", "*.png", "*.jpg", "*.jpeg", "*.gif", "*.ico", "*.pdf",
	"docs/docs.go", "docs/swagger.json", "docs/swagger.yaml",
}

func main() {
	log.SetFlags(0)
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if err := run(ctx, cfg); err != nil {
		log.Fatalf("review failed: %v", err)
	}
}

func loadConfig() (Config, error) {
	repo := flag.String("repo", os.Getenv("GITHUB_REPOSITORY"), "owner/repo")
	pr := flag.Int("pr", envInt("PR_NUMBER", 0), "pull request number")
	dry := flag.Bool("dry-run", envBool("DRY_RUN"), "print the review instead of posting it")
	full := flag.Bool("full", envBool("FULL_REVIEW"), "review the whole PR even if it was reviewed before")
	flag.Parse()

	if *pr == 0 {
		*pr = prFromEvent(os.Getenv("GITHUB_EVENT_PATH"))
	}
	owner, name, ok := strings.Cut(*repo, "/")
	if !ok || owner == "" || name == "" {
		return Config{}, errors.New("set -repo owner/repo or GITHUB_REPOSITORY")
	}
	if *pr == 0 {
		return Config{}, errors.New("set -pr or PR_NUMBER (or run from a pull_request event)")
	}

	cfg := Config{
		Owner: owner, Repo: name, PR: *pr,
		GitHubToken: os.Getenv("GITHUB_TOKEN"),
		GitHubAPI:   envOr("GITHUB_API_URL", "https://api.github.com"),
		Provider:    os.Getenv("LLM_PROVIDER"),
		Model:       os.Getenv("LLM_MODEL"),
		BaseURL:     os.Getenv("LLM_BASE_URL"),
		MinSeverity: envOr("MIN_SEVERITY", "minor"),
		MaxComments: envInt("MAX_COMMENTS", 25),
		Ignore:      append(defaultIgnore, splitList(os.Getenv("REVIEW_IGNORE"))...),
		DryRun:      *dry,
		FullReview:  *full,
	}
	if cfg.GitHubToken == "" && !cfg.DryRun {
		return cfg, errors.New("GITHUB_TOKEN is required")
	}

	if cfg.Provider == "" {
		switch {
		case os.Getenv("ANTHROPIC_API_KEY") != "":
			cfg.Provider = "anthropic"
		case os.Getenv("OPENAI_API_KEY") != "":
			cfg.Provider = "openai"
		default:
			return cfg, errors.New("set ANTHROPIC_API_KEY or OPENAI_API_KEY")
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
			return cfg, errors.New("LLM_MODEL is required for the openai provider")
		}
	default:
		return cfg, fmt.Errorf("unknown LLM_PROVIDER %q (use anthropic or openai)", cfg.Provider)
	}
	return cfg, nil
}

func run(ctx context.Context, cfg Config) error {
	gh := NewGitHub(cfg.GitHubAPI, cfg.GitHubToken)
	llm := NewLLM(cfg)

	pr, err := gh.GetPR(ctx, cfg.Owner, cfg.Repo, cfg.PR)
	if err != nil {
		return fmt.Errorf("get PR: %w", err)
	}
	if pr.Draft {
		log.Printf("PR #%d is a draft, skipping", pr.Number)
		return nil
	}
	head := pr.Head.SHA

	prFiles, err := gh.ListPRFiles(ctx, cfg.Owner, cfg.Repo, cfg.PR)
	if err != nil {
		return fmt.Errorf("list PR files: %w", err)
	}
	// Lines that GitHub accepts inline comments on (the PR's full diff).
	valid := map[string]map[int]int{}
	for _, f := range prFiles {
		if f.Patch != "" {
			valid[f.Filename] = ParsePatch(f.Patch).Lines
		}
	}

	// Incremental mode: only review what changed since our last review.
	toReview, incremental := prFiles, false
	if !cfg.FullReview {
		if last := gh.LastReviewedSHA(ctx, cfg.Owner, cfg.Repo, cfg.PR); last == head {
			log.Printf("head %s already reviewed, nothing to do", short(head))
			return nil
		} else if last != "" {
			files, err := gh.Compare(ctx, cfg.Owner, cfg.Repo, last, head)
			if err != nil {
				log.Printf("incremental compare failed (%v), reviewing the full PR", err)
			} else {
				toReview, incremental = onlyPRFiles(files, valid), true
				log.Printf("incremental review: %s..%s", short(last), short(head))
			}
		}
	}

	guidelines, _ := gh.GetContent(ctx, cfg.Owner, cfg.Repo, ".github/ai-review.md", head)

	var items []FileItem
	for _, f := range toReview {
		if f.Status == "removed" || f.Patch == "" || Ignored(f.Filename, cfg.Ignore) {
			continue
		}
		item := FileItem{Path: f.Filename, Status: f.Status, Diff: ParsePatch(f.Patch).Annotated}
		if content, err := gh.GetContent(ctx, cfg.Owner, cfg.Repo, f.Filename, head); err == nil {
			if IsGenerated(content) {
				continue
			}
			if len(content) <= maxContextFileBytes {
				item.Content = content
			}
		} else if IsGenerated(f.Patch) {
			continue
		}
		items = append(items, item)
	}

	if len(items) == 0 {
		log.Printf("no reviewable files")
		return post(ctx, gh, cfg, head, ReviewResult{Summary: "No reviewable changes (only ignored, generated, or removed files)."}, nil)
	}

	var all ReviewResult
	batches := Batch(items, maxBatchChars)
	for i, b := range batches {
		log.Printf("reviewing batch %d/%d (%d files) with %s", i+1, len(batches), len(b), cfg.Model)
		out, err := llm.Complete(ctx, SystemPrompt(guidelines), UserPrompt(pr, b, incremental))
		if err != nil {
			return fmt.Errorf("llm batch %d: %w", i+1, err)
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

	return post(ctx, gh, cfg, head, all, valid)
}

func post(ctx context.Context, gh *GitHub, cfg Config, head string, res ReviewResult, valid map[string]map[int]int) error {
	inline, outside := BuildComments(res.Findings, valid, cfg.MinSeverity, cfg.MaxComments)
	body := ReviewBody(res, inline, outside, head)

	if cfg.DryRun {
		fmt.Println(body)
		for _, c := range inline {
			fmt.Printf("\n--- %s:%d ---\n%s\n", c.Path, c.Line, c.Body)
		}
		return nil
	}

	err := gh.CreateReview(ctx, cfg.Owner, cfg.Repo, cfg.PR, head, body, inline)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == 422 && len(inline) > 0 {
		// A line GitHub refused; fall back to putting everything in the body.
		log.Printf("inline comments rejected (%s), posting as a single comment", apiErr.Body)
		body = ReviewBody(res, nil, append(commentsAsFindings(inline), outside...), head)
		err = gh.CreateReview(ctx, cfg.Owner, cfg.Repo, cfg.PR, head, body, nil)
	}
	if err != nil {
		return fmt.Errorf("post review: %w", err)
	}
	log.Printf("posted review with %d inline comments", len(inline))
	return nil
}

func onlyPRFiles(files []PRFile, valid map[string]map[int]int) []PRFile {
	var out []PRFile
	for _, f := range files {
		if _, ok := valid[f.Filename]; ok {
			out = append(out, f)
		}
	}
	return out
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
