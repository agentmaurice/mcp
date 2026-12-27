package business

import (
	"sort"
	"strings"
	"unicode"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

const maxTargetSuggestions = 3

// diagnoseFind produces a bounded, safe explanation for a non-unique find.
// It intentionally does not alter the matches or select a replacement target.
func diagnoseFind(req shared.FindRequest, elements []shared.SnapshotElement, matches []shared.FindMatch) *shared.TargetDiagnostic {
	if len(matches) == 1 {
		return nil
	}
	if len(matches) > 1 {
		return &shared.TargetDiagnostic{
			Code:        "ambiguous",
			Suggestions: suggestionsFromMatches(matches, elements),
			Instruction: "Choose one of the matching refs explicitly.",
		}
	}

	candidates := rankTargetCandidates(req, elements)
	suggestions := make([]shared.TargetSuggestion, 0, maxTargetSuggestions)
	for _, candidate := range candidates {
		if candidate.score < 0.58 || len(suggestions) == maxTargetSuggestions {
			break
		}
		suggestions = append(suggestions, candidate.suggestion)
	}
	return &shared.TargetDiagnostic{
		Code:        "no_match",
		Suggestions: suggestions,
		Instruction: "Check the label or role and verify the suggested refs before acting.",
	}
}

func suggestionsFromMatches(matches []shared.FindMatch, elements []shared.SnapshotElement) []shared.TargetSuggestion {
	hidden := map[string]bool{}
	for _, el := range elements {
		if strings.EqualFold(el.Type, "password") {
			hidden[el.Ref] = true
		}
	}
	out := make([]shared.TargetSuggestion, 0, min(maxTargetSuggestions, len(matches)))
	for _, match := range matches {
		if hidden[match.Ref] {
			continue
		}
		if len(out) == maxTargetSuggestions {
			break
		}
		out = append(out, shared.TargetSuggestion{Ref: match.Ref, Role: shortLabel(match.Role), Name: shortLabel(match.Name)})
	}
	return out
}

type rankedTarget struct {
	score      float64
	suggestion shared.TargetSuggestion
}

func rankTargetCandidates(req shared.FindRequest, elements []shared.SnapshotElement) []rankedTarget {
	by := strings.ToLower(strings.TrimSpace(req.By))
	needle := boundedFold(req.Value)
	nameNeedle := boundedFold(req.Name)
	if needle == "" || !knownFindField(by) {
		return nil
	}

	ranked := make([]rankedTarget, 0, len(elements))
	for _, element := range elements {
		if strings.EqualFold(element.Type, "password") || element.Ref == "" {
			continue
		}
		score := candidateScore(by, needle, nameNeedle, element)
		if score <= 0 {
			continue
		}
		ranked = append(ranked, rankedTarget{
			score:      score,
			suggestion: shared.TargetSuggestion{Ref: element.Ref, Role: shortLabel(element.Role), Name: shortLabel(element.Name)},
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].suggestion.Ref < ranked[j].suggestion.Ref
		}
		return ranked[i].score > ranked[j].score
	})
	return ranked
}

func knownFindField(by string) bool {
	switch by {
	case "role", "text", "label", "placeholder", "testid", "title", "alt":
		return true
	default:
		return false
	}
}

func candidateScore(by, needle, nameNeedle string, element shared.SnapshotElement) float64 {
	if by == "role" {
		roleScore := 1.0
		if boundedFold(element.Role) != needle {
			return 0
		}
		if nameNeedle == "" {
			return roleScore
		}
		nameScore := fuzzyScore(boundedFold(element.Name), nameNeedle)
		if nameScore == 0 {
			nameScore = fuzzyScore(boundedFold(element.Text), nameNeedle)
		}
		if nameScore < 0.60 {
			return 0
		}
		return 0.7*roleScore + 0.3*nameScore
	}

	var value string
	switch by {
	case "text":
		value = element.Text
	case "label":
		value = element.Name
	case "placeholder":
		value = element.Placeholder
	case "testid":
		value = element.TestID
	case "title":
		value = element.Title
	case "alt":
		value = element.Alt
	}
	return fuzzyScore(boundedFold(value), needle)
}

// fuzzyScore is deliberately conservative: exact/partial matches are strong;
// edit distance is only accepted for short, one-character typos.
func fuzzyScore(candidate, needle string) float64 {
	candidate = strings.Join(strings.Fields(candidate), " ")
	needle = strings.Join(strings.Fields(needle), " ")
	if candidate == "" || needle == "" {
		return 0
	}
	if candidate == needle {
		return 1
	}
	if strings.HasPrefix(candidate, needle) {
		return 0.92
	}
	if strings.Contains(candidate, needle) {
		return 0.82
	}
	if len([]rune(needle)) >= 3 && nearLabel(candidate, needle) {
		return 0.68
	}
	return 0
}

// A link's accessible name may include a date or other row fields. Match
// one edit in a substring for long labels, and only whole short labels.
func nearLabel(candidate, query string) bool {
	q := []rune(query)
	row := make([]int, len(q)+1)
	for j := range row {
		row[j] = j
	}
	fragment := len(q) >= 5
	for _, c := range candidate {
		prev := row[0]
		if !fragment {
			row[0]++
		}
		for j, r := range q {
			cost := 1
			if c == r {
				cost = 0
			}
			prev, row[j+1] = row[j+1], min(row[j]+1, row[j+1]+1, prev+cost)
		}
		if fragment && row[len(q)] <= 1 {
			return true
		}
	}
	return row[len(q)] <= 1
}

func shortLabel(s string) string {
	for index := range s {
		if index >= 192 {
			return s[:index] + "…"
		}
	}
	return s
}

func boundedFold(value string) string {
	runes := []rune(strings.ToLower(shortLabel(strings.TrimSpace(value))))
	var b strings.Builder
	for _, r := range runes {
		if folded, ok := accentFold[r]; ok {
			b.WriteRune(folded)
		} else if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSpace(r) || unicode.IsPunct(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var accentFold = map[rune]rune{
	'á': 'a', 'à': 'a', 'â': 'a', 'ä': 'a', 'ã': 'a', 'å': 'a',
	'ç': 'c', 'é': 'e', 'è': 'e', 'ê': 'e', 'ë': 'e',
	'í': 'i', 'ì': 'i', 'î': 'i', 'ï': 'i', 'ñ': 'n',
	'ó': 'o', 'ò': 'o', 'ô': 'o', 'ö': 'o', 'õ': 'o',
	'ú': 'u', 'ù': 'u', 'û': 'u', 'ü': 'u', 'ý': 'y', 'ÿ': 'y',
	'æ': 'a', 'œ': 'o', 'ß': 's',
}
