package openai

import "strings"

// Local guardrails based on the 2.0.16 SDK, not a promise about backend limits.
// Never estimate the model's token budget from bytes.
const (
	maxDecisionBytes     = 262144
	maxDecisionDepth     = 32
	maxDecisionQuestions = 32
)

func decisionText(v any) bool {
	s, _ := v.(string)
	return strings.TrimSpace(s) != ""
}

func validDecision(path string, obj map[string]any) bool {
	if path == systemOnePath {
		if _, mixed := obj["input"]; mixed || !validState(obj["state"]) {
			return false
		}
		questions := object(obj["questions"])
		if len(questions) == 0 || len(questions) > maxDecisionQuestions {
			return false
		}
		for name, raw := range questions {
			q := object(raw)
			if !decisionText(name) || !decisionText(q["instructions"]) || !validSystemQuestion(q) {
				return false
			}
		}
		return true
	}
	if _, mixed := obj["state"]; mixed || !validDecisionInput(obj["input"]) {
		return false
	}
	questions := array(obj["questions"])
	if len(questions) == 0 || len(questions) > maxDecisionQuestions {
		return false
	}
	names := make(map[string]bool)
	for _, raw := range questions {
		q := object(raw)
		name, _ := q["name"].(string)
		if !decisionText(name) || names[name] || !decisionText(q["instructions"]) {
			return false
		}
		names[name] = true
		switch q["type"] {
		case "predicate":
		case "choice":
			if !validDecisionOptions(array(q["choices"]), "value") {
				return false
			}
		case "score":
			if !validDecisionOptions(array(q["levels"]), "label") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validState(v any) bool {
	if decisionText(v) || object(v) != nil {
		return true
	}
	items := array(v)
	for _, item := range items {
		if object(item) == nil {
			return false
		}
	}
	return len(items) > 0
}

func validDecisionInput(v any) bool {
	if decisionText(v) {
		return true
	}
	messages := array(v)
	for _, raw := range messages {
		msg := object(raw)
		parts := array(msg["content"])
		if !decisionText(msg["role"]) || len(parts) == 0 {
			return false
		}
		for _, rawPart := range parts {
			part := object(rawPart)
			switch part["type"] {
			case "input_json":
				if !validState(part["data"]) {
					return false
				}
			case "input_text":
				if !decisionText(part["text"]) {
					return false
				}
			default:
				return false
			}
		}
	}
	return len(messages) > 0
}

func validSystemQuestion(q map[string]any) bool {
	switch q["type"] {
	case "noul", "choice":
		criteria := object(q["criteria"])
		if q["type"] == "noul" {
			if q["criteria"] == nil {
				return true
			}
			_, yes := criteria["true"]
			_, no := criteria["false"]
			if !yes || !no || len(criteria) != 2 {
				return false
			}
		}
		if len(criteria) < 2 || len(criteria) > 10 {
			return false
		}
		for name, desc := range criteria {
			if !decisionText(name) || desc != nil && !decisionText(desc) {
				return false
			}
		}
		return true
	case "score":
		return validDecisionOptions(array(q["criteria"]), "")
	}
	return false
}

func validDecisionOptions(items []any, key string) bool {
	if len(items) < 2 || len(items) > 10 {
		return false
	}
	seen := make(map[string]bool)
	for _, item := range items {
		if key != "" {
			option := object(item)
			if desc := option["description"]; desc != nil && !decisionText(desc) {
				return false
			}
			item = option[key]
		}
		s, _ := item.(string)
		if !decisionText(s) || seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}
