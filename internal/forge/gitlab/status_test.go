package gitlab

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

const (
	statusPath     = app + "/statuses/" + headSHA
	statusListPath = app + "/repository/commits/" + headSHA + "/statuses"
)

var claimed = forge.Change{Repo: "octo/tools/app", Number: 7, HeadSHA: headSHA}

// job is a commit status as GitLab keeps it.
type job struct {
	ID          int64     `json:"id"`
	Pipeline    int64     `json:"pipeline_id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`

	isOther bool // another account wrote it
}

// pipelines is the part of GitLab that keeps commit statuses, with the rules that a real one showed: a pipeline has one
// pending status of a name and an account, which a write changes, and refuses a second one.
type pipelines struct {
	newest int64
	jobs   []job
	fork   bool // no branch has the commit
	// before runs once in front of the next write, to do what others do meanwhile.
	before func()
	busy   int      // so many writes are refused because of another one for the same commit
	refs   []string // that were written
}

func (p *pipelines) add(pipeline int64, status string) int64 {
	id := int64(len(p.jobs) + 1)
	p.jobs = append(p.jobs, job{
		ID: id, Pipeline: pipeline, Name: "lgta", Status: status,
		CreatedAt: time.Date(2026, 12, 1, 10, int(id), 0, 0, time.UTC),
	})

	return id
}

func (p *pipelines) list(w http.ResponseWriter, r *http.Request) {
	if q := r.URL.Query(); q.Get("all") != "true" || q.Get("name") != "lgta" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	_ = json.MarshalWrite(w, append([]job{}, p.jobs...))
}

func (p *pipelines) write(w http.ResponseWriter, r *http.Request) {
	if before := p.before; before != nil {
		p.before = nil
		before()
	}

	if p.busy > 0 {
		p.busy--

		refuse(http.StatusConflict, `{"message": "In progress"}`)(w, r)

		return
	}

	var sent struct {
		State, Name, Description, Ref string
		Pipeline                      int64 `json:"pipeline_id"`
	}

	err := json.UnmarshalRead(r.Body, &sent, json.MatchCaseInsensitiveNames(true))
	if err != nil || sent.Name != "lgta" || len([]rune(sent.Description)) > 255 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if p.fork && sent.Ref == "" && sent.Pipeline == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	p.refs = append(p.refs, sent.Ref)
	pipeline := cmp.Or(sent.Pipeline, p.newest)

	i := slices.IndexFunc(
		p.jobs,
		func(j job) bool { return j.Pipeline == pipeline && j.Status == "pending" && !j.isOther },
	)
	if i >= 0 && sent.State == "pending" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"message": "Cannot transition status via :enqueue from :pending (Reason(s): ...)"}`)

		return
	}

	if i < 0 {
		i = int(p.add(pipeline, sent.State)) - 1
	}

	p.jobs[i].Status, p.jobs[i].Description = sent.State, sent.Description
	w.WriteHeader(http.StatusCreated)
	_ = json.MarshalWrite(w, p.jobs[i])
}

func (p *pipelines) start(t *testing.T) *Client {
	t.Helper()

	return newServer(t, map[string]http.HandlerFunc{statusPath: p.write, statusListPath: p.list})
}

// states lists the statuses as "pipeline:status".
func (p *pipelines) states() string {
	var states []string
	for _, job := range p.jobs {
		states = append(states, fmt.Sprintf("%d:%s", job.Pipeline, job.Status))
	}

	return strings.Join(states, " ")
}

// TestSetStatus checks what is on the commit after a status was written, by what was there before.
func TestSetStatus(t *testing.T) {
	const pending, success, failure = forge.StatusPending, forge.StatusSuccess, forge.StatusFailure

	tests := map[string]struct {
		newest int64
		before string // the pipelines with a pending status
		state  forge.StatusState
		want   string
	}{
		"first":                    {1, "", pending, "1:pending"},
		"pending twice":            {1, "1", pending, "1:pending"},
		"finished":                 {1, "1", success, "1:success"},
		"failed":                   {1, "1", failure, "1:failed"},
		"stopped":                  {2, "1", forge.StatusStopped, "1:canceled 2:canceled"},
		"finished without a start": {1, "", success, "1:success"},
		"a pipeline came later":    {2, "1", success, "1:success 2:success"},
		"two are pending":          {2, "12", failure, "1:failed 2:failed"},
	}

	for name, test := range tests {
		server := &pipelines{newest: test.newest, busy: 2}
		for _, pipeline := range test.before {
			server.add(int64(pipeline-'0'), "pending")
		}

		client := server.start(t)
		status := forge.Status{
			State:       test.state,
			Description: strings.Repeat("ż", 300),
			TargetURL:   strings.Repeat("x", 300),
		}

		if err := client.SetStatus(t.Context(), claimed, headSHA, status); err != nil || server.states() != test.want {
			t.Errorf("%s: got %s, %v; want %s", name, server.states(), err, test.want)
		}

		if got, err := client.Status(t.Context(), claimed, headSHA); err != nil || got.State != test.state {
			t.Errorf("%s: got the status %+v, %v", name, got, err)
		}
	}
}

// TestSetStatusOfFork checks that a commit that is in no branch of the project gets its status through the merge request.
func TestSetStatusOfFork(t *testing.T) {
	server := &pipelines{newest: 1, fork: true}

	err := server.start(t).SetStatus(t.Context(), claimed, headSHA, forge.Status{State: forge.StatusSuccess})
	if err != nil || !slices.Equal(server.refs, []string{"refs/merge-requests/7/head"}) {
		t.Errorf("got the refs %v, %v", server.refs, err)
	}
}

// TestStatus checks that a withdrawn status does not count.
func TestStatus(t *testing.T) {
	server := &pipelines{newest: 1}
	client := server.start(t)

	if got, err := client.Status(t.Context(), claimed, headSHA); err != nil || got != (forge.Status{}) {
		t.Errorf("without a status: got %+v, %v", got, err)
	}

	server.add(1, "success")
	server.add(1, "canceled")
	server.add(1, "canceled")
	server.jobs[2].Description = forge.ClaimDescription

	got, err := client.Status(t.Context(), claimed, headSHA)
	want := forge.Status{State: forge.StatusSuccess, ID: 1, At: time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)}

	if err != nil || got != want {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
}

// TestClaim checks who gets the review, and that the losers leave no pending status behind.
func TestClaim(t *testing.T) {
	tests := map[string]struct {
		before   []string // the statuses in pipeline 1
		leftover int64
		// meanwhile happens right before the client writes for the first time.
		meanwhile func(*pipelines)
		won       bool
		holder    int64
		want      string
	}{
		"alone":            {nil, 0, nil, true, 1, "1:pending"},
		"second":           {[]string{"pending"}, 0, nil, false, 1, "1:pending"},
		"after a review":   {[]string{"success"}, 0, nil, true, 2, "1:success 1:pending"},
		"at the same time": {nil, 0, func(p *pipelines) { p.add(1, "pending") }, false, 1, "1:pending"},
		"second, and a pipeline came between": {
			nil, 0, func(p *pipelines) { p.add(1, "pending"); p.newest = 2 }, false, 1, "1:pending 2:canceled",
		},
		"after a crash": {[]string{"pending"}, 1, nil, true, 2, "1:canceled 1:pending"},
		"somebody else took over already": {
			[]string{"canceled", "pending"}, 1, nil, false, 2, "1:canceled 1:pending",
		},
	}

	for name, test := range tests {
		server := &pipelines{newest: 1}
		for _, status := range test.before {
			server.add(1, status)
		}

		if test.meanwhile != nil {
			server.before = func() { test.meanwhile(server) }
		}

		holder, won, err := server.start(t).
			Claim(t.Context(), claimed, forge.Status{Description: "Reviewing"}, test.leftover)
		if err != nil || won != test.won || holder.ID != test.holder || server.states() != test.want {
			t.Errorf("%s: got %+v, %t, %v with %s", name, holder, won, err, server.states())
		}
	}
}

// TestClaimAfterOther takes over from a crashed review of another account, whose status stays pending for good, and stops.
// The next review must not take that status for a running review.
func TestClaimAfterOther(t *testing.T) {
	server := &pipelines{newest: 1}
	leftover := server.add(1, "pending")
	server.jobs[0].isOther = true

	client := server.start(t)
	claim := forge.Status{Description: forge.ClaimDescription}

	if holder, won, err := client.Claim(t.Context(), claimed, claim, leftover); err != nil || !won {
		t.Fatalf("got %+v, %t, %v with %s", holder, won, err, server.states())
	}

	stopped := forge.Status{State: forge.StatusStopped, Description: "No review: it was stopped"}
	if err := client.SetStatus(t.Context(), claimed, headSHA, stopped); err != nil {
		t.Fatal(err)
	}

	holder, won, err := client.Claim(t.Context(), claimed, claim, 0)
	if want := "1:pending 1:canceled 1:canceled 1:pending"; err != nil || !won || server.states() != want {
		t.Errorf("after a stopped review: got %+v, %t, %v with %s", holder, won, err, server.states())
	}
}

// TestClaimRefused checks what a claim says when GitLab does not take its status.
func TestClaimRefused(t *testing.T) {
	tests := map[string]struct {
		before    string // the status in pipeline 1
		meanwhile func(*pipelines)
		holder    int64 // 0 when there is no answer
	}{
		"busy after an old review": {"success", func(*pipelines) {}, 0},
		"another one was as quick": {"success", func(p *pipelines) { p.add(1, "pending") }, 2},
		"another one finished":     {"pending", func(p *pipelines) { p.jobs[0].Status = "success" }, 1},
	}

	for name, test := range tests {
		server := &pipelines{newest: 1, busy: 100}
		server.add(1, test.before)
		server.before = func() { test.meanwhile(server) }

		holder, won, err := server.start(t).Claim(t.Context(), claimed, forge.Status{}, 0)
		if won || holder.ID != test.holder || (err == nil) != (test.holder != 0) {
			t.Errorf("%s: got %+v, %t, %v", name, holder, won, err)
		}
	}
}

// TestClaimCannotWithdraw checks that the caller learns of the pending status that a lost claim leaves behind.
func TestClaimCannotWithdraw(t *testing.T) {
	server := &pipelines{newest: 1}
	server.before = func() {
		server.add(1, "pending")
		server.newest = 2
	}

	writes := 0
	client := newServer(t, map[string]http.HandlerFunc{
		statusListPath: server.list,
		statusPath: func(w http.ResponseWriter, r *http.Request) {
			if writes++; writes > 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}

			server.write(w, r)
		},
	})

	own, won, err := client.Claim(t.Context(), claimed, forge.Status{}, 0)
	if err == nil || won || own.ID != 2 || own.State != forge.StatusPending {
		t.Errorf("got %+v, %t, %v with %s", own, won, err, server.states())
	}
}

// TestClaimOverridden checks the cases in which another one changes the status that this client has just written.
func TestClaimOverridden(t *testing.T) {
	tests := map[string]struct {
		change func(server *pipelines, own *job)
		holder int64
		want   string
	}{
		"another one takes over too": {
			func(server *pipelines, own *job) { own.Status = "canceled"; server.add(1, "pending") },
			3, "1:canceled 1:canceled 1:pending",
		},
		"the old review finishes after all": {
			func(_ *pipelines, own *job) { own.Status = "success" }, 2, "1:canceled 1:success",
		},
		"it finishes, and another one starts": {
			func(server *pipelines, own *job) { own.Status = "success"; server.add(1, "pending") },
			3, "1:canceled 1:success 1:pending",
		},
		"nobody is left": {func(_ *pipelines, own *job) { own.Status = "canceled" }, 0, "1:canceled 1:canceled"},
	}

	for name, test := range tests {
		server := &pipelines{newest: 1}
		leftover := server.add(1, "pending")

		reads := 0
		client := newServer(t, map[string]http.HandlerFunc{
			statusPath: server.write,
			statusListPath: func(w http.ResponseWriter, r *http.Request) {
				if reads++; reads == 2 {
					test.change(server, &server.jobs[len(server.jobs)-1])
				}

				server.list(w, r)
			},
		})

		holder, won, err := client.Claim(t.Context(), claimed, forge.Status{}, leftover)
		if (err != nil) != (test.holder == 0) || won || (err == nil && holder.ID != test.holder) ||
			server.states() != test.want {
			t.Errorf("%s: got %+v, %t, %v with %s", name, holder, won, err, server.states())
		}
	}
}

// TestClaimLostAnswer checks that the caller learns of a status that GitLab wrote although the request failed.
func TestClaimLostAnswer(t *testing.T) {
	server := &pipelines{newest: 1}
	server.add(1, "success")

	client := newServer(t, map[string]http.HandlerFunc{
		statusListPath: server.list,
		statusPath: func(w http.ResponseWriter, r *http.Request) {
			server.write(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusGatewayTimeout)
		},
	})

	own, won, err := client.Claim(t.Context(), claimed, forge.Status{}, 0)
	if err == nil || won || own.ID != 2 || own.State != forge.StatusPending {
		t.Errorf("got %+v, %t, %v with %s", own, won, err, server.states())
	}
}

// TestClaimCancelled checks that a claim that is cancelled while it is written goes on, so that the caller knows of it.
func TestClaimCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := &pipelines{newest: 1, before: cancel}
	client := server.start(t)

	if own, won, err := client.Claim(ctx, claimed, forge.Status{}, 0); err != nil || !won || own.ID != 1 {
		t.Errorf("got %+v, %t, %v", own, won, err)
	}

	if _, _, err := client.Claim(ctx, claimed, forge.Status{}, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("after the cancellation: got the error %v", err)
	}
}

// TestStatusErrors checks that a missing permission can be told from other problems.
func TestStatusErrors(t *testing.T) {
	tests := map[string]struct {
		answer     http.HandlerFunc
		permission bool
		want       string
	}{
		"fine-grained token": {
			refuse(
				http.StatusForbidden,
				`{"error": "insufficient_granular_scope", "error_description": "Access denied: This `+
					`operation requires a fine-grained personal access token with the following project permissions: [X: Create]."}`,
			),
			true,
			"give it the project permissions: [X: Create]",
		},
		"role": {
			refuse(http.StatusForbidden, `{"message": "403 Forbidden"}`),
			true,
			"check the role of its account",
		},
		"outage":         {refuse(http.StatusBadGateway, "Oops"), false, "the commit status of " + headSHA},
		"always blocked": {refuse(http.StatusConflict, `{"message": "In progress"}`), false, "In progress"},
	}

	for name, test := range tests {
		client := newServer(t, map[string]http.HandlerFunc{
			statusPath: test.answer, statusListPath: answer("[]"), app + "/repository/commits/x/statuses": test.answer,
		})

		_, readErr := client.Status(t.Context(), claimed, "x")
		_, won, claimErr := client.Claim(t.Context(), claimed, forge.Status{}, 0)
		writeErr := client.SetStatus(t.Context(), claimed, headSHA, forge.Status{State: forge.StatusSuccess})

		if won {
			t.Errorf("%s: got the review", name)
		}

		for _, err := range []error{writeErr, claimErr, readErr} {
			if _, ok := errors.AsType[*forge.PermissionError](err); err == nil || ok != test.permission {
				t.Errorf("%s: got the error %v", name, err)
			}
		}

		if !strings.Contains(writeErr.Error(), test.want) {
			t.Errorf("%s: got the error %v, want one with %q", name, writeErr, test.want)
		}
	}
}
