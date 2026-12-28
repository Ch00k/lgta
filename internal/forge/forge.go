// Package forge describes changes (GitHub pull requests and GitLab merge requests) and what the review needs from the
// forge that hosts them.
package forge

import (
	"context"
	"errors"
	"time"
)

// Kind is the software a forge runs.
type Kind string

// The kinds of forge.
const (
	KindGitHub Kind = "github"
	KindGitLab Kind = "gitlab"
)

// State says whether a change can still be merged.
type State string

// The states of a change.
const (
	StateOpen   State = "open"
	StateClosed State = "closed"
	StateMerged State = "merged"
)

// LeftoverError says what a failed Post could not clean up. It wraps nothing, and it can be joined with other errors.
type LeftoverError struct {
	Advice string // what the user can do about it
}

func (e *LeftoverError) Error() string { return e.Advice }

// ErrNotFound is returned when a change does not exist or the token cannot see it.
var ErrNotFound = errors.New("not found")

// PermissionError is returned when the forge knows the token but does not let it do something. Whether that is fatal is
// up to the caller: a review works without commit statuses.
type PermissionError struct {
	Message string // what was refused, and what the user can do about it
}

func (e *PermissionError) Error() string { return e.Message }

// RateLimitError is returned when the forge wants no more requests of the account for some time.
type RateLimitError struct {
	Message string
	RetryAt time.Time // zero when the forge does not say
}

func (e *RateLimitError) Error() string { return e.Message }

// Change is a pull request or a merge request.
type Change struct {
	Forge  string // the name of the forge in the profile
	Repo   string // the full path as the forge spells it: "owner/name", on GitLab also "group/subgroup/name"
	Number int
	URL    string

	Title       string
	Description string
	Author      string // the login name
	State       State

	HeadSHA    string // can be fetched from CloneURL, also when the change comes from a fork
	HeadBranch string
	// HeadRepo is the repository with HeadBranch, in the form that Tip takes. It is empty when that is gone or
	// the token cannot see it.
	HeadRepo string

	// BaseSHA is the tip of the target branch, which can be ahead of the merge base. When the change is not open any more,
	// it is a former tip.
	BaseSHA    string
	BaseBranch string

	CloneURL string // the HTTPS address of Repo, without credentials
}

// Reference is a change or an issue that a change refers to.
type Reference struct {
	URL         string
	Title       string
	Description string
}

// Thread is a discussion on a change: one attached to code, or a comment on the change as a whole with its replies.
type Thread struct {
	ID   string // as the forge names it
	URL  string
	File string // empty for a comment on the change as a whole
	Line int    // in the file after the change, or before it for a removed line; 0 when the line is gone
	// BeforeChange says that the line is a removed one.
	BeforeChange bool
	// Resolved says that a member or the account of the token closed it. The author of a change can do that too without
	// being either, and that does not count.
	Resolved bool
	// Unresolvable says that nobody can resolve it, because it is a plain comment on GitLab. GitHub leaves this false, also
	// for a comment on the change as a whole.
	Unresolvable bool
	Comments     []Comment // oldest first
}

// Comment is one message of a thread.
type Comment struct {
	Author string // the login name
	// Own says that the account of the token wrote it.
	Own bool
	// Member says that the author belongs to the project: a maintainer, not a stranger who can only comment.
	Member    bool
	Body      string
	CreatedAt time.Time
}

// Line is a line of a changed file that the diff shows, by its number before and after the change. An added line has
// no Old and a removed line has no New: the number is 0.
type Line struct {
	Old int
	New int
}

// Place is where in the diff a comment belongs.
type Place struct {
	Path    string // after the change, or before it for a deleted file
	OldPath string // before the change; the same as Path unless the file was renamed
	First   Line
	Last    Line // the same as First for a single line
}

// ReviewComment is one finding to post. It starts its own thread where the forge allows that.
type ReviewComment struct {
	Place *Place // nil for a finding that the diff does not show
	Body  string // Markdown that a model can have written, so its HTML and images are shown as text
	// Suggestion replaces the lines of the place. It is nil without one, and empty to remove them.
	Suggestion *string

	// Marker and Footer are Markdown of lgta itself, which goes up exactly as it is. The marker is the first line, also
	// when the comment has to go into the summary. The footer comes last.
	Marker string
	Footer string
}

// Review is what goes up on a change at once.
type Review struct {
	HeadSHA string // the reviewed revision
	// MergeBaseSHA is the commit that the reviewed revision was compared with.
	MergeBaseSHA string
	Marker       string // the first line of the summary, as in ReviewComment
	Summary      string // Markdown, as the body of a ReviewComment
	Comments     []ReviewComment
	// Log tells the user why posting takes long. It can be nil.
	Log func(format string, values ...any)
}

// Forge is one configured account on GitHub or GitLab.
type Forge interface {
	// Change returns the change with this number in repo, or an error that wraps ErrNotFound.
	Change(ctx context.Context, repo string, number int) (Change, error)

	// OpenChange returns the open change whose head is this branch of repo. When repo is a fork, that includes changes
	// opened in the repository it was forked from. Without one, the error wraps ErrNotFound. With several, the error
	// lists their URLs.
	OpenChange(ctx context.Context, repo, branch string) (Change, error)

	// Tip returns the newest commit of a branch, also right after a push that Change does not show yet. When the branch does
	// not exist or the token cannot see the repository, the error wraps ErrNotFound.
	Tip(ctx context.Context, repo, branch string) (string, error)

	// Login returns the login name of the token's account.
	Login(ctx context.Context) (string, error)

	// Referenced returns the changes and issues that the title and description of a change refer to, in that order. It
	// looks at no more than limit of them, and only at those of the same owner or top-level group. It leaves out what the
	// token cannot see, and what is in a less visible kind of repository than the change, such as a private one from a
	// public change. With an error, the result holds what could be read.
	Referenced(ctx context.Context, change Change, limit int) ([]Reference, error)

	// Threads returns the discussions on a change, oldest first. Comments that the forge wrote itself, such as "changed
	// the title", are left out.
	Threads(ctx context.Context, change Change) ([]Thread, error)

	// Post puts a review on a change so that all of it appears at once, and returns the address of its summary. A comment
	// that the forge does not accept at its place, and one without a place, still goes up.
	Post(ctx context.Context, change Change, review Review) (string, error)

	// Resolve closes a thread on a change, by the ID that Threads returned. Resolving one twice is fine. Without the permission
	// for it, the error is a *PermissionError.
	Resolve(ctx context.Context, change Change, thread string) error

	// SetStatus writes lgta's commit status on the head of a change. Setting the same state twice is fine. Without
	// the permission for it, the error is a *PermissionError.
	SetStatus(ctx context.Context, change Change, head string, status Status) error

	// Status returns the newest commit status of lgta on the head of a change, or an empty one when there is none. It
	// leaves out a pending one that was withdrawn, and the result of another change with the same head, see StatusFor.
	// Without the permission for it, the error is a *PermissionError.
	Status(ctx context.Context, change Change, head string) (Status, error)

	// Claim writes a pending status for a review that is about to start, unless another lgta was earlier. Any number
	// of them can call it at the same moment, and exactly one gets the review. It returns the status that counts and
	// whether that is the one from this call. If not, it can also be a finished one, when the other was that quick.
	//
	// A pending status that nobody works on any more, such as that of a crashed review, stands in the way: leftover is the
	// ID of the newest one, as Status returned it, or 0.
	//
	// It goes on when ctx is cancelled after the status was written. When it fails after that, or when the answer to the
	// write is lost, it returns the status of this call with the error, because it can still be there.
	Claim(ctx context.Context, change Change, status Status, leftover int64) (Status, bool, error)

	// Permissions finds out what the token can do in a repository. It changes nothing: to learn whether the token can
	// write, it sends requests that the forge refuses for another reason, such as a status for a commit that does not
	// exist. An error means that there is no answer, and wraps ErrNotFound when the token cannot see the repository.
	Permissions(ctx context.Context, repo string) ([]Permission, error)
}
