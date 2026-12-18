package main

// 行単位の unified diff を作る(外部の diff.exe に頼らないため)。
// 共通の先頭・末尾を除いた残りを LCS で比較する。大きすぎる場合は全体を置換として表示する。

import (
	"fmt"
	"strings"
)

type edit struct {
	op     byte // ' ', '-', '+'
	ai, bi int  // この操作の直前までに消費した a, b の行数
	text   string
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func diffEdits(a, b []string) []edit {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	var ed []edit
	ai, bi := 0, 0
	push := func(op byte, t string) {
		ed = append(ed, edit{op, ai, bi, t})
		switch op {
		case ' ':
			ai++
			bi++
		case '-':
			ai++
		case '+':
			bi++
		}
	}
	for i := 0; i < pre; i++ {
		push(' ', a[i])
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	n, m := len(ma), len(mb)
	if n*m > 4_000_000 {
		for _, l := range ma {
			push('-', l)
		}
		for _, l := range mb {
			push('+', l)
		}
	} else {
		// dp[i][j] = ma[i:] と mb[j:] の LCS 長
		dp := make([][]int32, n+1)
		for i := range dp {
			dp[i] = make([]int32, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if ma[i] == mb[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && ma[i] == mb[j]:
				push(' ', ma[i])
				i++
				j++
			case j < m && (i == n || dp[i][j+1] > dp[i+1][j]):
				push('+', mb[j])
				j++
			default:
				push('-', ma[i])
				i++
			}
		}
	}
	for i := len(a) - suf; i < len(a); i++ {
		push(' ', a[i])
	}
	return ed
}

func unifiedDiff(oldText, newText, oldName, newName string) string {
	ed := diffEdits(splitLines(oldText), splitLines(newText))
	const ctx = 3
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", oldName, newName)
	changed := false
	i := 0
	for i < len(ed) {
		if ed[i].op == ' ' {
			i++
			continue
		}
		changed = true
		start := i - ctx
		if start < 0 {
			start = 0
		}
		end := i
		j := i
		for j < len(ed) {
			if ed[j].op != ' ' {
				end = j
				j++
				continue
			}
			k := j
			for k < len(ed) && ed[k].op == ' ' {
				k++
			}
			if k == len(ed) || k-j > 2*ctx {
				break
			}
			j = k
		}
		stop := end + 1 + ctx
		if stop > len(ed) {
			stop = len(ed)
		}
		h := ed[start:stop]
		ac, bc := 0, 0
		for _, e := range h {
			if e.op != '+' {
				ac++
			}
			if e.op != '-' {
				bc++
			}
		}
		as, bs := h[0].ai+1, h[0].bi+1
		if ac == 0 {
			as--
		}
		if bc == 0 {
			bs--
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", as, ac, bs, bc)
		for _, e := range h {
			sb.WriteByte(e.op)
			sb.WriteString(e.text)
			sb.WriteByte('\n')
		}
		i = stop
	}
	if !changed {
		sb.WriteString("(変更はありません)\n")
	}
	return sb.String()
}
