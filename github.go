package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type GitHub struct {
	api, token string
	http       *http.Client
}

type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string { return fmt.Sprintf("github %d: %s", e.Status, e.Body) }

type PullRequest struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Draft  bool   `json:"draft"`
	Head   struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type PRFile struct {
	Filename string `json:"filename"`
	Status   string `json:"status"`
	Patch    string `json:"patch"`
}

type ReviewComment struct {
	Path      string `json:"path"`
	Body      string `json:"body"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`

	finding Finding // kept for fallback rendering
}

func NewGitHub(api, token string) *GitHub {
	return &GitHub{api: strings.TrimRight(api, "/"), token: token, http: &http.Client{Timeout: 60 * time.Second}}
}

func (g *GitHub) do(ctx context.Context, method, path, accept string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.api+path, body)
	if err != nil {
		return err
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &APIError{Status: resp.StatusCode, Body: truncate(string(data), 500)}
	}
	switch o := out.(type) {
	case nil:
		return nil
	case *string:
		*o = string(data)
		return nil
	default:
		return json.Unmarshal(data, out)
	}
}

func (g *GitHub) GetPR(ctx context.Context, owner, repo string, n int) (*PullRequest, error) {
	var pr PullRequest
	err := g.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, n), "", nil, &pr)
	return &pr, err
}

func (g *GitHub) ListPRFiles(ctx context.Context, owner, repo string, n int) ([]PRFile, error) {
	var all []PRFile
	for page := 1; page <= 30; page++ {
		var files []PRFile
		p := fmt.Sprintf("/repos/%s/%s/pulls/%d/files?per_page=100&page=%d", owner, repo, n, page)
		if err := g.do(ctx, "GET", p, "", nil, &files); err != nil {
			return nil, err
		}
		all = append(all, files...)
		if len(files) < 100 {
			break
		}
	}
	return all, nil
}

// ListCommitSubjects returns the first line of each commit message (max 100).
func (g *GitHub) ListCommitSubjects(ctx context.Context, owner, repo string, n int) ([]string, error) {
	var commits []struct {
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	p := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?per_page=100", owner, repo, n)
	if err := g.do(ctx, "GET", p, "", nil, &commits); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(commits))
	for _, c := range commits {
		subject, _, _ := strings.Cut(c.Commit.Message, "\n")
		out = append(out, truncate(strings.TrimSpace(subject), 200))
	}
	return out, nil
}

// Compare returns files changed between two commits. It fails when the
// branch was force-pushed (base is no longer an ancestor of head).
func (g *GitHub) Compare(ctx context.Context, owner, repo, base, head string) ([]PRFile, error) {
	var out struct {
		Status string   `json:"status"`
		Files  []PRFile `json:"files"`
	}
	p := fmt.Sprintf("/repos/%s/%s/compare/%s...%s", owner, repo, base, head)
	if err := g.do(ctx, "GET", p, "", nil, &out); err != nil {
		return nil, err
	}
	if out.Status != "ahead" {
		return nil, fmt.Errorf("compare status %q", out.Status)
	}
	return out.Files, nil
}

// GetContent returns a file's raw content at ref.
func (g *GitHub) GetContent(ctx context.Context, owner, repo, path, ref string) (string, error) {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	p := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s", owner, repo, strings.Join(segs, "/"), url.QueryEscape(ref))
	var s string
	err := g.do(ctx, "GET", p, "application/vnd.github.raw", nil, &s)
	return s, err
}

var markerRe = regexp.MustCompile(`<!-- ai-reviewer:sha=([0-9a-f]{7,40}) -->`)

func marker(sha string) string { return fmt.Sprintf("<!-- ai-reviewer:sha=%s -->", sha) }

// LastReviewedSHA finds the head SHA recorded by our most recent review.
func (g *GitHub) LastReviewedSHA(ctx context.Context, owner, repo string, n int) string {
	last := ""
	for page := 1; page <= 10; page++ {
		var reviews []struct {
			Body string `json:"body"`
		}
		p := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100&page=%d", owner, repo, n, page)
		if err := g.do(ctx, "GET", p, "", nil, &reviews); err != nil {
			return last
		}
		for _, r := range reviews {
			if m := markerRe.FindStringSubmatch(r.Body); m != nil {
				last = m[1]
			}
		}
		if len(reviews) < 100 {
			break
		}
	}
	return last
}

func (g *GitHub) CreateReview(ctx context.Context, owner, repo string, n int, commit, body string, comments []ReviewComment) error {
	if comments == nil {
		comments = []ReviewComment{}
	}
	payload := map[string]any{
		"commit_id": commit,
		"body":      body,
		"event":     "COMMENT",
		"comments":  comments,
	}
	return g.do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repo, n), "", payload, nil)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
