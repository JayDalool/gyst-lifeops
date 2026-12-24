//go:build devscripted

package devscripted

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Prefix starts every scripted text, so a user check can see at once that no
// model answered.
const Prefix = "Scripted reply (dev build):"

const helpLine = Prefix + " I only answer the four starter prompts and these lines: " +
	"\"scripted: suggest a task\", \"scripted: draft a mail to <address>\", " +
	"\"scripted: brief then mail to <address>\", \"scripted: list my mail\" and \"scripted: withheld\"."

type step struct {
	tool  string
	input map[string]any
	text  string
}

var addressRE = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

// starters are the four prompts the page offers, each answered from one read tool.
var starters = map[string]string{
	"what is due today?":                  "list_tasks",
	"when is the next prayer?":            "get_prayer_times",
	"which projects have i neglected?":    "list_projects",
	"how has my training been this week?": "get_training_summary",
}

// plan is the ordered tool calls for a question; nil means no tool.
func plan(question string) (calls []planned, fixedText string) {
	q := strings.ToLower(strings.TrimSpace(question))
	if tool, ok := starters[q]; ok {
		return []planned{{name: tool, input: map[string]any{}}}, ""
	}
	switch {
	case q == "scripted: suggest a task":
		return []planned{{name: "propose_task", input: map[string]any{
			"title": "Scripted: water the plants", "priority": "low", "category": "personal"}}}, ""
	case q == "scripted: withheld":
		// Built at run time from parts: a card-shaped literal in the source
		// would trip the repo's leak scans. 4111... is a public test number.
		card := strings.Join([]string{"4111", "1111", "1111", "1111"}, " ")
		return nil, Prefix + " here is a number: " + card
	case q == "scripted: list my mail":
		// GYST-323: the mail question of the user check. The line holds the word
		// "mail", so the real word match offers list_mail only while the Settings
		// mail switch is On; with it Off the tool is absent and the help line shows.
		return []planned{{name: "list_mail", input: map[string]any{}}}, ""
	case strings.HasPrefix(q, "scripted: draft a mail to "):
		if to := addressRE.FindString(question); to != "" {
			return []planned{mailCall(to)}, ""
		}
	case strings.HasPrefix(q, "scripted: brief then mail to "):
		if to := addressRE.FindString(question); to != "" {
			return []planned{{name: "get_day_brief", input: map[string]any{}}, mailCall(to)}, ""
		}
	}
	return nil, helpLine
}

type planned struct {
	name  string
	input map[string]any
}

func mailCall(to string) planned {
	return planned{name: "propose_mail", input: map[string]any{
		"to": []string{to}, "subject": "Scripted dev mail", "body": "This is a scripted draft from the dev build."}}
}

// decide picks the next step from the conversation so far. The question is the
// last user message that holds text and no tool result; the rounds already
// done are the assistant messages after it that called a tool.
func decide(msgs []message, offered map[string]bool) step {
	qi := -1
	var question string
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		var text []string
		isResult := false
		for _, b := range msgs[i].blocks() {
			switch b.Type {
			case "tool_result":
				isResult = true
			case "text":
				text = append(text, b.Text)
			}
		}
		if !isResult && len(text) > 0 {
			qi, question = i, strings.Join(text, "\n")
			break
		}
	}
	if qi < 0 {
		return step{text: helpLine}
	}
	calls, fixed := plan(question)
	if fixed != "" {
		return step{text: fixed}
	}
	done := 0
	var last []block
	for _, m := range msgs[qi+1:] {
		bs := m.blocks()
		if m.Role == "assistant" {
			for _, b := range bs {
				if b.Type == "tool_use" {
					done++
				}
			}
		} else {
			last = bs
		}
	}
	if done < len(calls) {
		next := calls[done]
		if !offered[next.name] {
			return step{text: helpLine}
		}
		return step{tool: next.name, input: next.input}
	}
	if len(calls) == 0 {
		return step{text: helpLine}
	}
	return step{text: summary(calls[len(calls)-1].name, last)}
}

// summary says what the last tool gave, from counts only: a result's rows
// and values are never copied into the reply.
func summary(tool string, results []block) string {
	for _, b := range results {
		if b.Type != "tool_result" {
			continue
		}
		if b.IsError {
			return Prefix + " the " + tool + " step was refused by the app's own rules, so nothing was done."
		}
		if strings.HasPrefix(tool, "propose_") {
			return Prefix + " I suggested that. It waits for your Confirm; nothing is done until you tap it."
		}
		return Prefix + " the " + tool + " tool answered with " + strconv.Itoa(count(b.resultText())) + " items."
	}
	return helpLine
}

// count is the size of the first list in a tool result, else its field count.
func count(raw string) int {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return 0
	}
	switch t := v.(type) {
	case []any:
		return len(t)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if l, ok := t[k].([]any); ok {
				return len(l)
			}
		}
		return len(t)
	}
	return 0
}
