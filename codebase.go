package main

// Whole-repository context: load the code at the PR head, index Go
// declarations with go/ast, and derive a repo map, docs, and the code
// related to each changed file (definitions it uses, callers it affects).

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxSourceFileBytes = 300_000
	maxRepoBytes       = 500 << 20
	maxRepoFiles       = 50_000
	maxRelatedPerFile  = 12_000
	maxDefLines        = 40
)

var skipDirs = map[string]bool{
	".git": true, "vendor": true, "node_modules": true, "dist": true, "build": true, ".next": true,
	"target": true, "bin": true, ".idea": true, ".vscode": true, "__pycache__": true, ".venv": true, "venv": true,
}

var textExts = map[string]bool{
	".go": true, ".py": true, ".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".java": true, ".kt": true,
	".rb": true, ".rs": true, ".php": true, ".cs": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true,
	".swift": true, ".scala": true, ".sql": true, ".proto": true, ".graphql": true, ".yaml": true, ".yml": true,
	".toml": true, ".json": true, ".md": true, ".mod": true, ".sh": true, ".tf": true, ".html": true, ".css": true,
	".scss": true, ".vue": true, ".svelte": true, ".env.example": true, ".ini": true, ".cfg": true, ".tmpl": true,
}

func isTextFile(name string) bool {
	switch name {
	case "Dockerfile", "Makefile", "Jenkinsfile", "Procfile":
		return true
	}
	return textExts[strings.ToLower(path.Ext(name))]
}

func skipPath(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if skipDirs[seg] {
			return true
		}
	}
	return false
}

type Def struct {
	Name, Path string
	Start, End int // snippet range, including the doc comment
	Line       int // line of the declaration itself
	Sig        string
	Kind       string // func, method, type, var, const
}

type Codebase struct {
	Root, Module string
	Files        []string          // text files, sorted, slash-separated
	Text         map[string]string // path -> content
	Defs         map[string][]Def  // top-level Go identifier -> definitions
	byFile       map[string][]Def
	linesCache   sync.Map // path -> []string
}

// file returns a file's content; safe on a nil Codebase.
func (cb *Codebase) file(p string) (string, bool) {
	if cb == nil {
		return "", false
	}
	s, ok := cb.Text[p]
	return s, ok
}

// ---- loading ----

var (
	cbMu    sync.Mutex
	cbCache = map[string]*Codebase{}
	cbOrder []string
)

// LoadCodebase returns the repository at sha: REPO_DIR when set (a local
// checkout), otherwise the GitHub tarball, cached on disk and in memory.
func LoadCodebase(ctx context.Context, gh *GitHub, owner, repo, sha string) (*Codebase, error) {
	if dir := os.Getenv("REPO_DIR"); dir != "" {
		return LoadCodebaseDir(dir)
	}
	key := fmt.Sprintf("%s-%s-%s", owner, repo, sha)
	cbMu.Lock()
	if cb, ok := cbCache[key]; ok {
		cbMu.Unlock()
		return cb, nil
	}
	cbMu.Unlock()

	root := cacheRoot()
	dest := filepath.Join(root, key)
	if _, err := os.Stat(dest); err != nil {
		pruneCache(root, 24*time.Hour)
		tmp := fmt.Sprintf("%s.tmp-%d-%d", dest, os.Getpid(), time.Now().UnixNano())
		start := time.Now()
		if err := gh.DownloadTarball(ctx, owner, repo, sha, tmp); err != nil {
			os.RemoveAll(tmp)
			return nil, err
		}
		if err := os.Rename(tmp, dest); err != nil {
			os.RemoveAll(tmp) // another process won the race
		}
		log.Printf("downloaded %s/%s@%s in %s", owner, repo, short(sha), time.Since(start).Round(time.Millisecond))
	}
	cb, err := LoadCodebaseDir(dest)
	if err != nil {
		return nil, err
	}
	cbMu.Lock()
	cbCache[key] = cb
	cbOrder = append(cbOrder, key)
	if len(cbOrder) > 4 {
		delete(cbCache, cbOrder[0])
		cbOrder = cbOrder[1:]
	}
	cbMu.Unlock()
	return cb, nil
}

func cacheRoot() string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "ai-pr-reviewer")
	os.MkdirAll(dir, 0o755)
	return dir
}

func pruneCache(root string, maxAge time.Duration) {
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > maxAge {
			os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

// DownloadTarball streams the repository archive at ref into dest,
// keeping only text source files.
func (g *GitHub) DownloadTarball(ctx context.Context, owner, repo, ref, dest string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/repos/%s/%s/tarball/%s", g.api, owner, repo, ref), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	return extractTarball(resp.Body, dest)
}

func extractTarball(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var total int64
	count := 0
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		_, name, ok := strings.Cut(hdr.Name, "/") // strip "owner-repo-sha/"
		if !ok {
			continue
		}
		name = path.Clean(name)
		if name == "." || name == ".." || strings.HasPrefix(name, "../") || path.IsAbs(name) {
			continue
		}
		if skipPath(name) || hdr.Size > maxSourceFileBytes || !isTextFile(path.Base(name)) {
			continue
		}
		total += hdr.Size
		count++
		if total > maxRepoBytes || count > maxRepoFiles {
			return errors.New("repository too large to load")
		}
		dst := filepath.Join(dest, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		f, err := os.Create(dst)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, io.LimitReader(tr, hdr.Size))
		f.Close()
		if err != nil {
			return err
		}
	}
}

// LoadCodebaseDir reads and indexes a directory.
func LoadCodebaseDir(root string) (*Codebase, error) {
	cb := &Codebase{Root: root, Text: map[string]string{}, Defs: map[string][]Def{}, byFile: map[string][]Def{}}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !isTextFile(d.Name()) {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > maxSourceFileBytes {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(b, 0) >= 0 {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		cb.Files = append(cb.Files, rel)
		cb.Text[rel] = string(b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(cb.Files) == 0 {
		return nil, fmt.Errorf("no source files found in %s", root)
	}
	sort.Strings(cb.Files)
	if m := regexp.MustCompile(`(?m)^module\s+(\S+)`).FindStringSubmatch(cb.Text["go.mod"]); m != nil {
		cb.Module = m[1]
	}
	fset := token.NewFileSet()
	for _, rel := range cb.Files {
		if strings.HasSuffix(rel, ".go") {
			cb.indexGo(fset, rel, cb.Text[rel])
		}
	}
	return cb, nil
}

func (cb *Codebase) indexGo(fset *token.FileSet, rel, src string) {
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return
	}
	off := func(p token.Pos) int { return fset.Position(p).Offset }
	line := func(p token.Pos) int { return fset.Position(p).Line }
	add := func(d Def) {
		cb.Defs[d.Name] = append(cb.Defs[d.Name], d)
		cb.byFile[rel] = append(cb.byFile[rel], d)
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			kind := "func"
			if d.Recv != nil {
				kind = "method"
			}
			sigEnd := d.End()
			if d.Body != nil {
				sigEnd = d.Body.Lbrace
			}
			start := d.Pos()
			if d.Doc != nil {
				start = d.Doc.Pos()
			}
			add(Def{Name: d.Name.Name, Path: rel, Start: line(start), Line: line(d.Pos()), End: line(d.End()),
				Sig: collapse(src[off(d.Pos()):off(sigEnd)]), Kind: kind})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					start := s.Pos()
					if len(d.Specs) == 1 {
						start = d.Pos()
						if d.Doc != nil {
							start = d.Doc.Pos()
						}
					} else if s.Doc != nil {
						start = s.Doc.Pos()
					}
					sig := "type " + s.Name.Name + " " + typeKind(s.Type, src[off(s.Type.Pos()):off(s.Type.End())])
					add(Def{Name: s.Name.Name, Path: rel, Start: line(start), Line: line(s.Pos()), End: line(s.End()), Sig: sig, Kind: "type"})
				case *ast.ValueSpec:
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					for _, n := range s.Names {
						if n.Name == "_" {
							continue
						}
						add(Def{Name: n.Name, Path: rel, Start: line(s.Pos()), Line: line(s.Pos()), End: line(s.End()), Sig: kind + " " + n.Name, Kind: kind})
					}
				}
			}
		}
	}
}

func typeKind(t ast.Expr, src string) string {
	switch t.(type) {
	case *ast.StructType:
		return "struct"
	case *ast.InterfaceType:
		return "interface"
	}
	return truncate(collapse(src), 80)
}

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

// ---- repo map and docs ----

// RepoMap lists every file, with Go declaration signatures, shrinking the
// detail until it fits in max chars.
func (cb *Codebase) RepoMap(max int) string {
	for _, mode := range []int{2, 1} { // 2: all signatures, 1: exported only
		if s := cb.repoMap(mode); len(s) <= max {
			return s
		}
	}
	return truncate(cb.repoMap(0), max-3) // file names only
}

func (cb *Codebase) repoMap(mode int) string {
	var b strings.Builder
	if cb.Module != "" {
		fmt.Fprintf(&b, "Go module: %s\n", cb.Module)
	}
	fmt.Fprintf(&b, "%d source files\n", len(cb.Files))
	dir := "\x00"
	for _, f := range cb.Files {
		if d := path.Dir(f); d != dir {
			dir = d
			fmt.Fprintf(&b, "\n%s/\n", d)
		}
		fmt.Fprintf(&b, "  %s\n", path.Base(f))
		if mode == 0 || strings.HasSuffix(f, "_test.go") {
			continue
		}
		for _, d := range cb.byFile[f] {
			if d.Kind == "var" || d.Kind == "const" || (mode == 1 && !ast.IsExported(d.Name)) {
				continue
			}
			fmt.Fprintf(&b, "    %s\n", truncate(d.Sig, 160))
		}
	}
	return b.String()
}

// Docs returns README, CLAUDE.md, AGENTS.md, CONTRIBUTING and docs/*.md,
// root-level first.
func (cb *Codebase) Docs(max int) string {
	var docs []string
	for _, f := range cb.Files {
		base := strings.ToLower(path.Base(f))
		if !strings.HasSuffix(base, ".md") {
			continue
		}
		switch {
		case strings.HasPrefix(base, "readme"), base == "claude.md", base == "agents.md",
			base == "contributing.md", strings.Contains(base, "architecture"),
			strings.HasPrefix(f, "docs/"):
			docs = append(docs, f)
		}
	}
	sort.SliceStable(docs, func(i, j int) bool { return strings.Count(docs[i], "/") < strings.Count(docs[j], "/") })
	var b strings.Builder
	for _, f := range docs {
		chunk := fmt.Sprintf("\n=== %s ===\n%s\n", f, truncate(cb.Text[f], 6000))
		if b.Len()+len(chunk) > max {
			break
		}
		b.WriteString(chunk)
	}
	return b.String()
}

// ---- related code ----

func (cb *Codebase) lines(p string) []string {
	if v, ok := cb.linesCache.Load(p); ok {
		return v.([]string)
	}
	ls := strings.Split(cb.Text[p], "\n")
	cb.linesCache.Store(p, ls)
	return ls
}

// Snippet returns lines start..end (1-based, inclusive) with line numbers.
func (cb *Codebase) Snippet(p string, start, end int) string {
	ls := cb.lines(p)
	start = max(start, 1)
	end = min(end, len(ls))
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, ls[i-1])
	}
	return b.String()
}

// Related returns code from the rest of the repository that a change to
// file rel interacts with: definitions of identifiers used on added lines,
// and call sites of declarations the change touches.
func (cb *Codebase) Related(rel string, added map[int]bool) string {
	src, ok := cb.Text[rel]
	if !ok || !strings.HasSuffix(rel, ".go") || len(added) == 0 {
		return ""
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return ""
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && added[fset.Position(id.Pos()).Line] {
			used[id.Name] = true
		}
		return true
	})
	local := map[string]bool{}
	changed := map[string]bool{}
	for _, d := range cb.byFile[rel] {
		local[d.Name] = true
		for l := d.Start; l <= d.End; l++ {
			if added[l] && (d.Kind == "func" || d.Kind == "method" || d.Kind == "type") {
				changed[d.Name] = true
				break
			}
		}
	}

	var b strings.Builder
	write := func(s string) bool {
		if b.Len()+len(s) > maxRelatedPerFile {
			return false
		}
		b.WriteString(s)
		return true
	}

	// Definitions the new code depends on.
	var defs []string
	for _, name := range sortedKeys(used) {
		if local[name] || len(name) < 2 {
			continue
		}
		var ds []Def
		for _, d := range cb.Defs[name] {
			if d.Path != rel && !strings.HasSuffix(d.Path, "_test.go") {
				ds = append(ds, d)
			}
		}
		if len(ds) == 0 || len(ds) > 3 { // unknown or too ambiguous
			continue
		}
		for _, d := range ds {
			defs = append(defs, fmt.Sprintf("// %s (%s %s)\n%s", d.Path, d.Kind, d.Name, cb.Snippet(d.Path, d.Start, min(d.End, d.Start+maxDefLines-1))))
		}
	}
	if len(defs) > 0 && write("Definitions used by the changed lines (from other files):\n") {
		for _, d := range defs {
			if !write(d) {
				break
			}
		}
	}

	// Call sites of what the change modifies.
	var callers []string
	for _, name := range sortedKeys(changed) {
		if len(name) < 4 {
			continue
		}
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)
		hits := 0
		for _, p := range cb.Files {
			if p == rel || !strings.HasSuffix(p, ".go") || !strings.Contains(cb.Text[p], name) {
				continue
			}
			perFile := 0
			for i, l := range cb.lines(p) {
				if !re.MatchString(l) || isDefLine(cb, p, name, i+1) {
					continue
				}
				callers = append(callers, fmt.Sprintf("// %s uses %s\n%s", p, name, cb.Snippet(p, i-1, i+3)))
				hits++
				perFile++
				if perFile == 2 || hits == 6 {
					break
				}
			}
			if hits == 6 {
				break
			}
		}
	}
	if len(callers) > 0 && write("\nCallers and other uses of declarations this change modifies (check they still work):\n") {
		for _, c := range callers {
			if !write(c) {
				break
			}
		}
	}
	return b.String()
}

func isDefLine(cb *Codebase, p, name string, line int) bool {
	for _, d := range cb.byFile[p] {
		if d.Name == name && d.Line == line {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- exploration (MCP tools) ----

// Search greps the repository with a regular expression (or literal text if
// the pattern does not compile). glob optionally filters paths.
func (cb *Codebase) Search(query, glob string, maxHits int) (string, error) {
	re, err := regexp.Compile(query)
	if err != nil {
		re = regexp.MustCompile(regexp.QuoteMeta(query))
	}
	var b strings.Builder
	hits := 0
	for _, p := range cb.Files {
		if glob != "" && !Ignored(p, []string{glob}) {
			continue
		}
		for i, l := range cb.lines(p) {
			if re.MatchString(l) {
				fmt.Fprintf(&b, "%s:%d: %s\n", p, i+1, truncate(strings.TrimSpace(l), 200))
				if hits++; hits >= maxHits {
					fmt.Fprintf(&b, "... stopped at %d matches; narrow the query\n", maxHits)
					return b.String(), nil
				}
			}
		}
	}
	if hits == 0 {
		return "no matches", nil
	}
	return b.String(), nil
}

// ReadFile returns a file (or a line range) with line numbers.
func (cb *Codebase) ReadFile(p string, start, end int) (string, error) {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if _, ok := cb.Text[p]; !ok {
		return "", fmt.Errorf("%s not found (only text source files under %d bytes are loaded)", p, maxSourceFileBytes)
	}
	n := len(cb.lines(p))
	if start <= 0 {
		start = 1
	}
	if end <= 0 || end > n {
		end = n
	}
	if end-start > 800 {
		end = start + 800
	}
	head := fmt.Sprintf("%s (lines %d-%d of %d)\n", p, start, end, n)
	if end < n {
		head += "Pass start_line=" + strconv.Itoa(end+1) + " for more.\n"
	}
	return head + cb.Snippet(p, start, end), nil
}
