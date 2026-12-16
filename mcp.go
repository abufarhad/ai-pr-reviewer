package main

// Minimal MCP server (JSON-RPC 2.0) over stdio or Streamable HTTP.
// Stdlib only; implements initialize, ping, tools/list and tools/call.

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const serverVersion = "1.0.0"

var supportedProtocols = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type mcpServer struct {
	cfg Config
	gh  *GitHub
}

func runMCP(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	addr := fs.String("http", "", "serve Streamable HTTP on this address (e.g. :8080) instead of stdio")
	_ = fs.Parse(args)

	cfg := loadConfig()
	if cfg.GitHubToken == "" {
		log.Print("warning: no GitHub token (set GITHUB_TOKEN or run `gh auth login`); private repos will fail")
	}
	s := &mcpServer{cfg: cfg, gh: NewGitHub(cfg.GitHubAPI, cfg.GitHubToken)}

	if *addr == "" {
		if err := s.serveStdio(os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	token := os.Getenv("MCP_AUTH_TOKEN")
	if token == "" {
		log.Print("warning: MCP_AUTH_TOKEN not set; anyone who can reach this server can post reviews as your GitHub token")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("/mcp", s.httpHandler(token))
	mux.HandleFunc("/mcp/", s.httpHandler(token))
	log.Printf("MCP server listening on %s (endpoint /mcp)", *addr)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// serveStdio reads newline-delimited JSON-RPC messages. Stdout carries
// protocol messages only; logs go to stderr.
func (s *mcpServer) serveStdio(in io.Reader, out io.Writer) error {
	var mu sync.Mutex
	enc := json.NewEncoder(out)
	r := bufio.NewReaderSize(in, 1<<20)
	var wg sync.WaitGroup
	for {
		line, err := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var req rpcReq
			if jerr := json.Unmarshal(line, &req); jerr != nil {
				mu.Lock()
				enc.Encode(rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}})
				mu.Unlock()
			} else {
				wg.Add(1)
				go func() { // tool calls can take minutes; don't block pings
					defer wg.Done()
					if resp := s.handle(context.Background(), req); resp != nil {
						mu.Lock()
						enc.Encode(resp)
						mu.Unlock()
					}
				}()
			}
		}
		if err != nil {
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *mcpServer) httpHandler(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token != "" && !authorized(r, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req rpcReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 10<<20)).Decode(&req); err != nil {
			writeJSON(w, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}})
			return
		}
		resp := s.handle(r.Context(), req)
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, resp)
	}
}

// authorized accepts "Authorization: Bearer <token>" or the token as the
// last path segment (/mcp/<token>), for clients that only take a URL.
func authorized(r *http.Request, token string) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if got == "" || got == r.Header.Get("Authorization") {
		got = strings.TrimPrefix(r.URL.Path, "/mcp/")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *mcpServer) handle(ctx context.Context, req rpcReq) *rpcResp {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	result, err := s.dispatch(ctx, req)
	if isNotification {
		return nil
	}
	resp := &rpcResp{JSONRPC: "2.0", ID: req.ID}
	if err != nil {
		resp.Error = err
	} else {
		resp.Result = result
	}
	return resp
}

func (s *mcpServer) dispatch(ctx context.Context, req rpcReq) (any, *rpcErr) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := supportedProtocols[0]
		for _, v := range supportedProtocols {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "ai-pr-reviewer", "version": serverVersion},
			"instructions": "Reviews GitHub pull requests with whole-codebase context. To review a PR yourself: call get_pr_for_review, " +
				"use search_code and read_repo_file to understand the surrounding code, analyse the change, " +
				"show the findings to the user, then call post_pr_review if they want them posted. " +
				"review_pr runs the server's own configured LLM instead.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": toolDefs()}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcErr{-32602, "invalid params"}
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		text, err := s.callTool(ctx, p.Name, p.Arguments)
		if err != nil {
			return toolResult(err.Error(), true), nil
		}
		return toolResult(text, false), nil
	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return nil, nil
		}
		return nil, &rpcErr{-32601, "method not found: " + req.Method}
	}
}

func toolResult(text string, isErr bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	}
}

// ---- tools ----

var targetProps = map[string]any{
	"pr":   map[string]any{"type": "string", "description": "PR URL (https://github.com/owner/repo/pull/123), \"owner/repo#123\", or just the number when repo is given"},
	"repo": map[string]any{"type": "string", "description": "owner/repo; optional when pr is a URL or owner/repo#N"},
}

func props(extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range targetProps {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func toolDefs() []map[string]any {
	onlyNew := map[string]any{"type": "boolean", "description": "Only include commits pushed since the last AI review (default false: whole PR)"}
	dryRun := map[string]any{"type": "boolean", "description": "Render the review without posting it"}
	finding := map[string]any{
		"type":     "object",
		"required": []string{"path", "line", "severity", "body"},
		"properties": map[string]any{
			"path":       map[string]any{"type": "string"},
			"line":       map[string]any{"type": "integer", "description": "Line number from the diff: new-file number for added/unchanged lines, or the o-number (without 'o') for removed lines; 0 if not on a diff line"},
			"start_line": map[string]any{"type": "integer", "description": "Start of a multi-line range in the same hunk and side"},
			"side":       map[string]any{"type": "string", "enum": []string{"RIGHT", "LEFT"}, "description": "RIGHT for added/unchanged code (default), LEFT for a removed line"},
			"code":       map[string]any{"type": "string", "description": "Exact text of the commented line, copied from the diff; used to fix the anchor if the number is off"},
			"severity":   map[string]any{"type": "string", "enum": []string{"critical", "major", "minor", "nit"}},
			"category":   map[string]any{"type": "string", "description": "bug, security, concurrency, performance, api, maintainability, tests"},
			"title":      map[string]any{"type": "string"},
			"body":       map[string]any{"type": "string", "description": "What is wrong, why it matters, how to fix"},
			"suggestion": map[string]any{"type": "string", "description": "Drop-in replacement code for start_line..line (one-click apply), no fences"},
			"fix":        map[string]any{"type": "string", "description": "Short code example of the fix (max 8 lines) when it is not a drop-in replacement, no fences"},
		},
	}
	return []map[string]any{
		{
			"name":        "get_pr_for_review",
			"title":       "Get PR for review",
			"description": "Fetch a GitHub PR prepared for code review, with whole-codebase context: project docs, a repository map of every package and declaration, and for each changed file its annotated diff, full content, and related code elsewhere in the repo (definitions it uses, callers of what it changes). Also returns team guidelines and the review rubric. Large PRs are split into parts.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"pr"}, "properties": props(map[string]any{
				"only_new": onlyNew,
				"part":     map[string]any{"type": "integer", "description": "Part number for large PRs (default 1)"},
			})},
			"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": true},
		},
		{
			"name":        "post_pr_review",
			"title":       "Post PR review",
			"description": "Post findings to a GitHub PR as one review (event COMMENT, never approve/block). Findings on valid diff lines become inline comments with optional one-click suggestions; others go into the summary. Show findings to the user before posting.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"pr", "summary", "findings"}, "properties": props(map[string]any{
				"summary":  map[string]any{"type": "string", "description": "2 to 4 sentences on what the PR does and its risk"},
				"findings": map[string]any{"type": "array", "items": finding},
				"dry_run":  dryRun,
			})},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true},
		},
		{
			"name":        "review_pr",
			"title":       "Review PR with configured LLM",
			"description": "Run the full automated review with the server's configured LLM (ANTHROPIC_API_KEY or OPENAI_API_KEY) and post it, same as the GitHub Action. Use dry_run to preview.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"pr"}, "properties": props(map[string]any{
				"only_new": onlyNew,
				"dry_run":  dryRun,
			})},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true},
		},
		{
			"name":        "search_code",
			"title":       "Search the codebase",
			"description": "Search the repository at the PR's head commit with a regular expression (falls back to literal text). Use it to find callers, implementations, existing helpers and conventions before judging a change.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"pr", "query"}, "properties": props(map[string]any{
				"query":       map[string]any{"type": "string", "description": "Go regexp, e.g. `func \\(s \\*OrderService\\)` or `SaveOrder\\(`"},
				"path_glob":   map[string]any{"type": "string", "description": "Optional path filter, e.g. `internal/**` or `*.sql`"},
				"max_results": map[string]any{"type": "integer", "description": "Default 50, max 200"},
			})},
			"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": true},
		},
		{
			"name":        "read_repo_file",
			"title":       "Read a repository file",
			"description": "Read any file of the repository at the PR's head commit, with line numbers (up to 800 lines per call).",
			"inputSchema": map[string]any{"type": "object", "required": []string{"pr", "path"}, "properties": props(map[string]any{
				"path":       map[string]any{"type": "string", "description": "Path from the repo root, e.g. internal/service/order.go"},
				"start_line": map[string]any{"type": "integer"},
				"end_line":   map[string]any{"type": "integer"},
			})},
			"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": true},
		},
	}
}

type toolArgs struct {
	Repo     string          `json:"repo"`
	PR       json.RawMessage `json:"pr"`
	OnlyNew  bool            `json:"only_new"`
	DryRun   bool            `json:"dry_run"`
	Part     int             `json:"part"`
	Summary  string          `json:"summary"`
	Findings []Finding       `json:"findings"`
	Query    string          `json:"query"`
	PathGlob string          `json:"path_glob"`
	MaxHits  int             `json:"max_results"`
	Path     string          `json:"path"`
	Start    int             `json:"start_line"`
	End      int             `json:"end_line"`
}

var (
	prURLRe   = regexp.MustCompile(`github\.com/([\w.-]+)/([\w.-]+)/pull/(\d+)`)
	prShortRe = regexp.MustCompile(`^([\w.-]+)/([\w.-]+)#(\d+)$`)
)

func parseTarget(repo string, pr json.RawMessage) (owner, name string, n int, err error) {
	raw := strings.TrimSpace(string(pr))
	var s string
	if json.Unmarshal(pr, &s) == nil {
		raw = strings.TrimSpace(s)
	}
	raw = strings.TrimPrefix(raw, "#")
	if m := prURLRe.FindStringSubmatch(raw); m != nil {
		n, _ = strconv.Atoi(m[3])
		return m[1], m[2], n, nil
	}
	if m := prShortRe.FindStringSubmatch(raw); m != nil {
		n, _ = strconv.Atoi(m[3])
		return m[1], m[2], n, nil
	}
	n, err = strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return "", "", 0, fmt.Errorf("invalid pr %q: use a PR URL, owner/repo#N, or a number with repo", raw)
	}
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" {
		return "", "", 0, errors.New("repo (owner/repo) is required when pr is a number")
	}
	return owner, name, n, nil
}

func (s *mcpServer) callTool(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	var a toolArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %v", err)
		}
	}
	owner, repo, n, err := parseTarget(a.Repo, a.PR)
	if err != nil {
		return "", err
	}

	switch name {
	case "get_pr_for_review":
		job, err := Prepare(ctx, s.cfg, s.gh, owner, repo, n, !a.OnlyNew)
		if err != nil {
			return "", err
		}
		return renderForReview(owner, repo, job, a.Part), nil

	case "post_pr_review":
		pr, err := s.gh.GetPR(ctx, owner, repo, n)
		if err != nil {
			return "", fmt.Errorf("get PR: %w", err)
		}
		files, err := s.gh.ListPRFiles(ctx, owner, repo, n)
		if err != nil {
			return "", fmt.Errorf("list PR files: %w", err)
		}
		cfg := s.cfg
		cfg.MinSeverity = "nit" // the caller already chose what to report
		res := ReviewResult{Summary: a.Summary, Findings: a.Findings}
		return Publish(ctx, cfg, s.gh, owner, repo, n, pr.Head.SHA, res, validLines(files), a.DryRun)

	case "review_pr":
		if s.cfg.LLMErr != nil {
			return "", fmt.Errorf("%v. Alternatively, call get_pr_for_review and review it yourself, then post_pr_review", s.cfg.LLMErr)
		}
		job, err := Prepare(ctx, s.cfg, s.gh, owner, repo, n, !a.OnlyNew)
		if err != nil {
			return "", err
		}
		if job.UpToDate {
			return fmt.Sprintf("Head %s was already reviewed. Call again with only_new=false to review the whole PR.", short(job.Head())), nil
		}
		res, err := ReviewWithLLM(ctx, NewLLM(s.cfg), s.cfg.Model, job)
		if err != nil {
			return "", err
		}
		return Publish(ctx, s.cfg, s.gh, owner, repo, n, job.Head(), res, job.Valid, a.DryRun)

	case "search_code", "read_repo_file":
		pr, err := s.gh.GetPR(ctx, owner, repo, n)
		if err != nil {
			return "", fmt.Errorf("get PR: %w", err)
		}
		cb, err := LoadCodebase(ctx, s.gh, owner, repo, pr.Head.SHA)
		if err != nil {
			return "", fmt.Errorf("load codebase: %w", err)
		}
		if name == "read_repo_file" {
			return cb.ReadFile(a.Path, a.Start, a.End)
		}
		if strings.TrimSpace(a.Query) == "" {
			return "", errors.New("query is required")
		}
		maxHits := a.MaxHits
		if maxHits <= 0 {
			maxHits = 50
		}
		return cb.Search(a.Query, a.PathGlob, min(maxHits, 200))
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

const mcpPartChars = 150_000

func renderForReview(owner, repo string, job *Job, part int) string {
	pr := job.PR
	var b strings.Builder
	fmt.Fprintf(&b, "# %s/%s#%d: %s\nhttps://github.com/%s/%s/pull/%d\nBranch %s -> %s, head %s\n",
		owner, repo, pr.Number, pr.Title, owner, repo, pr.Number, pr.Head.Ref, pr.Base.Ref, short(pr.Head.SHA))
	if job.UpToDate {
		b.WriteString("\nThis head commit was already reviewed and only_new=true, so there is nothing new. Call again with only_new=false for the whole PR.\n")
		return b.String()
	}
	if len(job.Skipped) > 0 {
		fmt.Fprintf(&b, "Skipped (ignored or generated): %s\n", strings.Join(job.Skipped, ", "))
	}
	if len(job.Items) == 0 {
		b.WriteString("\nNo reviewable files in this PR.\n")
		return b.String()
	}

	parts := Batch(job.Items, mcpPartChars)
	if part < 1 {
		part = 1
	}
	if part > len(parts) {
		return fmt.Sprintf("part %d does not exist; this PR has %d part(s)", part, len(parts))
	}
	if len(parts) > 1 {
		fmt.Fprintf(&b, "\n**Part %d of %d.** Call get_pr_for_review again with part=%d for the next files. Review all parts before posting.\n", part, len(parts), part+1)
	}

	if job.Codebase == nil {
		b.WriteString("\nNote: the full codebase could not be loaded; only the diff and file content are available.\n")
	} else if part == 1 {
		b.WriteString("\n## Understand the codebase first\n\nBefore reviewing, read the docs and repository map below and form a picture of the architecture, layering and conventions. " +
			"Use search_code and read_repo_file to open anything else you need (callers, interfaces, similar existing code). The related code shown under each file is a starting point, not everything.\n")
		if a := strings.TrimSpace(job.Codebase.Text[".github/ai-review-architecture.md"]); a != "" {
			job.Arch = a
		}
		if d := job.Codebase.Docs(15_000); d != "" {
			b.WriteString("\n### Project docs\n" + d)
		}
		job.RepoMap = job.Codebase.RepoMap(40_000)
	} else {
		job.RepoMap = "" // sent with part 1
	}

	b.WriteString("\n## How to review\n\n" + reviewRules + "\n")
	if g := strings.TrimSpace(job.Guidelines); g != "" {
		b.WriteString("\n## Team guidelines (.github/ai-review.md)\n\n" + g + "\n")
	}
	b.WriteString("\n## Next step\n\nPresent the findings to the user. If they want them on GitHub, call post_pr_review with pr, summary and findings (fields: path, line, start_line, side, code, severity, category, title, body, suggestion or fix). Keep each comment to the point: a short title, 1 or 2 sentences, and a short code example of the fix. Anchor each finding on the exact line to change and copy that line into \"code\".\n")
	b.WriteString("\n## Changes\n\n" + UserPrompt(job, parts[part-1], ""))
	return b.String()
}
