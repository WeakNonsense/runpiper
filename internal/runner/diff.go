package runner

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

const (
	diffContextLines = 3
	maxDiffBytes     = 64 << 10
	maxDiffLines     = 2000
)

type textLine struct {
	text      string
	noNewline bool
}

type diffOpKind int

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
)

type diffOp struct {
	kind diffOpKind
	line textLine
}

func buildPlanDiff(plan applyPlan) string {
	var blocks []string
	spec := plan.spec
	unitPath := spec.UnitPath()
	owner := spec.User + ":" + plan.group

	if !plan.probe.Unit.Exists {
		if block := formatFileDiff("/dev/null", "b/"+trimLeadingSlash(unitPath), "", plan.unit, unitPath); block != "" {
			blocks = append(blocks, block)
		}
	} else if plan.probe.Unit.Content != plan.unit {
		trimmed := trimLeadingSlash(unitPath)
		if block := formatFileDiff("a/"+trimmed, "b/"+trimmed, plan.probe.Unit.Content, plan.unit, unitPath); block != "" {
			blocks = append(blocks, block)
		}
	} else if plan.probe.Unit.NeedDaemonReload == "yes" || plan.probe.Unit.PendingRestart {
		blocks = append(blocks, fmt.Sprintf("# %s: daemon-reload / pending restart recovery\n", sanitizeDiffText(unitPath)))
	}

	if plan.syncDotEnv {
		blocks = append(blocks, formatDotEnvDiff(path.Join(spec.RunnerDir, ".env"), plan.probe, owner, plan.register))
	}
	if plan.syncDotPath {
		blocks = append(blocks, formatDotPathDiff(path.Join(spec.RunnerDir, ".path"), plan.probe, spec.Path+"\n", owner, plan.register))
	}

	return strings.Join(blocks, "")
}

func formatDotEnvDiff(filePath string, probe InstanceProbe, wantOwner string, afterRegister bool) string {
	safePath := sanitizeDiffText(filePath)
	safeOwner := sanitizeDiffText(wantOwner)
	switch {
	case !probe.DotEnvOK:
		return fmt.Sprintf("# %s: create/replace empty regular file (0644 %s)\n", safePath, safeOwner)
	case probe.DotEnvContent != "":
		return fmt.Sprintf("# %s: clear existing non-empty content (content redacted) -> empty (0644 %s)\n", safePath, safeOwner)
	default:
		if changes := metadataChanges(probe.DotEnvMode, "644", probe.DotEnvOwner, wantOwner); changes != "" {
			return fmt.Sprintf("# %s: %s\n", safePath, changes)
		}
		if afterRegister {
			return fmt.Sprintf("# %s: rewrite empty regular file after registration (0644 %s)\n", safePath, safeOwner)
		}
		return ""
	}
}

func formatDotPathDiff(filePath string, probe InstanceProbe, wantContent, wantOwner string, afterRegister bool) string {
	safePath := sanitizeDiffText(filePath)
	safeOwner := sanitizeDiffText(wantOwner)
	trimmed := trimLeadingSlash(filePath)

	if !probe.DotPathOK {
		var b strings.Builder
		fmt.Fprintf(&b, "# %s: create/replace managed file (0644 %s)\n", safePath, safeOwner)
		b.WriteString(formatFileDiff("/dev/null", "b/"+trimmed, "", wantContent, filePath))
		return b.String()
	}

	var b strings.Builder
	if probe.DotPathContent != wantContent {
		b.WriteString(formatFileDiff("a/"+trimmed, "b/"+trimmed, probe.DotPathContent, wantContent, filePath))
	}
	if changes := metadataChanges(probe.DotPathMode, "644", probe.DotPathOwner, wantOwner); changes != "" {
		fmt.Fprintf(&b, "# %s: %s\n", safePath, changes)
	} else if probe.DotPathContent == wantContent && afterRegister {
		fmt.Fprintf(&b, "# %s: rewrite after registration (0644 %s)\n", safePath, safeOwner)
	}
	return b.String()
}

func metadataChanges(oldMode, wantMode, oldOwner, wantOwner string) string {
	var parts []string
	if oldMode != wantMode {
		parts = append(parts, fmt.Sprintf("mode %s -> %s", sanitizeDiffText(oldMode), sanitizeDiffText(wantMode)))
	}
	if oldOwner != wantOwner {
		parts = append(parts, fmt.Sprintf("owner %s -> %s", sanitizeDiffText(oldOwner), sanitizeDiffText(wantOwner)))
	}
	return strings.Join(parts, ", ")
}

func formatFileDiff(oldLabel, newLabel, oldText, newText, displayPath string) string {
	if isBinaryOrOversized(oldText) || isBinaryOrOversized(newText) {
		return fmt.Sprintf("# %s: binary or oversized content; diff omitted\n", sanitizeDiffText(displayPath))
	}
	return unifiedDiff(oldLabel, newLabel, oldText, newText)
}

func isBinaryOrOversized(s string) bool {
	return len(s) > maxDiffBytes || strings.IndexByte(s, 0) >= 0
}

func trimLeadingSlash(p string) string {
	return strings.TrimPrefix(p, "/")
}

func splitTextLines(s string) []textLine {
	if s == "" {
		return nil
	}
	hasNewline := strings.HasSuffix(s, "\n")
	trimmed := strings.TrimSuffix(s, "\n")
	raw := strings.Split(trimmed, "\n")
	out := make([]textLine, len(raw))
	for i, line := range raw {
		out[i] = textLine{
			text:      line,
			noNewline: !hasNewline && i == len(raw)-1,
		}
	}
	return out
}

func unifiedDiff(oldLabel, newLabel, oldText, newText string) string {
	if oldText == newText {
		return ""
	}
	oldLines := splitTextLines(oldText)
	newLines := splitTextLines(newText)
	ops := computeLineDiff(oldLines, newLines)

	type indexedOp struct {
		op     diffOp
		oldIdx int // 0-based index in oldLines (or next position for insert)
		newIdx int // 0-based index in newLines (or next position for delete)
	}
	indexed := make([]indexedOp, len(ops))
	oi, ni := 0, 0
	for i, op := range ops {
		indexed[i] = indexedOp{op: op, oldIdx: oi, newIdx: ni}
		switch op.kind {
		case diffEqual:
			oi++
			ni++
		case diffDelete:
			oi++
		case diffInsert:
			ni++
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", sanitizeDiffText(oldLabel), sanitizeDiffText(newLabel))

	i := 0
	for i < len(indexed) {
		if indexed[i].op.kind == diffEqual {
			i++
			continue
		}
		start := max(0, i-diffContextLines)
		end := i
		for end < len(indexed) {
			if indexed[end].op.kind != diffEqual {
				end++
				continue
			}
			// Look ahead to see if another change is within 2*diffContextLines.
			nextChange := end
			for nextChange < len(indexed) && indexed[nextChange].op.kind == diffEqual {
				nextChange++
			}
			if nextChange < len(indexed) && nextChange-end <= 2*diffContextLines {
				end = nextChange
				continue
			}
			end = min(len(indexed), end+diffContextLines)
			break
		}

		oldStart := indexed[start].oldIdx
		newStart := indexed[start].newIdx
		oldCount, newCount := 0, 0
		for j := start; j < end; j++ {
			switch indexed[j].op.kind {
			case diffEqual:
				oldCount++
				newCount++
			case diffDelete:
				oldCount++
			case diffInsert:
				newCount++
			}
		}
		fmt.Fprintf(&b, "@@ -%s +%s @@\n", formatHunkRange(oldStart, oldCount), formatHunkRange(newStart, newCount))
		for j := start; j < end; j++ {
			op := indexed[j].op
			var prefix byte
			switch op.kind {
			case diffEqual:
				prefix = ' '
			case diffDelete:
				prefix = '-'
			case diffInsert:
				prefix = '+'
			}
			b.WriteByte(prefix)
			b.WriteString(sanitizeDiffText(op.line.text))
			b.WriteByte('\n')
			if op.line.noNewline {
				b.WriteString("\\ No newline at end of file\n")
			}
		}
		i = end
	}
	return b.String()
}

func formatHunkRange(start, count int) string {
	if count == 0 {
		return fmt.Sprintf("%d,0", start)
	}
	return fmt.Sprintf("%d,%d", start+1, count)
}

func computeLineDiff(oldLines, newLines []textLine) []diffOp {
	n, m := len(oldLines), len(newLines)
	if n == 0 || m == 0 {
		ops := make([]diffOp, 0, n+m)
		for _, line := range oldLines {
			ops = append(ops, diffOp{kind: diffDelete, line: line})
		}
		for _, line := range newLines {
			ops = append(ops, diffOp{kind: diffInsert, line: line})
		}
		return ops
	}

	// Trim common prefix and suffix before checking DP bounds.
	prefix := 0
	for prefix < n && prefix < m && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && oldLines[n-1-suffix] == newLines[m-1-suffix] {
		suffix++
	}

	midOld := oldLines[prefix : n-suffix]
	midNew := newLines[prefix : m-suffix]
	mn, mm := len(midOld), len(midNew)

	ops := make([]diffOp, 0, n+m)
	for i := range prefix {
		ops = append(ops, diffOp{kind: diffEqual, line: oldLines[i]})
	}
	if mn > maxDiffLines || mm > maxDiffLines {
		for _, line := range midOld {
			ops = append(ops, diffOp{kind: diffDelete, line: line})
		}
		for _, line := range midNew {
			ops = append(ops, diffOp{kind: diffInsert, line: line})
		}
		for k := range suffix {
			ops = append(ops, diffOp{kind: diffEqual, line: oldLines[n-suffix+k]})
		}
		return ops
	}

	// DP LCS table for midOld and midNew (bottom-up from end so equal lines stay aligned).
	dp := make([]int32, (mn+1)*(mm+1))
	stride := mm + 1
	for i := mn - 1; i >= 0; i-- {
		row := i * stride
		nextRow := (i + 1) * stride
		for j := mm - 1; j >= 0; j-- {
			if midOld[i] == midNew[j] {
				dp[row+j] = dp[nextRow+j+1] + 1
			} else if dp[nextRow+j] >= dp[row+j+1] {
				dp[row+j] = dp[nextRow+j]
			} else {
				dp[row+j] = dp[row+j+1]
			}
		}
	}

	i, j := 0, 0
	for i < mn || j < mm {
		switch {
		case i < mn && j < mm && midOld[i] == midNew[j]:
			ops = append(ops, diffOp{kind: diffEqual, line: midOld[i]})
			i++
			j++
		case i < mn && (j == mm || dp[(i+1)*stride+j] >= dp[i*stride+j+1]):
			ops = append(ops, diffOp{kind: diffDelete, line: midOld[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: diffInsert, line: midNew[j]})
			j++
		}
	}
	for k := range suffix {
		ops = append(ops, diffOp{kind: diffEqual, line: oldLines[n-suffix+k]})
	}
	return ops
}

// sanitizeDiffText neutralizes terminal escape sequences and control characters
// in remote file content or metadata before writing diffs to stdout.
func sanitizeDiffText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\x%02x`, s[i])
			i++
			continue
		}
		switch {
		case r == '\t':
			b.WriteByte('\t')
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}
