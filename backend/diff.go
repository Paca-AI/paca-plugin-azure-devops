package main

import (
	"strconv"
	"strings"
)

// Azure DevOps returns no patch text, only the two versions of each changed
// file, so the unified diff is computed here (Myers' algorithm).

const (
	diffContext = 3
	// maxEdits bounds the work and memory of one file; a file that differs by
	// more is shown as replaced.
	maxEdits = 1500
)

type op struct {
	kind byte // ' ', '-' or '+'
	line string
}

// splitLines keeps each line's newline, so a missing final one is a difference.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	l := strings.SplitAfter(s, "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return l
}

func diffLines(a, b []string) []op {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	var out []op
	for _, l := range a[:pre] {
		out = append(out, op{' ', l})
	}
	out = append(out, myers(a[pre:len(a)-suf], b[pre:len(b)-suf])...)
	for _, l := range a[len(a)-suf:] {
		out = append(out, op{' ', l})
	}
	return out
}

func replaced(a, b []string) []op {
	var out []op
	for _, l := range a {
		out = append(out, op{'-', l})
	}
	for _, l := range b {
		out = append(out, op{'+', l})
	}
	return out
}

func myers(a, b []string) []op {
	n, m := len(a), len(b)
	if n == 0 || m == 0 {
		return replaced(a, b)
	}
	limit := n + m
	if limit > maxEdits {
		limit = maxEdits
	}
	v := make([]int, 2*limit+2)
	var trace [][]int
	for d := 0; d <= limit; d++ {
		// The state before round d, for the diagonals -d..d.
		snap := make([]int, 2*d+1)
		for k := -d; k <= d; k++ {
			if i := limit + k; i >= 0 && i < len(v) {
				snap[k+d] = v[i]
			}
		}
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[limit+k-1] < v[limit+k+1]) {
				x = v[limit+k+1]
			} else {
				x = v[limit+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x, y = x+1, y+1
			}
			v[limit+k] = x
			if x >= n && y >= m {
				return backtrack(a, b, trace)
			}
		}
	}
	return replaced(a, b)
}

func backtrack(a, b []string, trace [][]int) []op {
	var rev []op
	x, y := len(a), len(b)
	for d := len(trace) - 1; d > 0; d-- {
		v := trace[d]
		at := func(k int) int { return v[k+d] }
		k := x - y
		down := k == -d || (k != d && at(k-1) < at(k+1))
		pk := k - 1
		if down {
			pk = k + 1
		}
		px := at(pk)
		py := px - pk
		for x > px && y > py {
			x, y = x-1, y-1
			rev = append(rev, op{' ', a[x]})
		}
		if down {
			y--
			rev = append(rev, op{'+', b[y]})
		} else {
			x--
			rev = append(rev, op{'-', a[x]})
		}
		x, y = px, py
	}
	for x > 0 && y > 0 {
		x, y = x-1, y-1
		rev = append(rev, op{' ', a[x]})
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// hunks renders the "@@ … @@" sections of a change; "" when the texts match.
func hunks(oldText, newText string) string {
	ops := diffLines(splitLines(oldText), splitLines(newText))
	// old/new line numbers before each op
	oldAt, newAt := make([]int, len(ops)+1), make([]int, len(ops)+1)
	for i, o := range ops {
		oldAt[i+1], newAt[i+1] = oldAt[i], newAt[i]
		if o.kind != '+' {
			oldAt[i+1]++
		}
		if o.kind != '-' {
			newAt[i+1]++
		}
	}
	var b strings.Builder
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(i-diffContext, 0)
		end := i + 1
		for j := i + 1; j < len(ops) && j <= end+2*diffContext; j++ {
			if ops[j].kind != ' ' {
				end = j + 1
			}
		}
		end = min(end+diffContext, len(ops))
		b.WriteString("@@ -" + rangeOf(oldAt[start], oldAt[end]) + " +" + rangeOf(newAt[start], newAt[end]) + " @@\n")
		for _, o := range ops[start:end] {
			b.WriteByte(o.kind)
			b.WriteString(o.line)
			if !strings.HasSuffix(o.line, "\n") {
				b.WriteString("\n\\ No newline at end of file\n")
			}
		}
		i = end
	}
	return b.String()
}

func rangeOf(from, to int) string {
	count := to - from
	start := from + 1
	if count == 0 {
		start = from
	}
	return strconv.Itoa(start) + "," + strconv.Itoa(count)
}
