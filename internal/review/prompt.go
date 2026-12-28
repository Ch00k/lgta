package review

import (
	_ "embed"
	"strings"
	"text/template"

	"github.com/Ch00k/lgta/internal/agent"
)

//go:embed reviewer.md
var reviewerInstructions string

//go:embed judge.md
var judgeInstructions string

var (
	reviewerTemplate = template.Must(template.New("reviewer").Parse(reviewerInstructions))
	judgeTemplate    = template.Must(template.New("judge").Parse(judgeInstructions))
)

// reviewerPrompt returns the instructions for a reviewer. They hold no text from the change itself. An empty focus means
// everything.
func reviewerPrompt(provided inputs, focus string) string {
	return fillIn(reviewerTemplate, provided, focus)
}

// judgePrompt returns the instructions for the judge. They hold no text from the change, the findings or the threads.
func judgePrompt(provided inputs) string {
	return fillIn(judgeTemplate, provided, "")
}

func fillIn(instructions *template.Template, provided inputs, focus string) string {
	var prompt strings.Builder

	err := instructions.Execute(&prompt, struct {
		inputs
		Checkout string
		Inputs   string
		Focus    string
	}{provided, agent.CheckoutDir, agent.InputsDir, focus})
	if err != nil {
		panic(err) // only a mistake in the template itself can cause this
	}

	return prompt.String()
}
