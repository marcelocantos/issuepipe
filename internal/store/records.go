// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"

	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
)

// Write rules, shared by issues and comments:
//
//   - A delivery whose updated_at is older than the stored row is ignored,
//     so a late or redelivered event never overwrites a newer one (sync
//     analysis D2). GitHub's updated_at is fixed-width UTC ISO-8601, so text
//     order is time order. Equal timestamps apply in arrival order.
//   - A tombstoned (deleted) row is final: no later delivery revives it.
//   - The repository revision advances only when exported content changes.
//     Redelivering identical content writes nothing, so consumers polling
//     the export see no new activity.
//
// Every method takes r.mu for its whole duration, including the Master
// flush (sync analysis D1).

// UpsertIssue stores an issue delivery under the write rules above.
func (r *RepoDB) UpsertIssue(issue Issue) error {
	_, err := r.ApplyIssue(issue)
	return err
}

// ApplyIssue stores an issue delivery and reports whether exported content
// changed.
func (r *RepoDB) ApplyIssue(issue Issue) (bool, error) {
	return r.write(func() (bool, error) { return r.applyIssueLocked(issue) })
}

// TombstoneIssue marks an issue deleted (or transferred away from this
// repository) at time at. Its title, body, raw payload and its comments'
// bodies are cleared, since content is often deleted because it was
// sensitive; the row stays so a late delivery cannot revive it.
func (r *RepoDB) TombstoneIssue(issue Issue, at string) (bool, error) {
	return r.write(func() (bool, error) {
		cur, ok, err := r.getIssueLocked(issue.IssueNodeID)
		if err != nil {
			return false, err
		}
		if ok && cur.DeletedAt != "" {
			return false, nil
		}
		rev, err := r.bumpRevisionLocked()
		if err != nil {
			return false, err
		}
		if !ok {
			err = r.DB.Exec(`
INSERT INTO issues (issue_node_id, repo_id, repo_node_id, number, state,
                    html_url, updated_at, deleted_at, rev)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				issue.IssueNodeID, issue.RepoID, issue.RepoNodeID, issue.Number,
				issue.State, issue.HTMLURL, issue.UpdatedAt, at, rev)
		} else {
			err = r.DB.Exec(`
UPDATE issues SET title = '', body = '', raw_json = '', deleted_at = ?, rev = ?,
                  updated_at = max(updated_at, ?)
WHERE issue_node_id = ?`,
				at, rev, issue.UpdatedAt, issue.IssueNodeID)
		}
		if err != nil {
			return false, fmt.Errorf("tombstone issue: %w", err)
		}
		if err := r.DB.Exec(`
UPDATE comments SET body = '', raw_json = '', deleted_at = ?, rev = ?
WHERE issue_node_id = ? AND deleted_at = ''`,
			at, rev, issue.IssueNodeID); err != nil {
			return false, fmt.Errorf("tombstone comments of issue: %w", err)
		}
		return true, nil
	})
}

// ApplyComment stores a comment delivery. parent is the issue as carried in
// the same delivery (GitHub bumps an issue's updated_at when it is
// commented on); it is applied first, under the same rules. A comment on a
// tombstoned issue is ignored. A changed comment advances its issue's rev.
func (r *RepoDB) ApplyComment(parent Issue, c Comment) (bool, error) {
	return r.write(func() (bool, error) {
		live, err := r.applyParentLocked(parent, c.IssueNodeID)
		if err != nil || !live {
			return false, err
		}
		cur, ok, err := r.getCommentLocked(c.CommentNodeID)
		if err != nil {
			return false, err
		}
		if ok {
			if cur.DeletedAt != "" || c.UpdatedAt < cur.UpdatedAt {
				return false, nil
			}
			if cur.Body == c.Body && cur.AuthorAssociation == c.AuthorAssociation {
				if c.UpdatedAt == cur.UpdatedAt {
					return false, nil
				}
				// Newer timestamp, same text: record it without new activity.
				err := r.DB.Exec(`UPDATE comments SET updated_at = ?, raw_json = ? WHERE comment_node_id = ?`,
					c.UpdatedAt, c.RawJSON, c.CommentNodeID)
				return false, err
			}
		}
		rev, err := r.bumpRevisionLocked()
		if err != nil {
			return false, err
		}
		if err := r.DB.Exec(`
INSERT INTO comments (comment_node_id, comment_id, issue_node_id, repo_id, author_login,
                      author_association, body, html_url, created_at, updated_at, rev, raw_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(comment_node_id) DO UPDATE SET
  author_association = excluded.author_association,
  body = excluded.body,
  html_url = excluded.html_url,
  updated_at = excluded.updated_at,
  rev = excluded.rev,
  raw_json = excluded.raw_json`,
			c.CommentNodeID, c.CommentID, c.IssueNodeID, c.RepoID, c.AuthorLogin,
			c.AuthorAssociation, c.Body, c.HTMLURL, c.CreatedAt, c.UpdatedAt, rev, c.RawJSON); err != nil {
			return false, fmt.Errorf("upsert comment: %w", err)
		}
		if err := r.setIssueRevLocked(c.IssueNodeID, rev); err != nil {
			return false, err
		}
		return true, nil
	})
}

// TombstoneComment marks a comment deleted at time at and clears its body.
// A deletion of a comment never stored is recorded as a tombstone too, so a
// late "created" redelivery cannot add it.
func (r *RepoDB) TombstoneComment(parent Issue, c Comment, at string) (bool, error) {
	return r.write(func() (bool, error) {
		live, err := r.applyParentLocked(parent, c.IssueNodeID)
		if err != nil || !live {
			return false, err
		}
		cur, ok, err := r.getCommentLocked(c.CommentNodeID)
		if err != nil {
			return false, err
		}
		if ok && cur.DeletedAt != "" {
			return false, nil
		}
		rev, err := r.bumpRevisionLocked()
		if err != nil {
			return false, err
		}
		if !ok {
			if err := r.DB.Exec(`
INSERT INTO comments (comment_node_id, comment_id, issue_node_id, repo_id, author_login,
                      html_url, created_at, updated_at, deleted_at, rev)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				c.CommentNodeID, c.CommentID, c.IssueNodeID, c.RepoID, c.AuthorLogin,
				c.HTMLURL, c.CreatedAt, c.UpdatedAt, at, rev); err != nil {
				return false, fmt.Errorf("insert comment tombstone: %w", err)
			}
		} else if err := r.DB.Exec(`
UPDATE comments SET body = '', raw_json = '', deleted_at = ?, rev = ?
WHERE comment_node_id = ?`, at, rev, c.CommentNodeID); err != nil {
			return false, fmt.Errorf("tombstone comment: %w", err)
		}
		if err := r.setIssueRevLocked(c.IssueNodeID, rev); err != nil {
			return false, err
		}
		return true, nil
	})
}

// Export is a repository's full issue and comment state with its revision.
type Export struct {
	Revision int64
	Issues   []IssueWithComments
}

// IssueWithComments is one issue and its comments, oldest first.
type IssueWithComments struct {
	Issue
	Comments []Comment
}

// Export reads the whole repository, tombstones included.
func (r *RepoDB) Export() (Export, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.DB == nil {
		return Export{}, ErrClosed
	}
	rev, err := r.revisionLocked()
	if err != nil {
		return Export{}, err
	}
	issues, err := r.DB.Query(`SELECT ` + issueColumns + ` FROM issues ORDER BY number, id`)
	if err != nil {
		return Export{}, err
	}
	out := Export{Revision: rev, Issues: make([]IssueWithComments, 0, len(issues.Rows))}
	index := make(map[string]int, len(issues.Rows))
	for _, row := range issues.Rows {
		is := issueFromRow(row)
		index[is.IssueNodeID] = len(out.Issues)
		out.Issues = append(out.Issues, IssueWithComments{Issue: is, Comments: []Comment{}})
	}
	comments, err := r.DB.Query(`SELECT ` + commentColumns + ` FROM comments ORDER BY created_at, id`)
	if err != nil {
		return Export{}, err
	}
	for _, row := range comments.Rows {
		c := commentFromRow(row)
		if i, ok := index[c.IssueNodeID]; ok {
			out.Issues[i].Comments = append(out.Issues[i].Comments, c)
		}
	}
	return out, nil
}

// Revision returns the repository revision.
func (r *RepoDB) Revision() (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.DB == nil {
		return 0, ErrClosed
	}
	return r.revisionLocked()
}

// CountIssues returns the number of rows in the issues table, tombstones
// included.
func (r *RepoDB) CountIssues() (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.DB == nil {
		return 0, ErrClosed
	}
	res, err := r.DB.Query("SELECT COUNT(*) FROM issues")
	if err != nil {
		return 0, err
	}
	if len(res.Rows) == 0 {
		return 0, fmt.Errorf("empty count result")
	}
	return asInt64(res.Rows[0][0]), nil
}

// GetIssue returns one issue by node id, or false if missing.
func (r *RepoDB) GetIssue(issueNodeID string) (Issue, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.DB == nil {
		return Issue{}, false, ErrClosed
	}
	return r.getIssueLocked(issueNodeID)
}

// GetComment returns one comment by node id, or false if missing.
func (r *RepoDB) GetComment(commentNodeID string) (Comment, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.DB == nil {
		return Comment{}, false, ErrClosed
	}
	return r.getCommentLocked(commentNodeID)
}

// IssueNodeIDByNumber maps an issue number to its node id, or "" when the
// number is not a stored issue (for example, a pull request).
func (r *RepoDB) IssueNodeIDByNumber(number int64) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.DB == nil {
		return "", ErrClosed
	}
	res, err := r.DB.Query(`SELECT issue_node_id FROM issues WHERE number = ? ORDER BY id DESC LIMIT 1`, number)
	if err != nil {
		return "", err
	}
	if len(res.Rows) == 0 {
		return "", nil
	}
	return asString(res.Rows[0][0]), nil
}

// write runs fn as one locked transaction and, when exported content
// changed, wakes anyone waiting on the repository (Catalog.Changed). The
// wake happens after r.mu is released: Catalog.Close takes the catalog lock
// before each repository lock, so taking them in the other order here could
// deadlock.
func (r *RepoDB) write(fn func() (bool, error)) (bool, error) {
	r.mu.Lock()
	changed, err := r.inTx(fn)
	r.mu.Unlock()
	if changed && r.onChange != nil {
		r.onChange()
	}
	return changed, err
}

// inTx runs fn in one transaction and flushes the Master after commit, so
// Replicas see the change and a failed write leaves nothing behind. The
// transaction is rolled back on any path that does not commit, including a
// failed COMMIT and a panic in fn, so the shared handle is never left
// inside an open transaction.
func (r *RepoDB) inTx(fn func() (bool, error)) (changed bool, err error) {
	if r.DB == nil {
		return false, ErrClosed
	}
	if err := r.DB.Exec("BEGIN"); err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := r.DB.Exec("ROLLBACK"); rbErr != nil && err != nil {
			err = fmt.Errorf("%w (rollback: %v)", err, rbErr)
		}
	}()
	changed, err = fn()
	if err != nil {
		return false, err
	}
	if err := r.DB.Exec("COMMIT"); err != nil {
		return false, err
	}
	committed = true
	if _, err := r.Master.Flush(); err != nil {
		return false, fmt.Errorf("master flush: %w", err)
	}
	return changed, nil
}

// applyParentLocked applies a comment delivery's issue, if it carries one,
// and reports whether the comment's issue is live (stored and not
// tombstoned). A comment whose issue is unknown is still accepted: GitHub
// always sends the issue with a comment, so this only arises in backfill,
// where the caller resolved the issue from the store.
func (r *RepoDB) applyParentLocked(parent Issue, issueNodeID string) (bool, error) {
	if parent.IssueNodeID != "" {
		if parent.IssueNodeID != issueNodeID {
			return false, fmt.Errorf("comment issue %q does not match delivered issue %q", issueNodeID, parent.IssueNodeID)
		}
		if _, err := r.applyIssueLocked(parent); err != nil {
			return false, err
		}
	}
	cur, ok, err := r.getIssueLocked(issueNodeID)
	if err != nil {
		return false, err
	}
	return !ok || cur.DeletedAt == "", nil
}

func (r *RepoDB) applyIssueLocked(in Issue) (bool, error) {
	cur, ok, err := r.getIssueLocked(in.IssueNodeID)
	if err != nil {
		return false, err
	}
	if ok {
		if cur.DeletedAt != "" || in.UpdatedAt < cur.UpdatedAt {
			return false, nil
		}
		// Backfill listings carry no repository node id; keep the stored
		// one (sync analysis D7).
		if in.RepoNodeID == "" {
			in.RepoNodeID = cur.RepoNodeID
		}
		// A comment delivery carries the issue but not an issues-event
		// payload; keep the stored one.
		if in.RawJSON == "" {
			in.RawJSON = cur.RawJSON
		}
		same := cur.RepoNodeID == in.RepoNodeID && cur.Number == in.Number &&
			cur.Title == in.Title && cur.Body == in.Body && cur.State == in.State &&
			cur.LabelsJSON == in.LabelsJSON && cur.AuthorLogin == in.AuthorLogin &&
			cur.AuthorAssociation == in.AuthorAssociation &&
			cur.HTMLURL == in.HTMLURL
		if same {
			if in.UpdatedAt == cur.UpdatedAt {
				return false, nil
			}
			// Newer timestamp with nothing exported changed (for example,
			// the bump GitHub gives an issue when it is commented on).
			err := r.DB.Exec(`UPDATE issues SET updated_at = ?, raw_json = ? WHERE issue_node_id = ?`,
				in.UpdatedAt, in.RawJSON, in.IssueNodeID)
			return false, err
		}
	}
	rev, err := r.bumpRevisionLocked()
	if err != nil {
		return false, err
	}
	if err := r.DB.Exec(`
INSERT INTO issues (
  issue_node_id, repo_id, repo_node_id, number, title, body, state,
  labels_json, author_login, author_association, html_url, updated_at, raw_json, rev
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(issue_node_id) DO UPDATE SET
  repo_id = excluded.repo_id,
  repo_node_id = excluded.repo_node_id,
  number = excluded.number,
  title = excluded.title,
  body = excluded.body,
  state = excluded.state,
  labels_json = excluded.labels_json,
  author_login = excluded.author_login,
  author_association = excluded.author_association,
  html_url = excluded.html_url,
  updated_at = excluded.updated_at,
  raw_json = excluded.raw_json,
  rev = excluded.rev`,
		in.IssueNodeID, in.RepoID, in.RepoNodeID, in.Number, in.Title, in.Body, in.State,
		in.LabelsJSON, in.AuthorLogin, in.AuthorAssociation, in.HTMLURL, in.UpdatedAt, in.RawJSON, rev); err != nil {
		return false, fmt.Errorf("upsert issue: %w", err)
	}
	return true, nil
}

func (r *RepoDB) bumpRevisionLocked() (int64, error) {
	if err := r.DB.Exec(`UPDATE repo_meta SET revision = revision + 1 WHERE id = 1`); err != nil {
		return 0, fmt.Errorf("bump revision: %w", err)
	}
	return r.revisionLocked()
}

func (r *RepoDB) revisionLocked() (int64, error) {
	res, err := r.DB.Query(`SELECT revision FROM repo_meta WHERE id = 1`)
	if err != nil {
		return 0, fmt.Errorf("read revision: %w", err)
	}
	if len(res.Rows) == 0 {
		return 0, fmt.Errorf("repo_meta row missing")
	}
	return asInt64(res.Rows[0][0]), nil
}

func (r *RepoDB) setIssueRevLocked(issueNodeID string, rev int64) error {
	if err := r.DB.Exec(`UPDATE issues SET rev = ? WHERE issue_node_id = ?`, rev, issueNodeID); err != nil {
		return fmt.Errorf("set issue rev: %w", err)
	}
	return nil
}

const issueColumns = `issue_node_id, repo_id, repo_node_id, number, title, body, state,
  labels_json, author_login, html_url, updated_at, raw_json, rev, deleted_at, author_association`

func issueFromRow(row []sqlpipe.Value) Issue {
	return Issue{
		IssueNodeID: asString(row[0]),
		RepoID:      asInt64(row[1]),
		RepoNodeID:  asString(row[2]),
		Number:      asInt64(row[3]),
		Title:       asString(row[4]),
		Body:        asString(row[5]),
		State:       asString(row[6]),
		LabelsJSON:  asString(row[7]),
		AuthorLogin: asString(row[8]),
		HTMLURL:     asString(row[9]),
		UpdatedAt:   asString(row[10]),
		RawJSON:     asString(row[11]),
		Rev:         asInt64(row[12]),
		DeletedAt:   asString(row[13]),

		AuthorAssociation: asString(row[14]),
	}
}

func (r *RepoDB) getIssueLocked(issueNodeID string) (Issue, bool, error) {
	res, err := r.DB.Query(`SELECT `+issueColumns+` FROM issues WHERE issue_node_id = ?`, issueNodeID)
	if err != nil {
		return Issue{}, false, err
	}
	if len(res.Rows) == 0 {
		return Issue{}, false, nil
	}
	return issueFromRow(res.Rows[0]), true, nil
}

const commentColumns = `comment_node_id, comment_id, issue_node_id, repo_id, author_login,
  body, html_url, created_at, updated_at, raw_json, rev, deleted_at, author_association`

func commentFromRow(row []sqlpipe.Value) Comment {
	return Comment{
		CommentNodeID: asString(row[0]),
		CommentID:     asInt64(row[1]),
		IssueNodeID:   asString(row[2]),
		RepoID:        asInt64(row[3]),
		AuthorLogin:   asString(row[4]),
		Body:          asString(row[5]),
		HTMLURL:       asString(row[6]),
		CreatedAt:     asString(row[7]),
		UpdatedAt:     asString(row[8]),
		RawJSON:       asString(row[9]),
		Rev:           asInt64(row[10]),
		DeletedAt:     asString(row[11]),

		AuthorAssociation: asString(row[12]),
	}
}

func (r *RepoDB) getCommentLocked(commentNodeID string) (Comment, bool, error) {
	res, err := r.DB.Query(`SELECT `+commentColumns+` FROM comments WHERE comment_node_id = ?`, commentNodeID)
	if err != nil {
		return Comment{}, false, err
	}
	if len(res.Rows) == 0 {
		return Comment{}, false, nil
	}
	return commentFromRow(res.Rows[0]), true, nil
}
