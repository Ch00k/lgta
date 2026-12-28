// Package forgetest checks an implementation of forge.Forge with a real change in a sandbox.
package forgetest

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

// CheckLogin checks that the token belongs to the account that opened the change.
func CheckLogin(t *testing.T, client forge.Forge, change forge.Change) {
	t.Helper()

	if login, err := client.Login(t.Context()); err != nil || login != change.Author {
		t.Errorf("got the login %q, %v", login, err)
	}
}

// CheckStatuses takes the commit status of a new change through the life of several reviews. Its clients claim the
// change at the same moment.
func CheckStatuses(t *testing.T, clients []forge.Forge, change forge.Change) {
	t.Helper()

	client := clients[0]

	if got, err := client.Status(t.Context(), change, change.HeadSHA); err != nil || got != (forge.Status{}) {
		t.Errorf("without a status: got %+v, %v", got, err)
	}

	first := race(t, clients, change, 0)

	holder, won, err := client.Claim(t.Context(), change, forge.Status{Description: "Late"}, 0)
	if err != nil || won || holder.ID != first.ID {
		t.Errorf("a late claim: got %+v, %t, %v; want %+v", holder, won, err, first)
	}

	newest, err := client.Status(t.Context(), change, change.HeadSHA)
	if err != nil || newest.State != forge.StatusPending {
		t.Fatalf("got the status %+v, %v", newest, err)
	}

	// They take over, as after a crash.
	if second := race(t, clients, change, newest.ID); second.ID <= newest.ID {
		t.Errorf("the status %+v took over from %+v", second, newest)
	}

	for _, want := range []forge.Status{
		{State: forge.StatusPending, Description: "Reviewing"},
		{State: forge.StatusPending, Description: "Reviewing"},
		{State: forge.StatusSuccess, Description: "3 findings", TargetURL: change.URL},
		{State: forge.StatusSuccess, Description: "No findings"},
		{State: forge.StatusPending, Description: "Reviewing"},
		{State: forge.StatusFailure, Description: "The review failed"},
		{State: forge.StatusFailure, Description: "The review failed again"},
		{State: forge.StatusSuccess, Description: "Nothing new to review"},
	} {
		if err := client.SetStatus(t.Context(), change, change.HeadSHA, want); err != nil {
			t.Fatalf("setting %+v: %v", want, err)
		}

		checkStatus(t, client, change, want)
	}
}

// checkStatus waits a moment for a status that was just set, because GitHub can still answer with the one before.
func checkStatus(t *testing.T, client forge.Forge, change forge.Change, want forge.Status) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for {
		got, err := client.Status(t.Context(), change, change.HeadSHA)

		// A forge can leave a pending status as it is, such as that of the claim.
		isSame := want.State == forge.StatusPending ||
			got.Description == want.Description && got.TargetURL == want.TargetURL
		if err == nil && got.State == want.State && !got.At.IsZero() && isSame {
			return
		}

		if err != nil || time.Now().After(deadline) {
			t.Errorf("got %+v, %v; want %+v", got, err, want)
			return
		}

		time.Sleep(time.Second)
	}
}

// race has all clients claim a change at the same moment, and returns the status of the only winner.
func race(t *testing.T, clients []forge.Forge, change forge.Change, leftover int64) forge.Status {
	t.Helper()

	var (
		group   sync.WaitGroup
		start   = make(chan struct{})
		holders = make([]forge.Status, len(clients))
		won     = make([]bool, len(clients))
		errs    = make([]error, len(clients))
	)

	for i, client := range clients {
		group.Go(func() {
			<-start

			holders[i], won[i], errs[i] = client.Claim(t.Context(), change, forge.Status{Description: "Mine"}, leftover)
		})
	}

	close(start)
	group.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("claiming: %v", err)
		}
	}

	winner := slices.Index(won, true)
	if winner < 0 || slices.Contains(won[winner+1:], true) {
		t.Fatalf("got the winners %v of %+v", won, holders)
	}

	for i, holder := range holders {
		if holder.ID != holders[winner].ID || holder.State != forge.StatusPending {
			t.Errorf("client %d thinks that %+v has the review, and the winner %+v", i, holder, holders[winner])
		}
	}

	return holders[winner]
}

// CheckResolve posts a comment at each of the places, on a change without threads, and one more at the first place. It
// resolves the thread of each of the former twice.
func CheckResolve(t *testing.T, client forge.Forge, change forge.Change, mergeBase string, places ...*forge.Place) {
	t.Helper()

	review := forge.Review{
		HeadSHA: change.HeadSHA, MergeBaseSHA: mergeBase, Marker: "<!-- marker -->", Summary: "Summary",
		Comments: []forge.ReviewComment{{Place: places[0], Body: "Open"}},
	}
	for _, place := range places {
		review.Comments = append(review.Comments, forge.ReviewComment{Place: place, Body: "Fixed"})
	}

	_, err := client.Post(t.Context(), change, review)
	if err != nil {
		t.Fatal(err)
	}

	before, err := client.Threads(t.Context(), change)
	if err != nil || len(before) != len(places)+2 {
		t.Fatalf("got the threads %+v, %v", before, err)
	}

	isFixed := func(thread forge.Thread) bool { return thread.Comments[0].Body == "Fixed" }

	for _, thread := range slices.Concat(before, before) {
		if !isFixed(thread) {
			continue
		}

		if err := client.Resolve(t.Context(), change, thread.ID); err != nil {
			t.Fatal(err)
		}
	}

	after, err := client.Threads(t.Context(), change)
	if err != nil || len(after) != len(before) {
		t.Fatalf("got the threads %+v, %v", after, err)
	}

	for i, thread := range after {
		if before[i].Resolved || thread.Resolved != isFixed(thread) {
			t.Errorf("got the thread %+v, before %+v", thread, before[i])
		}
	}
}

// CheckPermissions wants the token to be able to do everything in repo.
func CheckPermissions(t *testing.T, client forge.Forge, repo string) {
	t.Helper()

	permissions, err := client.Permissions(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}

	var actions []forge.Action

	for _, permission := range permissions {
		actions = append(actions, permission.Action)

		if len(permission.Refusals) > 0 {
			t.Errorf("got %+v", permission)
		}
	}

	want := []forge.Action{
		forge.ActionReadChanges, forge.ActionReadCode, forge.ActionPostReviews, forge.ActionSetStatuses,
		forge.ActionResolveThreads,
	}
	if !slices.Equal(actions, want) {
		t.Errorf("got the actions %v, want %v", actions, want)
	}
}
