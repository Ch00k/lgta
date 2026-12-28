package forge

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// StatusName is what the forges show in front of lgta's commit status. By this name it finds its own again.
const StatusName = "lgta"

// ClaimDescription is that of the pending status with which a review starts.
const ClaimDescription = "Review in progress"

// StatusState says how a review is going.
type StatusState string

// The states of a commit status.
const (
	StatusPending StatusState = "pending"
	StatusSuccess StatusState = "success"
	StatusFailure StatusState = "failure"
	// StatusStopped is that of a review which ended without a result and without a failure, such as after Ctrl-C. Anybody
	// can start another one. GitHub shows it as an error and GitLab as canceled.
	StatusStopped StatusState = "stopped"
)

// Status is a commit status of lgta.
type Status struct {
	State       StatusState
	Description string // one short line; what the forge has no space for is cut
	TargetURL   string // where its link leads; can be empty

	// The forge sets these.

	ID int64     // a higher one was created later
	At time.Time // when it was created, or when the review finished if the forge says so
}

// ClaimHolder returns the status that decides who reviews a commit: the earliest pending one since the last finished
// review, or that finished one. It ignores the statuses up to the ID leftover. Without any, it returns an empty status.
func ClaimHolder(statuses []Status, leftover int64) Status {
	var holder Status

	for _, status := range slices.SortedFunc(slices.Values(statuses), byID) {
		if status.ID > leftover && (status.State != StatusPending || holder.State != StatusPending) {
			holder = status
		}
	}

	return holder
}

// NewPending returns the newest pending status that was not there before, or an empty one. When the answer to a claim was
// lost, it is that of the claim, unless somebody else claimed the commit in the same seconds.
func NewPending(before, after []Status) Status {
	return NewestStatus(slices.DeleteFunc(slices.Clone(after), func(status Status) bool {
		return status.State != StatusPending ||
			slices.ContainsFunc(before, func(old Status) bool { return old.ID == status.ID })
	}))
}

// StatusFor returns the status that counts for a change, or an empty one. Another change with the same head has the same
// statuses. A pending one holds up both, but of the others only those count that are about this change.
func StatusFor(change Change, statuses []Status) Status {
	if newest := NewestStatus(statuses); newest.State == StatusPending {
		return newest
	}

	return NewestStatus(slices.DeleteFunc(slices.Clone(statuses), func(status Status) bool {
		isAbout := status.TargetURL == "" || status.TargetURL == change.URL ||
			strings.HasPrefix(status.TargetURL, change.URL+"#")

		return status.State == StatusPending || !isAbout
	}))
}

// NewestStatus returns the status that was created last, or an empty one without any.
func NewestStatus(statuses []Status) Status {
	if len(statuses) == 0 {
		return Status{}
	}

	return slices.MaxFunc(statuses, byID)
}

func byID(a, b Status) int { return cmp.Compare(a.ID, b.ID) }

// ShortText returns the first characters of a text without markup, with an ellipsis when something is missing.
func ShortText(text string, limit int) string {
	const ellipsis = "..."

	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}

	return string(runes[:limit-len(ellipsis)]) + ellipsis
}
