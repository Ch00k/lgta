package agent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// mainInputs are the inputs of the tools that need no name next to their value, in the order in which a person would write
// them.
var mainInputs = []string{"pattern", "file_path", "path"}

// inShell matches a command that Codex runs, with the quoted script as its group.
var inShell = regexp.MustCompile(`(?s)^/bin/(?:ba|z)?sh -l?c (.+)$`)

// StepSays describes something that the model or its tool says, for Progress. The verb is such as "thinks".
func StepSays(verb, text string) string { return verb + ": " + Excerpt(text) }

// StepTool describes the use of a tool, for Progress, such as "Grep func main internal glob=*.go". The input is JSON.
func StepTool(tool string, input jsontext.Value) string {
	var inputs map[string]jsontext.Value
	if err := json.Unmarshal(input, &inputs, jsontext.AllowInvalidUTF8(true)); err != nil {
		return Excerpt(tool + " " + string(input))
	}

	parts := []string{tool}

	for _, name := range mainInputs {
		if value, ok := inputs[name]; ok {
			text := plain(value)
			if name != "pattern" {
				text = inCheckout(text)
			}

			parts = append(parts, text)
			delete(inputs, name)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		parts = append(parts, name+"="+plain(inputs[name]))
	}

	return Excerpt(strings.Join(parts, " "))
}

// plain returns a text without its quotes, and any other value as it is.
func plain(value jsontext.Value) string {
	var text string
	if value.Kind() != '"' || json.Unmarshal(value, &text, jsontext.AllowInvalidUTF8(true)) != nil {
		return string(value)
	}

	return text
}

// inCheckout leaves out the directory that everything is in.
func inCheckout(path string) string {
	if path == CheckoutDir || path == CheckoutDir+"/" {
		return "."
	}

	return strings.TrimPrefix(path, CheckoutDir+"/")
}

// StepCommand describes a command that the agent runs, for Progress, without the shell around it.
func StepCommand(command string) string {
	if match := inShell.FindStringSubmatch(command); match != nil {
		command = unquote(match[1])
	}

	return Excerpt("$ " + command)
}

// oneQuoted matches a script that is in quotes as a whole. Codex can also put it together from several quoted pieces.
var oneQuoted = regexp.MustCompile(`(?s)^(?:'((?:[^']|'\\'')*)'|"((?:[^"\\]|\\.)*)")$`)

// unquote removes the quotes around a script and what they needed inside. A script in several pieces stays as it is.
func unquote(script string) string {
	match := oneQuoted.FindStringSubmatch(script)

	switch {
	case match == nil:
		return script
	case match[1] != "":
		return strings.ReplaceAll(match[1], `'\''`, "'")
	default:
		return strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\$`, "$", "\\`", "`").Replace(match[2])
	}
}
