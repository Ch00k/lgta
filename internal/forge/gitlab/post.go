package gitlab

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/Ch00k/lgta/internal/forge"
)

// maxSuggestionReach is how far above its line a comment can suggest a replacement.
const maxSuggestionReach = 100

const (
	// maxLimitWait is how long a review that is partly up waits for limits of GitLab.
	maxLimitWait = time.Hour
	// limitPause is how long it waits when GitLab does not say until when.
	limitPause = time.Minute
)

// posting is the state of putting one review on a change.
//
// The comments are prepared as draft notes, which only the user can see, and published together.
type posting struct {
	client *Client
	change forge.Change
	review forge.Review

	user     int64
	lastNote int64          // the newest note on the change before this review
	others   map[int64]bool // the draft notes that the user already had

	summary string
	drafts  []*draft
	texts   map[string]bool // of all draft notes that GitLab was asked to create
	// isUnsure says that a request for a draft note failed in an unclear way, so GitLab can still create it.
	isUnsure bool
	// keepsDrafts says that the draft notes stay after a failure, because the rest of the review is up.
	keepsDrafts bool
}

// draft is a draft note of this review.
type draft struct {
	id      int64  // 0 when it is still to be created, see repair
	text    string // as it was sent
	comment forge.ReviewComment
}

// Post implements forge.Forge.
func (c *Client) Post(ctx context.Context, change forge.Change, review forge.Review) (string, error) {
	p := &posting{
		client:  c,
		change:  change,
		review:  review,
		others:  map[int64]bool{},
		summary: forge.Join(review.Marker, c.silence(review.Summary)),
		texts:   map[string]bool{},
	}

	if err := p.lookAround(ctx); err != nil {
		return "", err
	}

	address, err := p.run(ctx)
	if err != nil {
		return "", errors.Join(err, p.discard(context.WithoutCancel(ctx)))
	}

	return address, nil
}

// doing describes an action on the change for an error.
func (p *posting) doing(action string) string {
	return fmt.Sprintf("%s %s!%d", action, p.change.Repo, p.change.Number)
}

// lookAround remembers what is there before the review, and deletes what an earlier attempt to post the same review has
// left: the limit that ended it can have kept discard from doing that.
func (p *posting) lookAround(ctx context.Context) error {
	var err error
	if p.user, err = p.client.userID(ctx); err != nil {
		return err
	}

	notes, _, err := p.client.api.Notes.ListMergeRequestNotes(p.change.Repo, int64(p.change.Number),
		&gitlab.ListMergeRequestNotesOptions{
			ListOptions: gitlab.ListOptions{PerPage: 1}, OrderBy: new("created_at"), Sort: new("desc"),
		}, gitlab.WithContext(ctx))
	if err != nil {
		return p.client.explain(err, p.doing("getting the comments of"))
	}

	for _, note := range notes {
		p.lastNote = note.ID
	}

	drafts, err := p.listDrafts(ctx)
	if errors.Is(err, gitlab.ErrNotFound) {
		// The change itself was found just now.
		return fmt.Errorf("%s has no draft notes in its API, which lgta needs to post a review at once; "+
			"it takes GitLab 17.0 or later", p.client.site.Host)
	}

	if err != nil {
		return p.client.explain(err, p.doing("getting the draft notes on"))
	}

	own := map[string]bool{}

	for _, comment := range p.review.Comments {
		// Without the marker, the user can have written the same.
		if comment.Marker != "" {
			own[p.client.noteText(comment)], own[p.client.noteText(withoutPlace(comment))] = true, true
		}
	}

	for _, note := range drafts {
		if !own[note.Note] {
			p.others[note.ID] = true
			continue
		}

		if err := p.deleteDraft(ctx, note.ID); err != nil {
			return errors.Join(err, p.leftover())
		}
	}

	return nil
}

func (p *posting) listDrafts(ctx context.Context) ([]*gitlab.DraftNote, error) {
	return all(func(page gitlab.ListOptions) ([]*gitlab.DraftNote, *gitlab.Response, error) {
		return p.client.api.DraftNotes.ListDraftNotes(p.change.Repo, int64(p.change.Number),
			&gitlab.ListDraftNotesOptions{ListOptions: page}, gitlab.WithContext(ctx))
	})
}

// run posts the review and returns the address of the summary.
func (p *posting) run(ctx context.Context) (string, error) {
	for _, comment := range p.review.Comments {
		created, err := p.prepare(ctx, comment)
		if err != nil {
			return "", err
		}

		p.drafts = append(p.drafts, created)
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}

	// From here on people can see the review, so it is finished even when the user stops the program.
	going := context.WithoutCancel(ctx)

	if failure := p.publish(going); failure != nil {
		posted, err := p.postedNotes(going)
		if len(posted) == 0 {
			explained := p.client.explain(failure, p.doing("publishing the review of"))
			if err != nil || isUnclear(failure) {
				explained = fmt.Errorf("%w; the review can be up nevertheless, so look at %s before you try again",
					explained, p.change.URL)
			}

			return "", explained
		}
	}

	address, err := p.finish(ctx)
	if err != nil && len(p.drafts) > 0 {
		return "", fmt.Errorf("%w; the rest of the review is up at %s", err, p.change.URL)
	}

	return address, err
}

// finish completes a review. When GitLab wants fewer requests and something is up already, it waits, because the caller
// cannot post the review again. Only this wait ends when ctx is cancelled.
func (p *posting) finish(ctx context.Context) (string, error) {
	deadline := time.Now().Add(maxLimitWait)

	for {
		address, err := p.complete(context.WithoutCancel(ctx))

		limited, ok := errors.AsType[*forge.RateLimitError](err)
		if !ok || len(p.drafts) == 0 {
			return address, err
		}

		pause := limitPause
		if !limited.RetryAt.IsZero() {
			pause = max(time.Until(limited.RetryAt), p.client.checkInterval)
		}

		if next := time.Now().Add(pause); next.Before(deadline) {
			if p.review.Log != nil {
				p.review.Log("A part of the review is up at %s; going on at %s: %v",
					p.change.URL, next.Local().Format("15:04"), err)
			}

			select {
			case <-time.After(pause):
				continue
			case <-ctx.Done():
			}
		}

		p.keepsDrafts = true

		// This error does not wrap the limit, because the caller would wait for it to post the review again.
		return "", errors.New(err.Error())
	}
}

// prepare creates the draft note for a comment, in its place if GitLab accepts that.
func (p *posting) prepare(ctx context.Context, comment forge.ReviewComment) (*draft, error) {
	if comment.Place == nil {
		return p.createDraft(ctx, comment)
	}

	text := p.client.noteText(comment)

	note, err := p.createNote(ctx, text, &gitlab.PositionOptions{
		PositionType: new("text"),
		// GitLab finds the matching revision of the target branch itself.
		BaseSHA:   &p.review.MergeBaseSHA,
		StartSHA:  &p.review.MergeBaseSHA,
		HeadSHA:   &p.review.HeadSHA,
		OldPath:   &comment.Place.OldPath,
		NewPath:   &comment.Place.Path,
		OldLine:   lineNumber(comment.Place.Last.Old),
		NewLine:   lineNumber(comment.Place.Last.New),
		LineRange: lineRange(comment.Place),
	})

	if err == nil && note.LineCode != "" {
		return &draft{id: note.ID, text: text, comment: comment}, nil
	}

	// GitLab answers some places that it does not know with an error. It accepts most of them but gives them no line code,
	// and never publishes such a draft note.
	if err != nil && !isBadRequest(err) {
		return nil, p.client.explain(err, p.doing("preparing a comment on"))
	}

	if err == nil {
		if err := p.deleteDraft(ctx, note.ID); err != nil {
			return nil, err
		}
	}

	return p.createDraft(ctx, withoutPlace(comment))
}

// isBadRequest reports whether GitLab understood a request but could not do what it says. It answers an unknown commit
// with an internal error.
func isBadRequest(err error) bool {
	var refused *gitlab.ErrorResponse

	return errors.As(err, &refused) && slices.Contains([]int{
		http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusInternalServerError,
	}, refused.StatusCode)
}

// createDraft creates a draft note without a place.
func (p *posting) createDraft(ctx context.Context, comment forge.ReviewComment) (*draft, error) {
	text := p.client.noteText(comment)

	note, err := p.createNote(ctx, text, nil)
	if err != nil {
		return nil, p.client.explain(err, p.doing("preparing a comment on"))
	}

	return &draft{id: note.ID, text: text, comment: comment}, nil
}

func (p *posting) createNote(
	ctx context.Context,
	text string,
	position *gitlab.PositionOptions,
) (*gitlab.DraftNote, error) {
	p.texts[text] = true

	note, _, err := p.client.api.DraftNotes.CreateDraftNote(p.change.Repo, int64(p.change.Number),
		&gitlab.CreateDraftNoteOptions{Note: &text, Position: position}, gitlab.WithContext(ctx))
	p.isUnsure = err != nil && isUnclear(err)

	return note, err
}

func (p *posting) deleteDraft(ctx context.Context, id int64) error {
	_, err := p.client.api.DraftNotes.DeleteDraftNote(p.change.Repo, int64(p.change.Number), id,
		gitlab.WithContext(ctx))
	if err != nil && !errors.Is(err, gitlab.ErrNotFound) {
		return p.client.explain(err, p.doing("deleting a draft note on"))
	}

	return nil
}

// publish publishes the draft notes of this review, together with the summary where possible.
//
// GitLab before 19.7 can publish either all draft notes of a user or a single one. If the user has others there, this
// publishes them one by one, because those must stay as they are.
func (p *posting) publish(ctx context.Context) error {
	if len(p.drafts) == 0 {
		return nil
	}

	takesSummary := p.client.publishesSelection(ctx)
	if !takesSummary {
		all, err := p.listDrafts(ctx)
		if err != nil {
			return err
		}

		if len(all) != len(p.drafts) {
			return p.publishEach(ctx)
		}
	}

	selection := struct {
		IDs  []int64 `json:"ids"`
		Note string  `json:"note"`
	}{Note: p.summary}

	for _, note := range p.drafts {
		selection.IDs = append(selection.IDs, note.id)
	}

	path := fmt.Sprintf("projects/%s/merge_requests/%d/draft_notes/bulk_publish",
		gitlab.PathEscape(p.change.Repo), p.change.Number)

	request, err := p.client.api.NewRequest(http.MethodPost, path, selection,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx)})
	if err != nil {
		return err
	}

	return p.settle(ctx, p.drafts, takesSummary, func() error {
		_, err := p.client.api.Do(request, nil)
		return err
	})
}

// publishEach publishes the draft notes one by one. It goes on after one that GitLab refuses, but not after a limit. When
// some are up, it returns no error, because complete sees to the others.
func (p *posting) publishEach(ctx context.Context) error {
	var (
		refusal error
		isAnyUp bool
	)

	for _, note := range p.drafts {
		err := p.publishOne(ctx, note)
		if err != nil && isUnclear(err) {
			return err
		}

		if isLimit(err) {
			// Also after a refusal: the caller posts the review again after a limit.
			refusal = err
			break
		}

		refusal, isAnyUp = cmp.Or(refusal, err), isAnyUp || err == nil
	}

	if isAnyUp {
		return nil
	}

	return refusal
}

func (p *posting) publishOne(ctx context.Context, note *draft) error {
	return p.settle(ctx, []*draft{note}, false, func() error {
		_, err := p.client.api.DraftNotes.PublishDraftNote(p.change.Repo, int64(p.change.Number), note.id,
			gitlab.WithContext(ctx))

		return err
	})
}

// isUnclear reports whether GitLab can still be busy with a failed request: when the connection was lost, or when a
// server in front of it gave the answer.
func isUnclear(err error) bool {
	var refused *gitlab.ErrorResponse

	return !errors.Is(err, gitlab.ErrNotFound) &&
		(!errors.As(err, &refused) || refused.StatusCode > http.StatusInternalServerError)
}

// isLimit reports whether GitLab did nothing because it wants fewer requests.
func isLimit(err error) bool {
	refused, ok := errors.AsType[*gitlab.ErrorResponse](err)

	return ok && refused.StatusCode == http.StatusTooManyRequests
}

// settle sends a request that publishes draft notes, the summary, or both. When it fails in an unclear way, settle waits
// until they are up, or until GitLab must have given up. It returns the error if they are not up then.
func (p *posting) settle(ctx context.Context, notes []*draft, withSummary bool, send func() error) error {
	deadline := time.Now().Add(p.client.settleTime)

	failure := send()
	if failure == nil || !isUnclear(failure) {
		return failure
	}

	for {
		if p.isUp(ctx, notes, withSummary) {
			return nil
		}

		if time.Now().After(deadline) {
			return failure
		}

		time.Sleep(p.client.checkInterval)
	}
}

// isUp reports whether these draft notes are gone, and the summary is up if it was asked for.
func (p *posting) isUp(ctx context.Context, notes []*draft, withSummary bool) bool {
	left, err := p.left(ctx, notes)
	if err != nil || len(left) > 0 {
		return false
	}

	if !withSummary {
		return true
	}

	posted, err := p.postedNotes(ctx)

	return err == nil && p.summaryID(posted) != 0
}

// left returns those of the draft notes that are not published yet.
func (p *posting) left(ctx context.Context, notes []*draft) ([]*draft, error) {
	if len(notes) == 0 {
		return nil, nil
	}

	all, err := p.listDrafts(ctx)
	if err != nil {
		return nil, p.client.explain(err, p.doing("getting the draft notes on"))
	}

	var left []*draft

	for _, note := range notes {
		if note.id == 0 || slices.ContainsFunc(all, func(d *gitlab.DraftNote) bool { return d.ID == note.id }) {
			left = append(left, note)
		}
	}

	return left, nil
}

// publishesSelection reports whether GitLab can publish some of a user's draft notes at once. If its version is not
// known, the answer is no: an older GitLab ignores the selection and publishes all.
func (c *Client) publishesSelection(ctx context.Context) bool {
	if c.site.Host == "gitlab.com" {
		return true
	}

	metadata, _, err := c.api.Metadata.GetMetadata(gitlab.WithContext(ctx))
	if err != nil {
		return false
	}

	var major, minor int
	if _, err := fmt.Sscanf(metadata.Version, "%d.%d", &major, &minor); err != nil {
		return false
	}

	return major > 19 || (major == 19 && minor >= 7)
}

// postedNotes returns the IDs of the notes of this review that are up, by their text. Several can have the same.
func (p *posting) postedNotes(ctx context.Context) (map[string][]int64, error) {
	posted := map[string][]int64{}
	page := gitlab.ListOptions{PerPage: pageSize, Page: 1}

	for page.Page != 0 {
		notes, response, err := p.client.api.Notes.ListMergeRequestNotes(p.change.Repo, int64(p.change.Number),
			&gitlab.ListMergeRequestNotesOptions{
				ListOptions: page, OrderBy: new("created_at"), Sort: new("desc"),
			}, gitlab.WithContext(ctx))
		if err != nil {
			return nil, p.client.explain(err, p.doing("getting the comments of"))
		}

		// The order is that of the time, which has no fractions of a second for a summary.
		if !slices.ContainsFunc(notes, func(note *gitlab.Note) bool { return note.ID > p.lastNote }) {
			break
		}

		for _, note := range notes {
			text := strings.TrimSpace(note.Body)
			if note.ID > p.lastNote && note.Author.ID == p.user && (p.texts[text] || text == p.summary) {
				posted[text] = append(posted[text], note.ID)
			}
		}

		page.Page = response.NextPage
	}

	return posted, nil
}

// summaryID returns the ID of the summary, or 0 if it is not up. A comment can have the same text.
func (p *posting) summaryID(posted map[string][]int64) int64 {
	comments := 0

	for _, note := range p.drafts {
		if note.text == p.summary {
			comments++
		}
	}

	if ids := posted[p.summary]; len(ids) > comments {
		return ids[0]
	}

	return 0
}

// complete adds what is missing from a review that is partly up, and returns the address of the summary. After a limit it
// can be called again.
func (p *posting) complete(ctx context.Context) (string, error) {
	left, err := p.left(ctx, p.drafts)
	if err != nil {
		return "", err
	}

	posted, err := p.postedNotes(ctx)
	if err != nil {
		return "", err
	}

	// A failure in the middle can leave the draft note of a comment that is up. The others of the same text account for
	// their own.
	up := map[string]int{}
	for text, ids := range posted {
		up[text] = len(ids)
	}

	for _, note := range p.drafts {
		if !slices.Contains(left, note) {
			up[note.text]--
		}
	}

	for _, note := range left {
		if up[note.text] > 0 {
			up[note.text]--

			err = p.deleteDraft(ctx, note.id)
		} else {
			err = p.repair(ctx, note)
		}

		if err != nil {
			return "", err
		}
	}

	// GitLab takes the summary along with the draft notes only in newer versions.
	id := p.summaryID(posted)
	if id == 0 {
		if id, err = p.postSummary(ctx); err != nil {
			return "", err
		}
	}

	return noteURL(p.change, id), nil
}

// repair publishes a draft note that is left. GitLab keeps one, with or without an error, when its place has become
// invalid. That one goes up without a place.
func (p *posting) repair(ctx context.Context, note *draft) error {
	const doing = "publishing a comment on"

	if note.id != 0 {
		if err := p.publishOne(ctx, note); err != nil && (isUnclear(err) || isLimit(err)) {
			return p.client.explain(err, p.doing(doing))
		}

		left, err := p.left(ctx, []*draft{note})
		if err != nil || len(left) == 0 {
			return err
		}

		if err := p.deleteDraft(ctx, note.id); err != nil {
			return err
		}

		*note = draft{comment: withoutPlace(note.comment)}
	}

	again, err := p.createDraft(ctx, note.comment)
	if err != nil {
		return err
	}

	*note = *again

	if err := p.publishOne(ctx, note); err != nil {
		return p.client.explain(err, p.doing(doing))
	}

	return nil
}

// postSummary posts the summary as a note of its own and returns its ID.
func (p *posting) postSummary(ctx context.Context) (int64, error) {
	var id int64

	err := p.settle(ctx, nil, true, func() error {
		note, _, err := p.client.api.Notes.CreateMergeRequestNote(p.change.Repo, int64(p.change.Number),
			&gitlab.CreateMergeRequestNoteOptions{Body: &p.summary}, gitlab.WithContext(ctx))
		if err == nil {
			id = note.ID
		}

		return err
	})
	if err != nil {
		return 0, p.client.explain(err, p.doing("posting the summary on"))
	}

	if id == 0 {
		posted, err := p.postedNotes(ctx)
		if err != nil {
			return 0, err
		}

		id = p.summaryID(posted)
	}

	return id, nil
}

// leftover says that draft notes of the review can be there.
func (p *posting) leftover() error {
	return &forge.LeftoverError{Advice: "draft notes of the review may be left on " + p.change.URL +
		"; only you see them, delete them there"}
}

// discard deletes the draft notes of this review that are left after a failure, unless it keeps them for the user.
func (p *posting) discard(ctx context.Context) error {
	if p.keepsDrafts {
		return &forge.LeftoverError{Advice: "comments that are missing on " + p.change.URL +
			" can be draft notes there, which only you see; publish or delete them"}
	}

	if len(p.texts) == 0 {
		return nil
	}

	if p.isUnsure {
		time.Sleep(p.client.checkInterval)
	}

	left, err := p.listDrafts(ctx)
	if err != nil {
		return p.leftover()
	}

	for _, note := range left {
		isKnown := slices.ContainsFunc(p.drafts, func(d *draft) bool { return d.id == note.ID })
		isLost := !isKnown && !p.others[note.ID] && p.texts[note.Note]

		if !isKnown && !isLost {
			continue
		}

		if err := p.deleteDraft(ctx, note.ID); err != nil {
			return p.leftover()
		}

		if isLost {
			p.isUnsure = false
		}
	}

	if p.isUnsure {
		return p.leftover()
	}

	return nil
}

// withoutPlace returns the comment as one on the whole change, which says where it belongs.
func withoutPlace(comment forge.ReviewComment) forge.ReviewComment {
	if comment.Place == nil {
		return comment
	}

	place := *comment.Place
	first, last, path := place.First.New, place.Last.New, place.Path

	beforeChange := last == 0
	if beforeChange {
		first, last, path = place.First.Old, place.Last.Old, place.OldPath
	}

	// The first line is only on the other side of the diff.
	if first == 0 {
		first = last
	}

	comment.Place = nil
	comment.Body = forge.Location(path, first, last, beforeChange) + ":\n\n" + comment.Body

	return comment
}

// noteText returns the Markdown of a whole comment.
func (c *Client) noteText(comment forge.ReviewComment) string {
	return forge.Join(comment.Marker, c.textWithSuggestion(comment), comment.Footer)
}

// textWithSuggestion returns the body of a comment with its suggestion.
func (c *Client) textWithSuggestion(comment forge.ReviewComment) string {
	if comment.Suggestion == nil {
		return forge.Close(c.silence(comment.Body))
	}

	// Without a character that GitLab does not accept, the code can need a longer fence.
	body, replacement := comment.Body, forge.Normalise(*comment.Suggestion)
	comment.Suggestion = &replacement

	switch above, ok := suggestionReach(comment); {
	case ok:
		return c.silenceWithCode(body, "", fmt.Sprintf("suggestion:-%d+0", above), replacement)
	case replacement == "":
		return forge.Join(forge.Close(c.silence(body)), "Suggestion: delete these lines.")
	default:
		return c.silenceWithCode(body, "Suggestion:", "", replacement)
	}
}

// suggestionReach returns how many lines above the last one a suggestion replaces, and whether GitLab can apply it.
func suggestionReach(comment forge.ReviewComment) (int, bool) {
	if comment.Place == nil || comment.Place.First.New == 0 || comment.Place.Last.New == 0 {
		return 0, false
	}

	// GitLab reads empty lines as no lines, and would delete the code.
	if *comment.Suggestion != "" && strings.TrimSpace(*comment.Suggestion) == "" {
		return 0, false
	}

	above := comment.Place.Last.New - comment.Place.First.New

	return above, above >= 0 && above <= maxSuggestionReach && forge.FitsBlock(*comment.Suggestion)
}

// lineRange returns the lines of a place that has several.
func lineRange(place *forge.Place) *gitlab.LineRangeOptions {
	if place.First == place.Last {
		return nil
	}

	return &gitlab.LineRangeOptions{Start: linePosition(place.First), End: linePosition(place.Last)}
}

// linePosition describes one end of a range. GitLab works out its own code for the line.
func linePosition(line forge.Line) *gitlab.LinePositionOptions {
	position := &gitlab.LinePositionOptions{OldLine: lineNumber(line.Old), NewLine: lineNumber(line.New)}

	switch {
	case line.Old == 0:
		position.Type = new("new")
	case line.New == 0:
		position.Type = new("old")
	}

	return position
}

// lineNumber returns nothing for 0, which stands for a line that does not exist.
func lineNumber(number int) *int64 {
	if number == 0 {
		return nil
	}

	return new(int64(number))
}
