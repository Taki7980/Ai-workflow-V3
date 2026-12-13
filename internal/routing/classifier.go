package routing

import (
	"regexp"
	"strings"

	"github.com/Taki7980/ai-workflow-v3/internal/config"
	"github.com/Taki7980/ai-workflow-v3/internal/model"
)

var (
	changeWords   = regexp.MustCompile(`(?i)\b(add|alter|build|create|change|edit|fix|implement|modify|patch|remove|rename|replace|rewrite|update|refactor|migrate|deploy)\b`)
	questionWords = regexp.MustCompile(`(?i)\b(what|why|how|where|which|who|whom|whose|when|explain|describe|compare|difference|understand|show|find|list|locate|tell)\b`)
	fileHint      = regexp.MustCompile(`(?i)[\w./\\-]+\.(py|go|rs|js|ts|tsx|java|cs|cpp|h|rb|php|md|json|ya?ml)`)
)

func isWordByte(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9') || b == '_'
}

func containsWord(lower, cleaned string) bool {
	if isWordByte(cleaned[0]) && isWordByte(cleaned[len(cleaned)-1]) {
		for off := 0; off <= len(lower)-len(cleaned); {
			i := strings.Index(lower[off:], cleaned)
			if i < 0 {
				return false
			}
			start := off + i
			end := start + len(cleaned)
			if (start == 0 || !isWordByte(lower[start-1])) && (end == len(lower) || !isWordByte(lower[end])) {
				return true
			}
			off = start + 1
		}
		return false
	}
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(cleaned) + `\b`).FindStringIndex(lower) != nil
}

// containsAny returns the subset of items whose (case-insensitive) word-bounded
// form appears in text, preserving the original casing of matched items.
func containsAny(text string, items []string) []string {
	lower := strings.ToLower(text)
	out := make([]string, 0, 3)
	for _, item := range items {
		cleaned := strings.TrimSpace(strings.ToLower(item))
		if cleaned == "" {
			continue
		}
		if containsWord(lower, cleaned) {
			out = append(out, item)
		}
	}
	return out
}

// Classify inspects the task text against the configured keyword lists and
// heuristics to decide which execution lane and risk level should handle it,
// returning the routing decision with supporting reasons and a confidence score.
func Classify(task string, cfg config.Config) model.RouteDecision {
	text := strings.Join(strings.Fields(task), " ")
	high := containsAny(text, cfg.Classifier.HighRiskKeywords)
	full := containsAny(text, cfg.Classifier.FullKeywords)
	answer := containsAny(text, cfg.Classifier.AnswerKeywords)
	small := containsAny(text, cfg.Classifier.SmallKeywords)
	structuralMatches := containsAny(text, cfg.Context.CRG.StructuralKeywords)
	structural := len(structuralMatches) > 0
	fileHints := fileHint.FindAllString(text, -1)
	hasChange := changeWords.FindStringIndex(text) != nil
	looksQuestion := questionWords.FindStringIndex(text) != nil || strings.HasSuffix(text, "?") || len(answer) > 0

	if looksQuestion && !hasChange && !structural {
		confidence := .88
		if len(answer) > 0 {
			confidence = .96
		}
		return model.RouteDecision{Lane: model.LaneAnswer, Risk: model.RiskLow, Reasons: []string{"read-only question/explanation"}, Confidence: confidence}
	}
	if len(high) > 0 {
		return model.RouteDecision{Lane: model.LaneFull, Risk: model.RiskHigh, Reasons: []string{"high-risk change keyword: " + strings.Join(high[:min(3, len(high))], ", ")}, StructuralContext: structural, Confidence: .99}
	}
	if len(full) > 0 || structural {
		reasons := []string{}
		if len(full) > 0 {
			reasons = append(reasons, "full-lane signal: "+strings.Join(full[:min(3, len(full))], ", "))
		}
		if structural {
			reasons = append(reasons, "multi-hop/structural context requested")
		}
		confidence := .90
		if structural {
			confidence = .94
		}
		return model.RouteDecision{Lane: model.LaneFull, Risk: model.RiskMedium, Reasons: reasons, StructuralContext: structural, Confidence: confidence}
	}
	if hasChange {
		if len(fileHints) >= 1 && len(fileHints) <= 2 && (len(small) > 0 || len(strings.Fields(text)) <= 22) {
			return model.RouteDecision{Lane: model.LaneSmall, Risk: model.RiskLow, Reasons: []string{"bounded low-complexity edit", "explicit file scope: " + itoa(len(fileHints)) + " file(s)"}, Confidence: map[bool]float64{true: .90, false: .82}[len(small) > 0]}
		}
		return model.RouteDecision{Lane: model.LaneFull, Risk: model.RiskMedium, Reasons: []string{"implementation scope not safely bounded"}, Confidence: .78}
	}
	return model.RouteDecision{Lane: model.LaneFull, Risk: model.RiskMedium, Reasons: []string{"ambiguous task defaults to safe full-lane planning"}, Confidence: .62}
}

// min returns the smaller of a and b.
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// itoa converts a non-negative integer n to its decimal string representation.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	b := make([]byte, 0, 20)
	for n > 0 {
		b = append(b, byte('0'+n%10))
		n /= 10
	}
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return string(b)
}
