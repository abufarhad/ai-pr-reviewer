package main

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxContextFileBytes = 40_000  // send full file content up to this size
	maxBatchChars       = 120_000 // prompt chars per LLM call
)

var hunkRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

type PatchInfo struct {
	// Lines maps a new-file line number to its hunk index. These are the
	// lines GitHub accepts inline comments on (side RIGHT).
	Lines map[int]int
	// Annotated is the patch with new-file line numbers prefixed, so the
	// model can cite exact lines.
	Annotated string
}

func ParsePatch(patch string) PatchInfo {
	info := PatchInfo{Lines: map[int]int{}}
	var b strings.Builder
	newLine, hunk := 0, -1
	for _, l := range strings.Split(patch, "\n") {
		if m := hunkRe.FindStringSubmatch(l); m != nil {
			newLine, _ = strconv.Atoi(m[1])
			hunk++
			b.WriteString(l + "\n")
			continue
		}
		if hunk < 0 || l == "" {
			continue
		}
		switch l[0] {
		case '+':
			info.Lines[newLine] = hunk
			fmt.Fprintf(&b, "%5d + %s\n", newLine, l[1:])
			newLine++
		case '-':
			fmt.Fprintf(&b, "      - %s\n", l[1:])
		case ' ':
			info.Lines[newLine] = hunk
			fmt.Fprintf(&b, "%5d   %s\n", newLine, l[1:])
			newLine++
		}
	}
	info.Annotated = b.String()
	return info
}

// Ignored reports whether p matches any pattern. Supported forms:
// "*.go" (base or full path glob), "dir/**", "**/dir/**".
func Ignored(p string, patterns []string) bool {
	for _, pat := range patterns {
		anywhere := strings.HasPrefix(pat, "**/")
		pat = strings.TrimPrefix(pat, "**/")
		if dir, ok := strings.CutSuffix(pat, "/**"); ok {
			if strings.HasPrefix(p, dir+"/") || (anywhere && strings.Contains(p, "/"+dir+"/")) {
				return true
			}
			continue
		}
		if ok, _ := path.Match(pat, p); ok {
			return true
		}
		if ok, _ := path.Match(pat, path.Base(p)); ok {
			return true
		}
	}
	return false
}

// IsGenerated detects the standard Go "Code generated ... DO NOT EDIT." header
// (sqlc, protoc, mockgen, swag, ...).
func IsGenerated(s string) bool {
	head := s
	if len(head) > 1000 {
		head = head[:1000]
	}
	return strings.Contains(head, "Code generated") && strings.Contains(head, "DO NOT EDIT")
}

type FileItem struct {
	Path, Status string
	Diff         string
	Content      string
}

func (f FileItem) size() int { return len(f.Diff) + len(f.Content) + len(f.Path) + 100 }

// Batch groups files so each LLM call stays under maxChars. A single file
// larger than the limit gets its own batch without full content.
func Batch(items []FileItem, maxChars int) [][]FileItem {
	var out [][]FileItem
	var cur []FileItem
	size := 0
	for _, it := range items {
		if it.size() > maxChars {
			it.Content = ""
		}
		if len(cur) > 0 && size+it.size() > maxChars {
			out = append(out, cur)
			cur, size = nil, 0
		}
		cur = append(cur, it)
		size += it.size()
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
