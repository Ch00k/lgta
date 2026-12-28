package gitlab

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/Ch00k/lgta/internal/forge"
)

// Threads implements forge.Forge. It also leaves out internal notes, because fewer people can see them than the review,
// which can quote what the judge read.
func (c *Client) Threads(ctx context.Context, change forge.Change) ([]forge.Thread, error) {
	doing := fmt.Sprintf("getting the threads of %s!%d", change.Repo, change.Number)

	discussions, err := all(func(page gitlab.ListOptions) ([]*gitlab.Discussion, *gitlab.Response, error) {
		return c.api.Discussions.ListMergeRequestDiscussions(change.Repo, int64(change.Number),
			&gitlab.ListMergeRequestDiscussionsOptions{ListOptions: page}, gitlab.WithContext(ctx))
	})
	if err != nil {
		return nil, c.explain(err, doing)
	}

	user, err := c.userID(ctx)
	if err != nil {
		return nil, err
	}

	var threads []forge.Thread

	members := map[int64]bool{0: false} // 0 stands for a deleted account
	isMember := func(user gitlab.NoteAuthor) (bool, error) {
		if _, known := members[user.ID]; !known {
			found, err := c.isMember(ctx, change.Repo, user)
			if err != nil {
				return false, err
			}

			members[user.ID] = found
		}

		return members[user.ID], nil
	}

	for _, discussion := range discussions {
		notes := slices.DeleteFunc(discussion.Notes, func(note *gitlab.Note) bool {
			return note.System || note.Internal || note.CreatedAt == nil
		})
		if len(notes) == 0 {
			continue
		}

		thread := describe(change, discussion.ID, notes)

		for _, resolver := range resolvers(notes) {
			trusted, err := isMember(resolver)
			if err != nil {
				return nil, err
			}

			thread.Resolved = thread.Resolved && (trusted || resolver.ID == user)
		}

		for _, note := range notes {
			member, err := isMember(note.Author)
			if err != nil {
				return nil, err
			}

			thread.Comments = append(thread.Comments, forge.Comment{
				Author:    note.Author.Username,
				Own:       note.Author.ID == user,
				Member:    member,
				Body:      note.Body,
				CreatedAt: *note.CreatedAt,
			})
		}

		threads = append(threads, thread)
	}

	slices.SortStableFunc(threads, func(a, b forge.Thread) int {
		return a.Comments[0].CreatedAt.Compare(b.Comments[0].CreatedAt)
	})

	return threads, nil
}

// Resolve implements forge.Forge.
func (c *Client) Resolve(ctx context.Context, change forge.Change, thread string) error {
	_, _, err := c.api.Discussions.ResolveMergeRequestDiscussion(change.Repo, int64(change.Number), thread,
		&gitlab.ResolveMergeRequestDiscussionOptions{Resolved: new(true)}, gitlab.WithContext(ctx))
	if err != nil {
		return c.explain(err, fmt.Sprintf("resolving a thread of %s!%d", change.Repo, change.Number))
	}

	return nil
}

// resolvers returns those who resolved the notes of a thread, with the ID 0 for a deleted account.
func resolvers(notes []*gitlab.Note) []gitlab.NoteAuthor {
	var users []gitlab.NoteAuthor

	for _, note := range notes {
		if note.Resolvable && note.Resolved {
			users = append(users, gitlab.NoteAuthor(note.ResolvedBy))
		}
	}

	return users
}

// describe returns a thread without its comments. It counts as resolved whoever did that.
func describe(change forge.Change, id string, notes []*gitlab.Note) forge.Thread {
	isOpen := func(note *gitlab.Note) bool { return note.Resolvable && !note.Resolved }
	isResolved := func(note *gitlab.Note) bool { return note.Resolvable && note.Resolved }
	isResolvable := func(note *gitlab.Note) bool { return note.Resolvable }

	thread := forge.Thread{
		ID:       id,
		URL:      noteURL(change, notes[0].ID),
		Resolved: slices.ContainsFunc(notes, isResolved) && !slices.ContainsFunc(notes, isOpen),
		// An older GitLab makes a plain comment of a finding outside the diff.
		Unresolvable: !slices.ContainsFunc(notes, isResolvable),
	}

	if position := notes[0].Position; position != nil {
		thread.File = cmp.Or(position.NewPath, position.OldPath)

		// GitLab moves a comment along with its line. It stays at an earlier revision when the line is gone.
		if position.HeadSHA == change.HeadSHA {
			thread.Line = int(cmp.Or(position.NewLine, position.OldLine))
			thread.BeforeChange = position.NewLine == 0 && position.OldLine != 0
		}
	}

	return thread
}

func noteURL(change forge.Change, note int64) string {
	return fmt.Sprintf("%s#note_%d", change.URL, note)
}

// tokenBot matches the user name that GitLab gives to the account of a project or group access token.
var tokenBot = regexp.MustCompile(`^(project|group)_[0-9]+_bot([0-9]*|_.*)$`)

// isMember reports whether a user has a role in the project, or through its groups, that can change its code. In a
// public project, strangers get no role, and reporters are often guests of the project too. A bot can repeat what
// strangers write, whatever its role is.
func (c *Client) isMember(ctx context.Context, repo string, user gitlab.NoteAuthor) (bool, error) {
	if tokenBot.MatchString(user.Username) {
		return false, nil
	}

	member, _, err := c.api.ProjectMembers.GetInheritedProjectMember(repo, user.ID, gitlab.WithContext(ctx))
	if errors.Is(err, gitlab.ErrNotFound) {
		return false, nil
	}

	if err != nil {
		return false, c.explain(err, "getting the members of "+repo)
	}

	return member.AccessLevel >= gitlab.DeveloperPermissions, nil
}
