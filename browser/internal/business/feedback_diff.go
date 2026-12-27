package business

import (
	"sort"
	"strings"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

const feedbackDiffLimit = 8

// diffFeedback compares the semantic targets in two snapshots. It deliberately
// ignores selectors, text, placeholders and all other observation data.
func diffFeedback(before, after *shared.SnapshotResult, sensitive []string) *shared.ActionFeedback {
	feedback := &shared.ActionFeedback{}
	if before == nil || after == nil {
		feedback.Status = "unavailable"
		return feedback
	}

	feedback.URLChanged = before.URL != after.URL
	feedback.Truncated = before.Truncated || after.Truncated

	beforeTargets := semanticTargets(before, sensitive)
	afterTargets := semanticTargets(after, sensitive)
	added, removed := multisetDiff(beforeTargets, afterTargets)
	if before.Truncated || after.Truncated {
		// A partial snapshot cannot establish that an element disappeared.
		removed = nil
	}
	feedback.Truncated = feedback.Truncated || len(added) > feedbackDiffLimit || len(removed) > feedbackDiffLimit
	feedback.Added = limitFeedbackTargets(added)
	feedback.Removed = limitFeedbackTargets(removed)

	if feedback.Truncated {
		feedback.Status = "partial"
	} else if feedback.URLChanged || len(added) != 0 || len(removed) != 0 {
		feedback.Status = "changed"
	} else {
		feedback.Status = "unchanged"
	}
	return feedback
}

type semanticFeedbackTarget struct {
	role string
	name string
	ref  string
}

func semanticTargets(snapshot *shared.SnapshotResult, sensitive []string) []semanticFeedbackTarget {
	result := make([]semanticFeedbackTarget, 0, len(snapshot.Elements))
	for _, element := range snapshot.Elements {
		name := element.Name
		if strings.EqualFold(element.Type, "password") || sensitiveText(name, sensitive) || sensitiveText(element.Role, sensitive) {
			// Do not return an element whose semantic name could disclose a
			// supplied sensitive value. Form values are never inspected.
			continue
		}
		result = append(result, semanticFeedbackTarget{role: element.Role, name: name, ref: element.Ref})
	}
	return result
}

func sensitiveText(value string, sensitive []string) bool {
	value = strings.ToLower(value)
	for _, secret := range sensitive {
		secret = strings.TrimSpace(secret)
		if secret != "" && strings.Contains(value, strings.ToLower(secret)) {
			return true
		}
	}
	return false
}

func multisetDiff(before, after []semanticFeedbackTarget) (added, removed []semanticFeedbackTarget) {
	remaining := make(map[string]int, len(before))
	for _, target := range before {
		remaining[target.role+"\x00"+target.name]++
	}
	for _, target := range after {
		key := target.role + "\x00" + target.name
		if remaining[key] > 0 {
			remaining[key]--
			continue
		}
		added = append(added, target)
	}
	for _, target := range before {
		key := target.role + "\x00" + target.name
		if remaining[key] > 0 {
			removed = append(removed, semanticFeedbackTarget{role: target.role, name: target.name})
			remaining[key]--
		}
	}
	sort.Slice(added, func(i, j int) bool { return targetLess(added[i], added[j]) })
	sort.Slice(removed, func(i, j int) bool { return targetLess(removed[i], removed[j]) })
	return added, removed
}

func targetLess(a, b semanticFeedbackTarget) bool {
	if a.role != b.role {
		return a.role < b.role
	}
	if a.name != b.name {
		return a.name < b.name
	}
	return a.ref < b.ref
}

func limitFeedbackTargets(targets []semanticFeedbackTarget) []shared.FeedbackTarget {
	if len(targets) > feedbackDiffLimit {
		targets = targets[:feedbackDiffLimit]
	}
	result := make([]shared.FeedbackTarget, 0, len(targets))
	for _, target := range targets {
		result = append(result, shared.FeedbackTarget{Role: shortLabel(target.role), Name: shortLabel(target.name), Ref: target.ref})
	}
	return result
}
