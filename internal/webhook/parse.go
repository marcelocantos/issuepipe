// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"encoding/json"
	"fmt"

	"github.com/marcelocantos/issuepipe/internal/store"
)

// ghIssue is the subset of a webhook payload's issue object we store.
type ghIssue struct {
	NodeID    string `json:"node_id"`
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	HTMLURL   string `json:"html_url"`
	UpdatedAt string `json:"updated_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	AuthorAssociation string `json:"author_association"`
	Labels            []struct {
		Name string `json:"name"`
	} `json:"labels"`
	// PullRequest is present when the "issue" is a pull request, which
	// GitHub reports through issue_comment too.
	PullRequest *json.RawMessage `json:"pull_request"`
}

type ghRepository struct {
	ID     int64  `json:"id"`
	NodeID string `json:"node_id"`
}

// issuesEvent is the subset of a GitHub issues webhook payload we need.
type issuesEvent struct {
	Action     string       `json:"action"`
	Issue      ghIssue      `json:"issue"`
	Repository ghRepository `json:"repository"`
}

// issueCommentEvent is the subset of a GitHub issue_comment webhook
// payload we need.
type issueCommentEvent struct {
	Action  string  `json:"action"`
	Issue   ghIssue `json:"issue"`
	Comment struct {
		ID        int64  `json:"id"`
		NodeID    string `json:"node_id"`
		Body      string `json:"body"`
		HTMLURL   string `json:"html_url"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		AuthorAssociation string `json:"author_association"`
	} `json:"comment"`
	Repository ghRepository `json:"repository"`
}

// IssuesDelivery is a parsed issues event.
type IssuesDelivery struct {
	Action string
	Issue  store.Issue
}

// CommentDelivery is a parsed issue_comment event.
type CommentDelivery struct {
	Action  string
	Issue   store.Issue
	Comment store.Comment
}

// ParseIssuesEvent maps a GitHub issues webhook JSON body to a store.Issue.
// Returns (nil, nil) for events that are not issues-shaped or lack stable ids.
func ParseIssuesEvent(body []byte) (*store.Issue, error) {
	d, err := ParseIssuesDelivery(body)
	if err != nil || d == nil {
		return nil, err
	}
	return &d.Issue, nil
}

// ParseIssuesDelivery parses an issues event with its action. Returns
// (nil, nil) when the payload lacks stable ids.
func ParseIssuesDelivery(body []byte) (*IssuesDelivery, error) {
	var ev issuesEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("parse issues event: %w", err)
	}
	if ev.Issue.NodeID == "" || ev.Repository.ID == 0 {
		return nil, nil
	}
	issue, err := toStoreIssue(ev.Issue, ev.Repository, body)
	if err != nil {
		return nil, err
	}
	return &IssuesDelivery{Action: ev.Action, Issue: issue}, nil
}

// ParseCommentDelivery parses an issue_comment event. Returns (nil, nil)
// when the payload lacks stable ids or the comment is on a pull request.
func ParseCommentDelivery(body []byte) (*CommentDelivery, error) {
	var ev issueCommentEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("parse issue_comment event: %w", err)
	}
	if ev.Issue.NodeID == "" || ev.Comment.NodeID == "" || ev.Repository.ID == 0 {
		return nil, nil
	}
	if ev.Issue.PullRequest != nil {
		return nil, nil
	}
	// The issue's own raw payload is not stored from a comment delivery:
	// it would replace the issue event's payload with a comment event.
	issue, err := toStoreIssue(ev.Issue, ev.Repository, nil)
	if err != nil {
		return nil, err
	}
	return &CommentDelivery{
		Action: ev.Action,
		Issue:  issue,
		Comment: store.Comment{
			CommentNodeID: ev.Comment.NodeID,
			CommentID:     ev.Comment.ID,
			IssueNodeID:   ev.Issue.NodeID,
			RepoID:        ev.Repository.ID,
			AuthorLogin:   ev.Comment.User.Login,

			AuthorAssociation: ev.Comment.AuthorAssociation,
			Body:              ev.Comment.Body,
			HTMLURL:           ev.Comment.HTMLURL,
			CreatedAt:         ev.Comment.CreatedAt,
			UpdatedAt:         ev.Comment.UpdatedAt,
			RawJSON:           string(body),
		},
	}, nil
}

func toStoreIssue(g ghIssue, repo ghRepository, raw []byte) (store.Issue, error) {
	names := make([]string, 0, len(g.Labels))
	for _, l := range g.Labels {
		names = append(names, l.Name)
	}
	labels, err := json.Marshal(names)
	if err != nil {
		return store.Issue{}, err
	}
	return store.Issue{
		IssueNodeID: g.NodeID,
		RepoID:      repo.ID,
		RepoNodeID:  repo.NodeID,
		Number:      g.Number,
		Title:       g.Title,
		Body:        g.Body, // a JSON null body decodes to ""
		State:       g.State,
		LabelsJSON:  string(labels),
		AuthorLogin: g.User.Login,

		AuthorAssociation: g.AuthorAssociation,
		HTMLURL:           g.HTMLURL,
		UpdatedAt:         g.UpdatedAt,
		RawJSON:           string(raw),
	}, nil
}
