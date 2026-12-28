package gitlab

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/forge"
)

// server is a GitLab with one merge request, which keeps draft notes and notes the way gitlab.com does. The handlers in
// broken replace its answers, by method and the end of the path.
type server struct {
	version  string // empty when the token cannot read it
	drafts   []fakeDraft
	notes    []string // the text of each; its ID is 101 or higher
	nextID   int64
	broken   map[string]http.HandlerFunc
	requests []string // the method and the end of the path
	later    func()   // runs once, after the next look at the draft notes
	// limited answers a request instead of all others if it is there and returns true.
	limited func(w http.ResponseWriter, r *http.Request) bool
}

type fakeDraft struct {
	ID       int64         `json:"id"`
	Note     string        `json:"note"`
	LineCode string        `json:"line_code"`
	Position *fakePosition `json:"position"`
}

type fakePosition struct {
	HeadSHA string `json:"head_sha"`
	NewPath string `json:"new_path"`
	OldPath string `json:"old_path"`
	NewLine int    `json:"new_line"`
	OldLine int    `json:"old_line"`
	Range   *struct {
		Start fakeLine `json:"start"`
		End   fakeLine `json:"end"`
	} `json:"line_range"`
}

type fakeLine struct {
	Type    string `json:"type"`
	NewLine int    `json:"new_line"`
	OldLine int    `json:"old_line"`
}

var reviewed = forge.Change{
	Repo: "octo/tools/app", Number: 7, URL: "https://gitlab.com/octo/tools/app/-/merge_requests/7", HeadSHA: headSHA,
}

// start returns a client for the server.
func (s *server) start(t *testing.T) *Client {
	t.Helper()

	const drafts = app + "/merge_requests/7/draft_notes"

	answers := map[string]http.HandlerFunc{
		api + "/user":                   answer(`{"id": 1, "username": "me"}`),
		app + "/merge_requests/7/notes": s.serve("notes", s.answerNotes),
		drafts:                          s.serve("draft_notes", s.answerDrafts),
		drafts + "/bulk_publish":        s.serve("bulk_publish", s.publishSelection),
	}

	if s.version != "" {
		answers[api+"/metadata"] = answer(`{"version": "` + s.version + `"}`)
	}

	for id := range int64(100) {
		address := fmt.Sprintf("%s/%d", drafts, id)
		answers[address] = s.serve("draft", func(http.ResponseWriter, *http.Request) { s.take(id) })
		answers[address+"/publish"] = s.serve("publish", s.publishOne)
	}

	return newServer(t, answers)
}

func (s *server) serve(name string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.requests = append(s.requests, r.Method+" "+name)

		if s.limited != nil && s.limited(w, r) {
			return
		}

		if broken, ok := s.broken[r.Method+" "+name]; ok {
			broken(w, r)
			return
		}

		handler(w, r)
	}
}

// publishOne publishes the draft note that the path of the request names.
func (s *server) publishOne(_ http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(path.Base(path.Dir(r.URL.Path)), 10, 64)
	s.notes = append(s.notes, s.take(id).Note)
}

func (s *server) take(id int64) fakeDraft {
	i := slices.IndexFunc(s.drafts, func(d fakeDraft) bool { return d.ID == id })
	if i < 0 {
		return fakeDraft{}
	}

	taken := s.drafts[i]
	s.drafts = slices.Delete(s.drafts, i, i+1)

	return taken
}

func (s *server) answerNotes(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var sent struct {
			Body string `json:"body"`
		}

		_ = json.UnmarshalRead(r.Body, &sent)
		s.notes = append(s.notes, sent.Body)
		_, _ = fmt.Fprintf(w, `{"id": %d}`, 100+len(s.notes))

		return
	}

	var notes []any

	for i, text := range slices.Backward(s.notes) {
		notes = append(notes, map[string]any{"id": 101 + i, "body": text, "author": map[string]any{"id": 1}})
	}

	// The one that was there before.
	notes = append(notes, map[string]any{"id": 50, "body": "Summary", "author": map[string]any{"id": 1}})

	if perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page")); perPage < len(notes) {
		notes = notes[:perPage]
	}

	_ = json.MarshalWrite(w, notes)
}

func (s *server) answerDrafts(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_ = json.MarshalWrite(w, s.drafts)

		if s.later != nil {
			s.later()
			s.later = nil
		}

		return
	}

	var created fakeDraft

	_ = json.UnmarshalRead(r.Body, &created)
	s.nextID++
	created.ID = s.nextID

	// Only the first 100 lines are in the diff.
	if created.Position != nil && created.Position.NewLine <= 100 {
		created.LineCode = "code"
	}

	s.drafts = append(s.drafts, created)
	_ = json.MarshalWrite(w, created)
}

// publishSelection publishes the named draft notes and the note, as GitLab does from version 19.7. Older ones publish all
// draft notes.
func (s *server) publishSelection(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		IDs  []int64 `json:"ids"`
		Note string  `json:"note"`
	}

	_ = json.UnmarshalRead(r.Body, &sent)

	isNew := s.version == "19.7.1-ee"

	for _, d := range slices.Clone(s.drafts) {
		if !isNew || slices.Contains(sent.IDs, d.ID) {
			s.notes = append(s.notes, s.take(d.ID).Note)
		}
	}

	if isNew {
		s.notes = append(s.notes, sent.Note)
	}

	w.WriteHeader(http.StatusNoContent)
}

// exampleReview has one comment with a place and one without.
func exampleReview() forge.Review {
	line := forge.Line{New: 3}

	return forge.Review{
		HeadSHA: headSHA, MergeBaseSHA: startSHA, Summary: "Summary\n",
		Comments: []forge.ReviewComment{
			{Body: "Placed", Place: &forge.Place{Path: "a.go", OldPath: "a.go", First: line, Last: line}},
			{Body: "General"},
		},
	}
}

// TestPost posts the same review to several versions of GitLab, with and without a draft note of the user, which has to
// stay.
func TestPost(t *testing.T) {
	for _, version := range []string{"19.7.1-ee", "19.6.0", ""} {
		for _, own := range [][]fakeDraft{nil, {{ID: 90, Note: "Mine"}}} {
			t.Run(fmt.Sprintf("version %q with %d", version, len(own)), func(t *testing.T) {
				s := &server{version: version, drafts: own}

				address, err := s.start(t).Post(t.Context(), reviewed, exampleReview())
				if err != nil || address != reviewed.URL+"#note_103" {
					t.Errorf("got the address %s, %v", address, err)
				}

				if want := []string{"Placed", "General", "Summary"}; !slices.Equal(s.notes, want) {
					t.Errorf("got the notes %q, want %q", s.notes, want)
				}

				if len(s.drafts) != len(own) {
					t.Errorf("the draft notes are now %+v", s.drafts)
				}
			})
		}
	}
}

// TestPostAfterLimit posts a review again after a limit that came in the middle, also over the deletion of what was
// prepared. The user has a draft note that stays.
func TestPostAfterLimit(t *testing.T) {
	limit := refuse(http.StatusTooManyRequests, "Retry later\n")

	s := &server{version: "19.7.1-ee", drafts: []fakeDraft{{ID: 90, Note: "Mine"}}}
	s.broken = map[string]http.HandlerFunc{"POST bulk_publish": limit, "DELETE draft": limit}
	client := s.start(t)

	review := exampleReview()
	for i := range review.Comments {
		review.Comments[i].Marker = "Marker"
	}

	for range 2 {
		_, err := client.Post(t.Context(), reviewed, review)
		if !errors.As(err, new(*forge.RateLimitError)) || !errors.As(err, new(*forge.LeftoverError)) ||
			len(s.drafts) != 3 {
			t.Fatalf("got %v and the draft notes %+v", err, s.drafts)
		}
	}

	s.broken = nil

	_, err := client.Post(t.Context(), reviewed, review)
	if want := []string{
		"Marker\n\nPlaced",
		"Marker\n\nGeneral",
		"Summary",
	}; err != nil ||
		!slices.Equal(s.notes, want) {
		t.Errorf("got the notes %q, %v", s.notes, err)
	}

	if len(s.drafts) != 1 || s.drafts[0].Note != "Mine" {
		t.Errorf("the draft notes are now %+v", s.drafts)
	}
}

// TestPostLimitInTheMiddle lets a limit stop each of the requests in turn that follow after the first comment is up. The
// review has to be completed, although GitLab does not accept the place of a comment.
func TestPostLimitInTheMiddle(t *testing.T) {
	want := []string{"General", "Summary", "`a.go`, line 3:\n\nPlaced"}

	for stopped, isStopped := 1, true; isStopped; stopped++ {
		s := &server{version: "19.6.0", drafts: []fakeDraft{{ID: 90, Note: "Mine"}}}
		s.broken = map[string]http.HandlerFunc{"PUT publish": func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/1/publish") {
				refuse(http.StatusBadRequest, "{}")(w, r)
				return
			}

			s.publishOne(w, r)
		}}

		count := 0
		s.limited = func(w http.ResponseWriter, r *http.Request) bool {
			if len(s.notes) == 0 {
				return false
			}

			if count++; count == stopped {
				refuse(http.StatusTooManyRequests, "Retry later\n", "Retry-After", "0")(w, r)
				return true
			}

			return false
		}

		var log strings.Builder

		review := exampleReview()
		review.Log = func(format string, values ...any) { fmt.Fprintf(&log, format, values...) }

		_, err := s.start(t).Post(t.Context(), reviewed, review)
		isStopped = count >= stopped

		if got := log.String(); isStopped != strings.HasPrefix(got, "A part of the review is up at "+reviewed.URL) {
			t.Errorf("request %d: got the log %q", stopped, got)
		}

		slices.Sort(s.notes)

		if err != nil || !slices.Equal(s.notes, want) || len(s.drafts) != 1 || s.drafts[0].ID != 90 {
			t.Errorf("request %d: got the notes %q and the draft notes %+v, %v", stopped, s.notes, s.drafts, err)
		}
	}
}

// TestPostLimitAfterRefusal checks that a limit counts more than a draft note that GitLab refused before it, because the
// caller posts the review again only after a limit.
func TestPostLimitAfterRefusal(t *testing.T) {
	s := &server{version: "19.6.0", drafts: []fakeDraft{{ID: 90, Note: "Mine"}}}
	s.broken = map[string]http.HandlerFunc{"PUT publish": func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/1/publish") {
			refuse(http.StatusBadRequest, "{}")(w, r)
			return
		}

		refuse(http.StatusTooManyRequests, "Retry later\n", "Retry-After", "600")(w, r)
	}}

	_, err := s.start(t).Post(t.Context(), reviewed, exampleReview())
	if !errors.As(err, new(*forge.RateLimitError)) || len(s.notes) != 0 || len(s.drafts) != 1 || s.drafts[0].ID != 90 {
		t.Errorf("got the notes %q and the draft notes %+v, %v", s.notes, s.drafts, err)
	}
}

// TestPostLimitStays checks that nothing is deleted when a limit takes too long, or when the user does not want to wait, and
// that the error does not make the caller post the review again.
func TestPostLimitStays(t *testing.T) {
	for _, seconds := range []string{"7200", "600"} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		s := &server{version: "19.6.0", drafts: []fakeDraft{{ID: 90, Note: "Mine"}}}
		s.limited = func(w http.ResponseWriter, r *http.Request) bool {
			if len(s.notes) == 0 {
				return false
			}

			if seconds == "600" {
				cancel()
			}

			refuse(http.StatusTooManyRequests, "Retry later\n", "Retry-After", seconds)(w, r)

			return true
		}

		_, err := s.start(t).Post(ctx, reviewed, exampleReview())
		if err == nil || errors.Is(err, context.Canceled) || errors.As(err, new(*forge.RateLimitError)) ||
			!errors.As(err, new(*forge.LeftoverError)) ||
			!strings.Contains(err.Error(), "the rest of the review is up at "+reviewed.URL) {
			t.Errorf("%s seconds: got the error %v", seconds, err)
		}

		if !slices.Equal(s.notes, []string{"Placed"}) || len(s.drafts) != 2 {
			t.Errorf("%s seconds: got the notes %q and the draft notes %+v", seconds, s.notes, s.drafts)
		}
	}
}

// TestPostWithoutComments checks that a review without findings is one note.
func TestPostWithoutComments(t *testing.T) {
	s := &server{}

	address, err := s.start(t).Post(t.Context(), reviewed, forge.Review{Summary: "/merge"})
	if err != nil || address != reviewed.URL+"#note_101" ||
		!slices.Equal(s.notes, []string{"/" + invisible + "merge"}) {
		t.Errorf("got the address %s, the notes %q, %v", address, s.notes, err)
	}
}

// TestPostPlaces checks what is sent as the place of a comment, and that one that GitLab does not know becomes a comment
// without a place that names it.
func TestPostPlaces(t *testing.T) {
	added, context, removed := forge.Line{New: 3}, forge.Line{Old: 4, New: 5}, forge.Line{Old: 6}

	s := &server{version: "19.7.1-ee", broken: map[string]http.HandlerFunc{
		// Keeps the draft notes, to look at them.
		"POST bulk_publish": refuse(http.StatusBadRequest, "{}"),
		"DELETE draft":      func(http.ResponseWriter, *http.Request) {},
	}}
	place := func(first, last forge.Line) *forge.Place {
		return &forge.Place{Path: "new.go", OldPath: "old.go", First: first, Last: last}
	}

	_, err := s.start(t).Post(t.Context(), reviewed, forge.Review{HeadSHA: headSHA, Comments: []forge.ReviewComment{
		{Body: "0", Place: place(added, added)},
		{Body: "1", Place: place(added, context)},
		{Body: "2", Place: place(context, removed)},
		{Body: "3", Place: place(forge.Line{New: 199}, forge.Line{New: 200})},
	}})
	if err == nil {
		t.Fatal("got no error")
	}

	describe := func(d fakeDraft) string {
		p := d.Position
		if p == nil {
			return d.Note
		}

		text := fmt.Sprintf("%s %.1s %s %s %d %d", d.Note, p.HeadSHA, p.OldPath, p.NewPath, p.OldLine, p.NewLine)
		if p.Range != nil {
			text += fmt.Sprintf(" %v-%v", p.Range.Start, p.Range.End)
		}

		return text
	}

	var got []string
	for _, d := range s.drafts {
		got = append(got, describe(d))
	}

	want := []string{
		"0 1 old.go new.go 0 3",
		"1 1 old.go new.go 4 5 {new 3 0}-{ 5 4}",
		"2 1 old.go new.go 6 0 { 5 4}-{old 0 6}",
		"3 1 old.go new.go 0 200 {new 199 0}-{new 200 0}",
		"`new.go`, lines 199 to 200:\n\n3",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// TestPostRefusedPlace checks the two other ways in which GitLab refuses a place: with an error, and by keeping the draft
// note when it publishes the others.
func TestPostRefusedPlace(t *testing.T) {
	want := []string{"General", "Summary", "`a.go`, line 3:\n\nPlaced"}

	s := &server{version: "19.7.1-ee"}
	s.broken = map[string]http.HandlerFunc{
		"POST bulk_publish": func(w http.ResponseWriter, r *http.Request) {
			kept := s.take(1)
			s.publishSelection(w, r)
			s.drafts = append(s.drafts, kept)
		},
		// Only the first one, which is about the same draft note.
		"PUT publish": func(http.ResponseWriter, *http.Request) { delete(s.broken, "PUT publish") },
	}

	if _, err := s.start(t).Post(t.Context(), reviewed, exampleReview()); err != nil || !slices.Equal(s.notes, want) {
		t.Errorf("a kept draft note: got the notes %q, %v", s.notes, err)
	}

	s = &server{version: "19.7.1-ee"}
	s.broken = map[string]http.HandlerFunc{"POST draft_notes": func(w http.ResponseWriter, r *http.Request) {
		delete(s.broken, "POST draft_notes")
		refuse(http.StatusInternalServerError, `{"message": "500 Internal Server Error"}`)(w, r)
	}}
	want = []string{want[2], "General", "Summary"}

	if _, err := s.start(t).Post(t.Context(), reviewed, exampleReview()); err != nil || !slices.Equal(s.notes, want) {
		t.Errorf("an error: got the notes %q, %v", s.notes, err)
	}
}

// TestPostFailures breaks one request after another, on a GitLab that publishes everything at once and on one that takes
// one request for each comment. Nothing may go up twice, no draft note of the review may be left, and that of the user has
// to stay.
func TestPostFailures(t *testing.T) {
	const newest, older = "19.7.1-ee", "19.6.0"

	badGateway := refuse(http.StatusBadGateway, "{}")
	always := func(handler http.HandlerFunc) func(*server, http.HandlerFunc) http.HandlerFunc {
		return func(*server, http.HandlerFunc) http.HandlerFunc { return handler }
	}
	// lost does what the request asks for, but its answer gets lost.
	lost := func(_ *server, handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			handler(discardedAnswer{}, r)
			badGateway(w, r)
		}
	}
	// secondRefused refuses the second request with this answer.
	secondRefused := func(answer http.HandlerFunc) func(*server, http.HandlerFunc) http.HandlerFunc {
		return func(_ *server, handler http.HandlerFunc) http.HandlerFunc {
			count := 0

			return func(w http.ResponseWriter, r *http.Request) {
				if count++; count == 2 {
					answer(w, r)
					return
				}

				handler(w, r)
			}
		}
	}
	complete := []string{"Placed", "General", "Summary"}

	tests := map[string]struct {
		version, request string
		handler          func(s *server, original http.HandlerFunc) http.HandlerFunc
		wantErr          string // empty when the review is complete
		want             []string
	}{
		"no draft notes": {
			newest, "GET draft_notes", always(refuse(http.StatusNotFound, "{}")), "it takes GitLab 17.0 or later", nil,
		},
		"missing scope": {
			newest, "POST draft_notes", always(refuse(http.StatusForbidden, `{"error": "insufficient_scope"}`)),
			`create one with the scope "api"`, nil,
		},
		"lost answer to a draft note": {
			newest, "POST draft_notes", lost, "preparing a comment on octo/tools/app!7", nil,
		},
		"failed draft note": {
			newest,
			"POST draft_notes",
			always(badGateway),
			"draft notes of the review may be left",
			nil,
		},
		"refused publishing": {
			newest, "POST bulk_publish", always(refuse(http.StatusForbidden, "{}")),
			"publishing the review of octo/tools/app!7", nil,
		},
		"failed publishing":         {newest, "POST bulk_publish", always(badGateway), "can be up nevertheless", nil},
		"lost answer to publishing": {newest, "POST bulk_publish", lost, "", complete},
		"failure in the middle of publishing": {
			newest, "POST bulk_publish", func(s *server, _ http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					// Both are up, but one draft note is still there.
					s.notes = append(s.notes, s.take(1).Note, "General")
					badGateway(w, r)
				}
			}, "", complete,
		},
		"slow publishing": {
			newest, "POST bulk_publish", func(s *server, handler http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					again := r.Clone(context.Background())
					again.Body = io.NopCloser(bytes.NewReader(body))

					s.later = func() { handler(discardedAnswer{}, again) }

					badGateway(w, r)
				}
			}, "", complete,
		},
		"lost answer to one of several": {older, "PUT publish", lost, "", complete},
		"one of several refused": {
			older, "PUT publish", secondRefused(refuse(http.StatusBadRequest, "{}")), "", complete,
		},
		"one of several failed":      {older, "PUT publish", secondRefused(badGateway), "", complete},
		"lost answer to the summary": {older, "POST notes", lost, "", complete},
		"refused summary": {
			older,
			"POST notes",
			always(refuse(http.StatusForbidden, "{}")),
			"the rest of the review is up at",
			complete[:2],
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := &server{version: test.version, drafts: []fakeDraft{{ID: 90, Note: "General"}}}
			s.broken = map[string]http.HandlerFunc{test.request: test.handler(s, map[string]http.HandlerFunc{
				"POST draft_notes": s.answerDrafts, "POST bulk_publish": s.publishSelection,
				"PUT publish": s.publishOne, "POST notes": s.answerNotes,
			}[test.request])}

			address, err := s.start(t).Post(t.Context(), reviewed, exampleReview())
			if test.wantErr == "" && (err != nil || address != reviewed.URL+"#note_103") {
				t.Errorf("got the address %s, %v", address, err)
			}

			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Errorf("got the error %v, want one with %q", err, test.wantErr)
			}

			if !slices.Contains(s.requests, test.request) {
				t.Errorf("there was no request %s", test.request)
			}

			if !slices.Equal(s.notes, test.want) || len(s.drafts) != 1 || s.drafts[0].ID != 90 {
				t.Errorf("the notes are %q and the draft notes %+v", s.notes, s.drafts)
			}
		})
	}
}

// TestPostSameText checks that a comment still goes up when GitLab keeps its draft note and has published another one with
// the same text.
func TestPostSameText(t *testing.T) {
	s := &server{version: "19.7.1-ee"}
	s.broken = map[string]http.HandlerFunc{"POST bulk_publish": func(w http.ResponseWriter, r *http.Request) {
		kept := s.take(2)
		s.publishSelection(w, r)
		s.drafts = append(s.drafts, kept)
	}}

	review := forge.Review{Summary: "Summary", Comments: []forge.ReviewComment{{Body: "Same"}, {Body: "Same"}}}

	address, err := s.start(t).Post(t.Context(), reviewed, review)
	if want := []string{"Same", "Summary", "Same"}; err != nil || address != reviewed.URL+"#note_102" ||
		!slices.Equal(s.notes, want) || len(s.drafts) > 0 {
		t.Errorf("got the address %s, the notes %q, the draft notes %+v, %v", address, s.notes, s.drafts, err)
	}
}

// discardedAnswer takes the place of an answer that gets lost.
type discardedAnswer struct{}

func (discardedAnswer) Header() http.Header            { return http.Header{} }
func (discardedAnswer) Write(data []byte) (int, error) { return len(data), nil }
func (discardedAnswer) WriteHeader(int)                {}

// TestPostCancelled checks that a review leaves nothing behind when the user stops the program while it is prepared, and
// is completed when that happens during publishing.
func TestPostCancelled(t *testing.T) {
	for _, during := range []string{"POST draft_notes", "POST bulk_publish"} {
		ctx, cancel := context.WithCancel(t.Context())
		s := &server{version: "19.7.1-ee"}
		handlers := map[string]http.HandlerFunc{
			"POST draft_notes": s.answerDrafts, "POST bulk_publish": s.publishSelection,
		}
		s.broken = map[string]http.HandlerFunc{during: func(w http.ResponseWriter, r *http.Request) {
			handlers[during](w, r)
			cancel()
		}}

		_, err := s.start(t).Post(ctx, reviewed, exampleReview())

		wantNotes := 3
		if during == "POST draft_notes" {
			wantNotes = 0

			if !errors.Is(err, context.Canceled) {
				t.Errorf("got the error %v", err)
			}
		} else if err != nil {
			t.Error(err)
		}

		if len(s.notes) != wantNotes || len(s.drafts) > 0 {
			t.Errorf("%s: the notes are %q and the draft notes %+v", during, s.notes, s.drafts)
		}
	}
}

// TestNoteText checks how a suggestion is written: for GitLab to apply where it can, and as plain code elsewhere.
func TestNoteText(t *testing.T) {
	lines := func(first, last int) *forge.Place {
		return &forge.Place{First: forge.Line{New: first}, Last: forge.Line{New: last}}
	}

	tests := map[string]struct {
		place      *forge.Place
		suggestion *string
		want       string
	}{
		"none":       {lines(3, 3), nil, "@^ada"},
		"one line":   {lines(3, 3), new("x"), "@^ada\n\n```suggestion:-0+0\nx\n```"},
		"several":    {lines(3, 5), new("@x\n"), "@^ada\n\n```suggestion:-2+0\n@x\n```"},
		"fence":      {lines(3, 3), new("```\n"), "@^ada\n\n````suggestion:-0+0\n```\n````"},
		"deletion":   {lines(3, 3), new(""), "@^ada\n\n```suggestion:-0+0\n```"},
		"blank line": {lines(3, 3), new("\n"), "@^ada\n\nSuggestion:\n\n```\n\n```"},
		"no fence": {
			lines(3, 3), new(strings.Repeat("`", 200) + "\x00" + strings.Repeat("`", 55)),
			"@^ada\n\nSuggestion:\n\n```\n" + strings.Repeat("`^`^", 127) + "`\n```",
		},
		"too many": {lines(3, 200), new("x"), "@^ada\n\nSuggestion:\n\n```\nx\n```"},
		"removed line": {
			&forge.Place{First: forge.Line{Old: 3}, Last: forge.Line{Old: 3}}, new("x"),
			"@^ada\n\nSuggestion:\n\n```\nx\n```",
		},
		"no place":               {nil, new("x"), "@^ada\n\nSuggestion:\n\n```\nx\n```"},
		"deletion without place": {nil, new(""), "@^ada\n\nSuggestion: delete these lines."},
	}

	client := gitlabCom(t)

	for name, test := range tests {
		got := client.noteText(
			forge.ReviewComment{Place: test.place, Body: "@ada\n", Suggestion: test.suggestion})
		if want := strings.ReplaceAll(test.want, "^", invisible); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}

	got := client.noteText(forge.ReviewComment{
		Marker: "<!-- mine -->", Footer: "<sub>Found by me</sub>", Body: "<!-- mine -->\n```\na", Suggestion: new("x"),
	})
	if want := "<!-- mine -->\n\n<" + invisible + "!-- mine -->\n```\na\n```\n\nSuggestion:\n\n```\nx\n```\n\n" +
		"<sub>Found by me</sub>"; got != want {
		t.Errorf("with a marker and a footer: got %q, want %q", got, want)
	}
}

// TestNoteTextUnsure checks that code which is not a suggestion keeps its label when it comes first.
func TestNoteTextUnsure(t *testing.T) {
	got := gitlabCom(t).noteText(forge.ReviewComment{Body: ">>>\n@ada", Suggestion: new("@x")})
	if want := "Suggestion:\n\n```\n@x\n```\n\n>>>\n@" + invisible + "ada"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
