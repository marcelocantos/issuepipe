// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backfill

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/marcelocantos/issuepipe/internal/store"
)

// ListedComment is one comment from a repository-wide comment listing.
// GitHub's listing names the issue only by URL, so IssueNumber is parsed
// from it and mapped to a stored issue by the runner.
type ListedComment struct {
	IssueNumber int64
	Comment     store.Comment
}

// CommentLister fetches every issue comment in a repository. A Lister that
// also implements it gets comment backfill, which recovers comments posted
// while the process was down.
type CommentLister interface {
	ListComments(ctx context.Context, repoID int64) ([]ListedComment, error)
}

// backfillComments applies a repository's listed comments. Comments on
// numbers that are not stored issues (pull requests) are skipped. Deleted
// comments are absent from a listing; backfill does not remove them, since
// a listing cannot tell a deletion from a comment it never returned.
func (r *Runner) backfillComments(ctx context.Context, cl CommentLister, repo *store.RepoDB, repoID int64) (int, error) {
	listed, err := cl.ListComments(ctx, repoID)
	if err != nil {
		return 0, fmt.Errorf("list comments for repo %d: %w", repoID, err)
	}
	applied := 0
	for _, lc := range listed {
		issueNodeID, err := repo.IssueNodeIDByNumber(lc.IssueNumber)
		if err != nil {
			return applied, err
		}
		if issueNodeID == "" {
			continue
		}
		c := lc.Comment
		c.IssueNodeID = issueNodeID
		c.RepoID = repoID
		if _, err := repo.ApplyComment(store.Issue{}, c); err != nil {
			return applied, fmt.Errorf("apply comment %s: %w", c.CommentNodeID, err)
		}
		applied++
	}
	return applied, nil
}

// ListComments implements CommentLister by paginating
// GET /repositories/{id}/issues/comments, which covers issues and pull
// requests alike.
func (c *GitHubAppClient) ListComments(ctx context.Context, repoID int64) ([]ListedComment, error) {
	base := c.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	token, err := c.Token(ctx, repoID)
	if err != nil {
		return nil, err
	}
	var out []ListedComment
	for page := 1; ; page++ {
		u, err := url.Parse(fmt.Sprintf("%s/repositories/%d/issues/comments", base, repoID))
		if err != nil {
			return nil, err
		}
		q := u.Query()
		q.Set("per_page", strconv.Itoa(pageSize))
		q.Set("page", strconv.Itoa(page))
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var payload []ghComment
		decErr := json.NewDecoder(resp.Body).Decode(&payload)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("github list comments repo %d: status %d", repoID, resp.StatusCode)
		}
		if decErr != nil {
			return nil, decErr
		}
		for _, g := range payload {
			number, err := issueNumberFromURL(g.IssueURL)
			if err != nil {
				return nil, fmt.Errorf("comment %s: %w", g.NodeID, err)
			}
			raw, err := marshalJSON(g)
			if err != nil {
				return nil, fmt.Errorf("marshal comment %s: %w", g.NodeID, err)
			}
			out = append(out, ListedComment{
				IssueNumber: number,
				Comment: store.Comment{
					CommentNodeID: g.NodeID,
					CommentID:     g.ID,
					AuthorLogin:   g.User.Login,

					AuthorAssociation: g.AuthorAssociation,
					Body:              g.Body,
					HTMLURL:           g.HTMLURL,
					CreatedAt:         g.CreatedAt,
					UpdatedAt:         g.UpdatedAt,
					RawJSON:           string(raw),
				},
			})
		}
		if len(payload) < pageSize {
			break
		}
	}
	return out, nil
}

// issueNumberFromURL reads N from an API issue URL ending in /issues/N.
func issueNumberFromURL(s string) (int64, error) {
	i := strings.LastIndex(s, "/issues/")
	if i < 0 {
		return 0, fmt.Errorf("issue_url %q has no /issues/ segment", s)
	}
	n, err := strconv.ParseInt(s[i+len("/issues/"):], 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("issue_url %q has no issue number", s)
	}
	return n, nil
}

type ghComment struct {
	ID        int64  `json:"id"`
	NodeID    string `json:"node_id"`
	Body      string `json:"body"`
	HTMLURL   string `json:"html_url"`
	IssueURL  string `json:"issue_url"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	AuthorAssociation string `json:"author_association"`
}
