package agent

import (
	_ "embed"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// DropKind is why the judge leaves out a finding.
type DropKind string

// The kinds of reasons.
const (
	DropDisproved     DropKind = "disproved"      // the code does not do what the finding says
	DropNotADefect    DropKind = "not_a_defect"   // it is true, but nothing that a review reports
	DropAlreadyRaised DropKind = "already_raised" // a thread raises or settles it
)

var dropKinds = []DropKind{DropDisproved, DropNotADefect, DropAlreadyRaised}

// EarlierState is what became of a finding of an earlier review.
type EarlierState string

// The states of earlier findings.
const (
	EarlierOpen     EarlierState = "open"     // the defect is still in the code
	EarlierFixed    EarlierState = "fixed"    // it was there, and the code shows that it is gone
	EarlierAnswered EarlierState = "answered" // a member's reply settles it: the code is meant to be so, or the finding was wrong
)

var earlierStates = []EarlierState{EarlierOpen, EarlierFixed, EarlierAnswered}

// Judgement is what the judge makes of the findings of all reviewers. The IDs in it are those that the judge was given,
// but nothing guarantees that they exist or that all of them are there.
type Judgement struct {
	Kept    []KeptFinding
	Dropped []DroppedFinding
	Earlier []EarlierFinding
}

// KeptFinding is a finding as the judge words it. It stands for one or several findings about the same defect.
type KeptFinding struct {
	IDs []string `json:"ids"`
	Finding
}

// DroppedFinding is a finding that the judge leaves out.
type DroppedFinding struct {
	ID     string   `json:"id"`
	Reason string   `json:"reason"`
	Kind   DropKind `json:"kind"`
	Thread *string  `json:"thread"` // the ID of the thread that raises or settles it
}

// EarlierFinding says what became of a finding of an earlier review.
type EarlierFinding struct {
	Thread string       `json:"thread"` // the ID of the thread that the finding started
	Reason string       `json:"reason"`
	State  EarlierState `json:"state"`
}

//go:embed judgement.schema.json
var judgementSchema []byte

// JudgementSchema returns the JSON schema of the output that ParseJudgement reads. It has the same restrictions as
// FindingsSchema.
func JudgementSchema() jsontext.Value {
	return slices.Clone(judgementSchema)
}

// ParseJudgement reads the output of the judge. When some entries are invalid it returns the others together with a list
// of what is wrong. An output of another form is an error.
func ParseJudgement(output []byte) (Judgement, []error, error) {
	var parsed struct {
		Kept    rawList `json:"kept"`
		Dropped rawList `json:"dropped"`
		Earlier rawList `json:"earlier"`
	}

	if err := parseLists("judgement", output, &parsed); err != nil {
		return Judgement{}, nil, err
	}

	kept, problems := parseEach("kept finding", parsed.Kept, (*KeptFinding).check)
	dropped, wrongDropped := parseEach("dropped finding", parsed.Dropped, (*DroppedFinding).validate)
	earlier, wrongEarlier := parseEach("earlier finding", parsed.Earlier, (*EarlierFinding).validate)

	return Judgement{Kept: kept, Dropped: dropped, Earlier: earlier},
		slices.Concat(problems, wrongDropped, wrongEarlier), nil
}

func (d *DroppedFinding) validate() error {
	switch {
	case !slices.Contains(dropKinds, d.Kind):
		return fmt.Errorf("kind %q is not disproved, not_a_defect or already_raised", d.Kind)
	case strings.TrimSpace(d.Reason) == "":
		return errors.New("the reason is empty")
	case d.Kind == DropAlreadyRaised && d.Thread == nil:
		return errors.New("the thread is missing")
	}

	return nil
}

func (e *EarlierFinding) validate() error {
	switch {
	case !slices.Contains(earlierStates, e.State):
		return fmt.Errorf("state %q is not open, fixed or answered", e.State)
	case strings.TrimSpace(e.Reason) == "":
		return errors.New("the reason is empty")
	}

	return nil
}
