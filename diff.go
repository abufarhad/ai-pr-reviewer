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
	maxBatchChars       = 150_000 // prompt chars per LLM call (diff, file, related code)
	maxPromptRepoMap    = 15_000  // repo map included in every review call
	maxArchInput        = 120_000 // repo map + docs for the architecture pass
)

var hunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

type PatchInfo struct {
	// Lines maps a new-file line number to its hunk index: added and context
	// lines, commentable with side RIGHT.
	Lines map[int]int
	// Old maps an old-file line number of a removed line to its hunk index,
	// commentable with side LEFT.
	Old map[int]int
	// NewText and OldText hold each line's code, used to re-anchor findings
	// whose line number is slightly off.
	NewText, OldText map[int]string
	// Added holds new-file numbers of added lines.
	Added map[int]bool
	// Annotated is the patch with line numbers prefixed so the model can cite
	// exact lines: "   12 + code", "   13   code", "  o40 - code".
	Annotated string
}

func ParsePatch(patch string) PatchInfo {
	info := PatchInfo{Lines: map[int]int{}, Old: map[int]int{}, NewText: map[int]string{}, OldText: map[int]string{}, Added: map[int]bool{}}
	var b strings.Builder
	oldLine, newLine, hunk := 0, 0, -1
	for _, l := range strings.Split(patch, "\n") {
		if m := hunkRe.FindStringSubmatch(l); m != nil {
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[2])
			hunk++
			b.WriteString(l + "\n")
			continue
		}
		if hunk < 0 || l == "" {
			continue
		}
		code := l[1:]
		switch l[0] {
		case '+':
			info.Lines[newLine], info.NewText[newLine] = hunk, code
			info.Added[newLine] = true
			fmt.Fprintf(&b, "%5d + %s\n", newLine, code)
			newLine++
		case '-':
			info.Old[oldLine], info.OldText[oldLine] = hunk, code
			fmt.Fprintf(&b, "%5s - %s\n", "o"+strconv.Itoa(oldLine), code)
			oldLine++
		case ' ':
			info.Lines[newLine], info.NewText[newLine] = hunk, code
			fmt.Fprintf(&b, "%5d   %s\n", newLine, code)
			newLine++
			oldLine++
		}
	}
	info.Annotated = b.String()
	return info
}

// Anchor validates a finding's position against the diff and fixes it when
// the cited line number is off but the quoted code is found nearby. It
// returns the hunk index and whether the finding can be commented inline.
func (p PatchInfo) Anchor(f *Finding) (int, bool) {
	f.Side = strings.ToUpper(strings.TrimSpace(f.Side))
	if f.Side != "LEFT" {
		f.Side = "RIGHT"
	}
	lines, text := p.Lines, p.NewText
	if f.Side == "LEFT" {
		lines, text = p.Old, p.OldText
		f.demoteSuggestion() // one-click suggestions only apply to new code
	}

	if code := normCode(f.Code); code != "" && normCode(text[f.Line]) != code {
		if best := nearestMatch(text, f.Line, code); best != 0 {
			if f.StartLine > 0 {
				f.StartLine += best - f.Line
			}
			f.Line = best
		}
	}
	h, ok := lines[f.Line]
	return h, ok
}

// nearestMatch finds the line closest to want whose code equals code, or
// failing that contains it (for quotes of at least 8 chars).
func nearestMatch(text map[int]string, want int, code string) int {
	best, bestDist := 0, int(^uint(0)>>1)
	pick := func(match func(string) bool) {
		for ln, t := range text {
			if match(normCode(t)) {
				if d := abs(ln - want); d < bestDist || (d == bestDist && ln < best) {
					best, bestDist = ln, d
				}
			}
		}
	}
	pick(func(t string) bool { return t == code })
	if best == 0 && len(code) >= 8 {
		pick(func(t string) bool { return strings.Contains(t, code) })
	}
	return best
}

func normCode(s string) string { return strings.Join(strings.Fields(s), " ") }

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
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
	Related      string // code elsewhere in the repo this change interacts with
}

func (f FileItem) size() int {
	return len(f.Diff) + len(f.Content) + len(f.Related) + len(f.Path) + 100
}

// Batch groups files so each LLM call stays under maxChars. A single file
// larger than the limit gets its own batch without full content.
func Batch(items []FileItem, maxChars int) [][]FileItem {
	var out [][]FileItem
	var cur []FileItem
	size := 0
	for _, it := range items {
		if it.size() > maxChars {
			it.Content, it.Related = "", ""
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
