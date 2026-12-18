package retrieval

import (
	"errors"
	"fmt"
	"sort"
)

var (
	ErrRequiredEvidenceOverBudget         = errors.New("required evidence exceeds token budget")
	ErrRequiredEvidenceOverCandidateLimit = errors.New("required evidence exceeds candidate limit")
)

type Candidate[T any] struct {
	Key             string
	Text            string
	Value           T
	Relevance       float64
	EstimatedTokens int
	Required        bool
}

type SelectorOptions struct {
	MaxTokens         int
	MaxCandidates     int
	Lambda            float64
	MandatoryRequired bool
}

type Selection[T any] struct {
	Items      []Candidate[T]
	UsedTokens int
}

type selectorCandidate[T any] struct {
	Candidate[T]
	order    int
	tokenSet map[string]struct{}
}

// SelectMMR deduplicates candidates by key, then greedily selects items
// within options.MaxCandidates and options.MaxTokens using Maximal Marginal
// Relevance to balance relevance against redundancy. Required candidates are
// always included first, and when options.MandatoryRequired is set, an
// error is returned if their combined token cost exceeds the budget.
func SelectMMR[T any](candidates []Candidate[T], options SelectorOptions) (Selection[T], error) {
	if options.MaxTokens <= 0 {
		return Selection[T]{}, fmt.Errorf("max tokens must be positive")
	}
	if options.MaxCandidates <= 0 {
		return Selection[T]{}, fmt.Errorf("max candidates must be positive")
	}
	if options.Lambda < 0 || options.Lambda > 1 {
		return Selection[T]{}, fmt.Errorf("lambda must be between 0 and 1")
	}

	deduped := make([]selectorCandidate[T], 0, len(candidates))
	byKey := map[string]int{}
	for i, candidate := range candidates {
		if candidate.Key == "" {
			return Selection[T]{}, fmt.Errorf("candidate key must not be empty")
		}
		if candidate.EstimatedTokens <= 0 {
			return Selection[T]{}, fmt.Errorf("candidate %q token estimate must be positive", candidate.Key)
		}

		if idx, ok := byKey[candidate.Key]; ok {
			current := &deduped[idx]
			required := current.Required || candidate.Required
			maxTokens := current.EstimatedTokens
			if candidate.EstimatedTokens > maxTokens {
				maxTokens = candidate.EstimatedTokens
			}
			if candidate.Relevance > current.Relevance {
				order := current.order
				*current = selectorCandidate[T]{
					Candidate: Candidate[T]{
						Key:             candidate.Key,
						Text:            candidate.Text,
						Value:           candidate.Value,
						Relevance:       candidate.Relevance,
						EstimatedTokens: maxTokens,
						Required:        required,
					},
					order: order,
				}
			} else {
				current.Required = required
				current.EstimatedTokens = maxTokens
			}
			continue
		}

		byKey[candidate.Key] = len(deduped)
		deduped = append(deduped, selectorCandidate[T]{Candidate: candidate, order: i})
	}

	required := make([]selectorCandidate[T], 0)
	optional := make([]selectorCandidate[T], 0)
	for _, candidate := range deduped {
		if candidate.Required {
			required = append(required, candidate)
		} else {
			optional = append(optional, candidate)
		}
	}
	if len(required) > options.MaxCandidates {
		return Selection[T]{}, ErrRequiredEvidenceOverCandidateLimit
	}

	sort.SliceStable(required, func(i, j int) bool {
		if required[i].Relevance == required[j].Relevance {
			return required[i].order < required[j].order
		}
		return required[i].Relevance > required[j].Relevance
	})
	sort.SliceStable(optional, func(i, j int) bool {
		if optional[i].Relevance == optional[j].Relevance {
			return optional[i].order < optional[j].order
		}
		return optional[i].Relevance > optional[j].Relevance
	})

	pool := make([]selectorCandidate[T], 0, options.MaxCandidates)
	pool = append(pool, required...)
	// Reserve mandatory evidence before shortlisting optional items. A result
	// that cannot fit should never displace a usable candidate or be tokenized.
	remaining := options.MaxTokens
	if options.MandatoryRequired {
		for _, c := range required {
			if c.EstimatedTokens > remaining {
				return Selection[T]{}, ErrRequiredEvidenceOverBudget
			}
			remaining -= c.EstimatedTokens
		}
	}
	for _, c := range optional {
		if len(pool) == options.MaxCandidates {
			break
		}
		if c.EstimatedTokens <= remaining {
			pool = append(pool, c)
		}
	}

	var tokBuf []string
	for i := range pool {
		tokBuf = appendTokens(tokBuf[:0], pool[i].Text)
		set := make(map[string]struct{}, len(tokBuf))
		for _, tok := range tokBuf {
			set[tok] = struct{}{}
		}
		pool[i].tokenSet = set
	}

	result := Selection[T]{Items: []Candidate[T]{}}
	isSelected := make([]bool, len(pool))

	if options.MandatoryRequired {
		for i := range required {
			result.Items = append(result.Items, required[i].Candidate)
			result.UsedTokens += required[i].EstimatedTokens
			isSelected[i] = true
		}
	}

	maxRelevance := 0.0
	for i := range pool {
		if isSelected[i] {
			continue
		}
		if pool[i].Relevance > maxRelevance {
			maxRelevance = pool[i].Relevance
		}
	}
	if maxRelevance <= 0 {
		return result, nil
	}

	normalized := make([]float64, len(pool))
	maxSim := make([]float64, len(pool))
	for i := range pool {
		if isSelected[i] || pool[i].Relevance <= 0 {
			continue
		}
		normalized[i] = pool[i].Relevance / maxRelevance
		if options.MandatoryRequired && options.Lambda < 1 && result.UsedTokens+pool[i].EstimatedTokens <= options.MaxTokens {
			m := 0.0
			for j := range required {
				if sim := Jaccard(pool[i].tokenSet, pool[j].tokenSet); sim > m {
					m = sim
				}
			}
			maxSim[i] = m
		}
	}

	oneMinusLambda := 1 - options.Lambda
	for {
		best := -1
		bestMMR := 0.0
		bestRelevance := 0.0
		haveBest := false

		for i := range pool {
			if isSelected[i] {
				continue
			}
			candidate := pool[i]
			if candidate.Relevance <= 0 {
				continue
			}
			if result.UsedTokens+candidate.EstimatedTokens > options.MaxTokens {
				continue
			}

			score := options.Lambda*normalized[i] - oneMinusLambda*maxSim[i]
			if !haveBest ||
				score > bestMMR ||
				(score == bestMMR && candidate.Relevance > bestRelevance) ||
				(score == bestMMR && candidate.Relevance == bestRelevance && candidate.order < pool[best].order) {
				best = i
				bestMMR = score
				bestRelevance = candidate.Relevance
				haveBest = true
			}
		}

		if !haveBest {
			break
		}
		isSelected[best] = true
		result.Items = append(result.Items, pool[best].Candidate)
		result.UsedTokens += pool[best].EstimatedTokens
		if oneMinusLambda == 0 {
			continue
		}
		bestSet := pool[best].tokenSet
		for i := range pool {
			if isSelected[i] || pool[i].Relevance <= 0 || result.UsedTokens+pool[i].EstimatedTokens > options.MaxTokens {
				continue
			}
			if sim := Jaccard(pool[i].tokenSet, bestSet); sim > maxSim[i] {
				maxSim[i] = sim
			}
		}
	}

	return result, nil
}
