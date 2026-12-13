package indexer

import (
	"bytes"
	"context"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/Taki7980/ai-workflow-v3/internal/procx"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

// Change-history prior: files modified recently and often are the ones the
// next change most likely touches (Sisman & Kak, "Incorporating Version
// Histories in Information Retrieval Based Bug Localization", MSR 2012; the
// time decay gave most of their gain). Tuned on held-out commits of the V2
// codebase, sindresorhus/ky, spf13/cobra and pallets/click.
const (
	historyCommits  = 300 // at a 30-commit half-life older commits weigh under 0.1%
	historyHalfLife = 30.0
	historyMaxFiles = 30 // larger commits are sweeps (renames, formatting), not maintenance signal
)

func fetchGitHistoryRaw(ctx context.Context, repoRoot string) ([]byte, bool) {
	if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" {
		if _, _, inGit := workspace.FindGitDir(repoRoot); !inGit {
			return nil, false
		}
	}
	// --relative keeps paths repository-relative even when repoRoot is a
	// subdirectory of an outer Git repository, and drops changes outside it.
	argv := []string{"git", "-c", "core.quotePath=off", "log", "--no-merges", "--relative", "--name-only", "--format=%x1e", "-n", strconv.Itoa(historyCommits)}
	raw, err := procx.Output(ctx, procx.Cmd{Argv: argv, Dir: repoRoot, Env: procx.InheritEnv(), Timeout: 5 * time.Second, MaxStdout: 16 << 20})
	if err != nil {
		return nil, false
	}
	return raw, true
}

func parseFileHistory(raw []byte, keep map[string]FileState) map[string]float64 {
	first := bytes.IndexByte(raw, 0x1e)
	if first < 0 {
		return nil
	}
	rem := raw[first+1:]
	out := map[string]float64{}
	var matchedBuf [historyMaxFiles]string
	for age := 0; ; age++ {
		end := bytes.IndexByte(rem, 0x1e)
		var block []byte
		if end >= 0 {
			block = rem[:end]
			rem = rem[end+1:]
		} else {
			block = rem
			rem = nil
		}
		totalFiles := 0
		matched := matchedBuf[:0]
		for len(block) > 0 {
			nl := bytes.IndexByte(block, '\n')
			var line []byte
			if nl >= 0 {
				line = block[:nl]
				block = block[nl+1:]
			} else {
				line = block
				block = nil
			}
			if len(line) == 0 {
				continue
			}
			totalFiles++
			if totalFiles > historyMaxFiles {
				break
			}
			if _, ok := keep[string(line)]; ok {
				matched = append(matched, string(line))
			}
		}
		if totalFiles <= historyMaxFiles && len(matched) > 0 {
			w := math.Pow(0.5, float64(age)/historyHalfLife)
			for _, f := range matched {
				out[f] += w
			}
		}
		if end < 0 {
			break
		}
	}
	for f, v := range out {
		if out[f] = math.Round(v*1000) / 1000; out[f] == 0 {
			delete(out, f)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// fileHistory returns a time-decayed modification count per file of
// repoRoot's recent commits, keeping only files in keep. Each commit adds
// 0.5^(age/historyHalfLife), age counted in commits from HEAD. The prior is
// advisory: a missing git, a non-Git directory or a timeout yields nil.
func fileHistory(ctx context.Context, repoRoot string, keep map[string]FileState) map[string]float64 {
	raw, ok := fetchGitHistoryRaw(ctx, repoRoot)
	if !ok {
		return nil
	}
	return parseFileHistory(raw, keep)
}
