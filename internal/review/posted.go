package review

import (
	"cmp"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

// PostedReview is a review as the threads of its change show it, whichever machine ran it.
type PostedReview struct {
	Marker   Marker
	Thread   forge.Thread // that the summary starts
	Findings []PostedFinding
}

// PostedFinding is a finding that lgta posted.
type PostedFinding struct {
	Number    int            // in its review, from 1
	Severity  agent.Severity // empty when somebody has rewritten the comment, like Title and Reviewers
	Title     string
	Body      string // Markdown, with the suggestion
	Reviewers []string
	Unchecked bool // the judge did not check it
	Thread    forge.Thread
	// InSummary says that the finding has no thread of its own, so Thread is that of the summary: the diff does not show
	// its lines, or the forge took no comments on lines.
	InSummary bool
}

// Summary returns the text of the review without its marker and the findings in it.
func (r PostedReview) Summary() string {
	text, _ := splitSummary(r.Thread)
	return readable(withoutMarker(text))
}

// entryPattern matches what OpenThread.describe returns for a list: the address, and the title if there is one. A file
// name can have brackets, but only within its code, so that it cannot pass for the address.
var entryPattern = regexp.MustCompile("^- \\[(?:comment|`[^`]+`[^`\\]]*)\\]\\(([^()\\s]+)\\)(?:: (.*))?$")

// Settled reports whether the review found a finding of an earlier one fixed or settled, as far as its summary says so.
// Otherwise it returns nil, also when the list with the finding is cut.
func (r PostedReview) Settled(earlier PostedFinding) *bool {
	isOpen, isSettled := r.lists(openHeading, earlier), r.lists(settledHeading, earlier)
	if isOpen == isSettled {
		return nil
	}

	return &isSettled
}

// lists reports whether the list with this heading in the summary has the finding.
func (r PostedReview) lists(heading string, earlier PostedFinding) bool {
	_, after, _ := strings.Cut("\n"+r.Summary()+"\n", "\n"+heading+"\n")

	for line := range strings.Lines(strings.TrimLeft(after, "\n")) {
		entry := entryPattern.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if entry == nil {
			// The code of a file name with a backtick is not matched, and the next entry can be the right one.
			if strings.HasPrefix(line, "- ") {
				continue
			}

			return false
		}

		// The findings in a summary share its address.
		if canonical(entry[1]) == canonical(earlier.Thread.URL) &&
			(!earlier.InSummary || entry[2] == escapeName(findingName(earlier.Severity, earlier.Title))) {
			return true
		}
	}

	return false
}

// canonical returns an address in the form that all ways to write it share. In a posted text, GitHub has a digit of it
// encoded and GitLab a port, so that they do not react to it.
func canonical(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}

	defaultPort := map[string]string{"http": "80", "https": "443"}[parsed.Scheme]
	port := cmp.Or(strings.TrimLeft(parsed.Port(), "0"), defaultPort)
	parsed.Host, parsed.RawPath = net.JoinHostPort(parsed.Hostname(), port), ""

	return parsed.String()
}

// countOpen counts the findings of all reviews that nobody resolved and that the last review did not find fixed or settled.
func countOpen(threads []forge.Thread) int {
	reviews, findings := PostedReviews(threads)
	if len(reviews) == 0 {
		return 0
	}

	for _, review := range reviews {
		findings = append(findings, review.Findings...)
	}

	open, last := 0, reviews[len(reviews)-1]

	for _, finding := range findings {
		isSettled := last.Settled(finding)
		if !finding.Thread.Resolved && (isSettled == nil || !*isSettled) {
			open++
		}
	}

	return open
}

// Posted returns when the review went up.
func (r PostedReview) Posted() time.Time { return r.Thread.Comments[0].CreatedAt }

// PostedReviews finds the reviews and their findings in the threads of a change, which are in the order of time.
//
// A finding belongs to the review whose summary went up at about the same time: posting takes seconds, and a review takes
// longer. The loose findings are those whose own summary is missing, because posting failed before it. The nearest review
// has no finding with their number, or a nearer one.
//
// A summary that only says that nothing was new is not a review of its own, but its revision counts as reviewed.
func PostedReviews(threads []forge.Thread) (reviews []PostedReview, loose []PostedFinding) {
	for _, thread := range threads {
		marker, ok := ReadMarker(thread)
		if !ok {
			continue
		}

		if last := len(reviews) - 1; last >= 0 && marker.Result == resultNothingNew {
			reviews[last].Marker.Head, reviews[last].Marker.Base = marker.Head, marker.Base
			continue
		}

		review := PostedReview{Marker: marker, Thread: thread}

		_, inside := splitSummary(thread)
		for _, finding := range inside {
			read := readFinding(finding, thread)
			read.InSummary = true
			review.Findings = append(review.Findings, read)
		}

		reviews = append(reviews, review)
	}

	for _, thread := range threads {
		number := findingNumber(thread)
		if number == 0 {
			continue
		}

		finding := readFinding(numberedFinding{number: number, text: withoutMarker(thread.Comments[0].Body)}, thread)
		if len(reviews) == 0 {
			loose = append(loose, finding)
			continue
		}

		distances := make([]time.Duration, len(reviews))
		for i, review := range reviews {
			distances[i] = review.distance(finding)
		}

		nearest := &reviews[slices.Index(distances, slices.Min(distances))]
		nearest.Findings = append(nearest.Findings, finding)
	}

	for i := range reviews {
		loose = append(loose, reviews[i].takeLoose()...)
	}

	return reviews, loose
}

// distance returns how long before or after the review the finding went up.
func (r PostedReview) distance(finding PostedFinding) time.Duration {
	return r.Posted().Sub(finding.Thread.Comments[0].CreatedAt).Abs()
}

// takeLoose sorts the findings by number and removes those that cannot be of this review.
func (r *PostedReview) takeLoose() []PostedFinding {
	slices.SortStableFunc(r.Findings, func(a, b PostedFinding) int {
		return cmp.Or(cmp.Compare(a.Number, b.Number), cmp.Compare(r.distance(a), r.distance(b)))
	})

	var own, loose []PostedFinding

	for _, finding := range r.Findings {
		isTaken := len(own) > 0 && own[len(own)-1].Number == finding.Number
		if isTaken || finding.Number > r.Marker.Findings {
			loose = append(loose, finding)
		} else {
			own = append(own, finding)
		}
	}

	r.Findings = own

	return loose
}

// footerPattern matches the line of a posted finding that says who found it.
var footerPattern = regexp.MustCompile(`(?m)^<sub>Found by (.+)</sub>\s*\z`)

// codePattern matches the names in that line.
var codePattern = regexp.MustCompile("`([^`]+)`")

// readFinding reads a finding that is in the thread.
func readFinding(posted numberedFinding, thread forge.Thread) PostedFinding {
	finding := PostedFinding{Number: posted.number, Thread: thread}
	body := readable(posted.text)

	if footer := footerPattern.FindStringSubmatchIndex(body); footer != nil {
		origin := body[footer[2]:footer[3]]
		finding.Unchecked = strings.HasSuffix(origin, uncheckedNote)

		for _, name := range codePattern.FindAllStringSubmatch(origin, -1) {
			finding.Reviewers = append(finding.Reviewers, name[1])
		}

		body = body[:footer[0]]
	}

	if headline := headlinePattern.FindStringSubmatch(body); headline != nil {
		finding.Severity = agent.Severity(strings.ToLower(headline[2]))
		finding.Title = headline[3]

		// A finding without a place has its lines in front of the headline.
		before, after, _ := strings.Cut(body, headline[0])
		body = forge.Join(strings.TrimSpace(before), strings.TrimSpace(after))
	}

	finding.Body = strings.TrimSpace(body)

	return finding
}

// withoutMarker returns a posted text without its first line.
func withoutMarker(text string) string {
	_, rest, _ := strings.Cut(text, "\n")
	return rest
}

// readable returns a posted text without the characters that only keep the forge from reacting to it.
func readable(text string) string {
	return strings.TrimSpace(Printable(strings.ReplaceAll(text, "\r\n", "\n")))
}
