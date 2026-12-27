package transfer

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
)

// MergeGroup is the set of SPLIT_FILES part results that assemble one
// logical destination. Parts are ordered by ChunkIndex.
type MergeGroup struct {
	Target string
	Parts  []TaskResult
}

// GroupPartsByMergeTarget groups TaskResults whose tasks are part files by
// their MergeTo target, sorted by chunk index. Groups keep first-seen target
// order; results without a merge target are ignored. Returns an empty slice
// when no part files are present.
func GroupPartsByMergeTarget(results []TaskResult) []MergeGroup {
	order := make([]string, 0)
	byTarget := make(map[string][]TaskResult)
	for _, r := range results {
		if !r.Task.IsPartFile() {
			continue
		}
		target := r.Task.MergeTo
		if _, ok := byTarget[target]; !ok {
			order = append(order, target)
		}
		byTarget[target] = append(byTarget[target], r)
	}
	groups := make([]MergeGroup, 0, len(order))
	for _, target := range order {
		parts := byTarget[target]
		sort.SliceStable(parts, func(i, j int) bool {
			return parts[i].Task.ChunkIndex < parts[j].Task.ChunkIndex
		})
		groups = append(groups, MergeGroup{Target: target, Parts: parts})
	}
	return groups
}

// mergeCommand builds the remote merge command for one target: a shell-safe
// cat of all parts into the translated target, a `stat -c %s` size check, an
// optional `rm -f` of the parts, and an __MERGE_OK__ sentinel.
func mergeCommand(target string, parts []TaskResult, cleanup bool, chroot string) (cmd string, expectedSize int64) {
	quotedParts := make([]string, 0, len(parts))
	for _, p := range parts {
		quotedParts = append(quotedParts, shellQuote(TranslateRemotePath(chroot, p.Task.DstPath)))
		expectedSize += p.Task.ChunkSize()
	}
	quotedTarget := shellQuote(TranslateRemotePath(chroot, target))
	joined := strings.Join(quotedParts, " ")
	cmd = fmt.Sprintf("cat %s > %s && stat -c %%s %s", joined, quotedTarget, quotedTarget)
	if cleanup {
		cmd += " && rm -f " + joined
	}
	cmd += " && echo __MERGE_OK__"
	return cmd, expectedSize
}

// MergeParts assembles each group's `.partNNNN` files into its target using
// the remote `cat` pipeline (see mergeCommand). Before running the command it
// translates SFTP-side paths with chroot; parts are shell-quoted with
// shlex.quote semantics.
//
// Success requires the __MERGE_OK__ sentinel in stdout and the reported size
// (the second-to-last non-empty stdout line) to equal the sum of the part
// sizes. On success, cleanup removes the part files (the rm runs after the
// size check inside the same command, so a failed merge never removes parts).
//
// Failures are *MergeError values, classified as both ErrRemoteCommand and
// ErrVerify.
func MergeParts(ctx context.Context, runner CommandRunner, groups []MergeGroup, cleanup bool, chroot string) error {
	if len(groups) == 0 {
		return nil
	}
	if runner == nil {
		return optionErrorf("split-files policy requires a remote dst with SSH exec access; merge runner not supplied")
	}
	for _, g := range groups {
		if err := ctx.Err(); err != nil {
			return &MergeError{Target: g.Target, Detail: fmt.Sprintf("merge canceled for %s: %v", g.Target, err), Err: err}
		}
		parts := make([]TaskResult, len(g.Parts))
		copy(parts, g.Parts)
		sort.SliceStable(parts, func(i, j int) bool {
			return parts[i].Task.ChunkIndex < parts[j].Task.ChunkIndex
		})
		cmd, expectedSize := mergeCommand(g.Target, parts, cleanup, chroot)
		slog.Debug("transfer: merging parts", "target", g.Target, "parts", len(parts), "cleanup", cleanup)
		stdout, stderr, exitCode, err := runner.Execute(ctx, cmd, MergeTimeout)
		if err != nil {
			return &MergeError{
				Target: g.Target,
				Detail: fmt.Sprintf("merge SSH exec failed for %s: %v", g.Target, err),
				Err:    err,
			}
		}
		out := string(stdout)
		if !strings.Contains(out, "__MERGE_OK__") {
			detail := fmt.Sprintf("merge failed for %s: %s", g.Target, truncateString(out, 500))
			if exitCode != 0 {
				detail += fmt.Sprintf(" (exit status %d)", exitCode)
			}
			if s := strings.TrimSpace(string(stderr)); s != "" {
				detail += ": " + truncateString(s, 300)
			}
			return &MergeError{Target: g.Target, Detail: detail}
		}
		lines := make([]string, 0)
		for _, ln := range strings.Split(out, "\n") {
			trimmed := strings.TrimSpace(ln)
			if trimmed != "" {
				lines = append(lines, trimmed)
			}
		}
		var actualSize int64
		parsed := false
		if len(lines) >= 2 {
			if v, parseErr := strconv.ParseInt(lines[len(lines)-2], 10, 64); parseErr == nil {
				actualSize = v
				parsed = true
			}
		}
		if !parsed {
			return &MergeError{
				Target: g.Target,
				Detail: fmt.Sprintf("merge size check failed for %s: could not parse size from %s",
					g.Target, truncateString(out, 500)),
			}
		}
		if actualSize != expectedSize {
			return &MergeError{
				Target: g.Target,
				Detail: fmt.Sprintf("merge size mismatch for %s: expected %d, got %d",
					g.Target, expectedSize, actualSize),
			}
		}
		slog.Debug("transfer: merged parts", "target", g.Target, "bytes", actualSize, "parts", len(parts))
	}
	return nil
}
