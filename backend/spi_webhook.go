package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// Service hooks are not signed. A delivery is authenticated by the Basic-auth
// password of the subscription, which is the identity's webhook secret. That
// proves the sender knows the secret, not that the body is untouched; HTTPS
// does the rest.
func verifyDelivery(req gp.WebhookRequest, secret string) bool {
	scheme, value, ok := strings.Cut(req.Headers["authorization"], " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	_, password, ok := strings.Cut(string(raw), ":")
	return ok && secretEqual(password, secret)
}

// VerifyAndParseWebhook implements gp.Provider.
func (p *provider) VerifyAndParseWebhook(_ context.Context, req gp.WebhookRequest) ([]gp.Event, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return nil, err
	}
	if !verifyDelivery(req, rec.WebhookSecret) {
		return nil, gp.Errorf(gp.CodeInvalidSignature, "webhook credentials do not match")
	}
	var h struct {
		ID        string          `json:"id"`
		EventType string          `json:"eventType"`
		Message   *message        `json:"message"`
		Resource  json.RawMessage `json:"resource"`
	}
	if err := json.Unmarshal(req.Body, &h); err != nil {
		return nil, gp.Errorf(gp.CodeValidation, "webhook payload is not valid JSON")
	}
	d := &delivery{rec: rec, base: h.ID}
	if d.base == "" {
		sum := sha256.Sum256(req.Body)
		d.base = hex.EncodeToString(sum[:16])
	}
	if h.Message != nil {
		d.message = h.Message.Text
	}
	var evs []gp.Event
	switch h.EventType {
	case "git.push":
		evs, err = d.push(h.Resource)
	case "git.pullrequest.created":
		evs, err = d.pullRequestCreated(h.Resource)
	case "git.pullrequest.updated":
		evs, err = d.pullRequestUpdated(h.Resource, req.Headers[strings.ToLower(notificationHeader)])
	case "ms.vss-code.git-pullrequest-comment-event":
		evs, err = d.comment(h.Resource)
	case "build.complete":
		evs, err = d.build(h.Resource)
	default:
		return nil, nil // merge attempts, work items, releases, …
	}
	if err != nil {
		return nil, gp.AsError(err)
	}
	return evs, nil
}

type message struct {
	Text string `json:"text"`
}

type delivery struct {
	rec     identityRecord
	base    string // the event's id, stable across retries
	message string // the event's English summary, e.g. "Jo approved pull request 3"
}

func badPayload() error {
	return gp.Errorf(gp.CodeValidation, "webhook payload does not match its event type")
}

type hookUser struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	UniqueName  string `json:"uniqueName"`
	Vote        int    `json:"vote"`
	// IsContainer marks a group among the reviewers.
	IsContainer bool `json:"isContainer"`
}

func (u hookUser) login() string {
	if u.UniqueName != "" {
		return u.UniqueName
	}
	return u.ID
}

type hookRepo struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Type          string     `json:"type"`
	Project       adoProject `json:"project"`
	DefaultBranch string     `json:"defaultBranch"`
}

type hookPR struct {
	ID           int        `json:"pullRequestId"`
	Repository   hookRepo   `json:"repository"`
	Status       string     `json:"status"`
	CreatedBy    hookUser   `json:"createdBy"`
	ClosedBy     hookUser   `json:"closedBy"`
	Title        string     `json:"title"`
	Description  string     `json:"description"`
	SourceRef    string     `json:"sourceRefName"`
	TargetRef    string     `json:"targetRefName"`
	IsDraft      bool       `json:"isDraft"`
	SourceCommit adoCommit  `json:"lastMergeSourceCommit"`
	Reviewers    []hookUser `json:"reviewers"`
	Fork         *adoFork   `json:"forkSource"`
}

type adoCommit struct {
	CommitID string `json:"commitId"`
}

type adoFork struct {
	Name       string   `json:"name"`
	Repository hookRepo `json:"repository"`
}

// isMe reports whether u is the identity.
func (d *delivery) isMe(u hookUser) bool {
	return (u.ID != "" && strings.EqualFold(u.ID, d.rec.UserID)) ||
		(u.UniqueName != "" && strings.EqualFold(u.UniqueName, d.rec.Account))
}

func (d *delivery) actor(u hookUser) gp.Actor {
	kind := gp.ActorUser
	// The build service and other service identities are not people.
	if d.isMe(u) || strings.HasPrefix(u.UniqueName, `Build\`) || strings.Contains(u.DisplayName, "Build Service") {
		kind = gp.ActorBot
	}
	return gp.Actor{Login: u.login(), Kind: kind}
}

func (d *delivery) repo(r hookRepo) (gp.RepoRef, bool) {
	path := repoPath{d.rec.Org, r.Project.Name, r.Name}
	if _, ok := splitFullPath(path.String()); !ok || r.ID == "" {
		return gp.RepoRef{}, false
	}
	return repoRefOf(path, adoRepo{ID: r.ID, Name: r.Name, Project: r.Project, DefaultBranch: r.DefaultBranch}), true
}

// finish gives an event its deterministic id.
func (d *delivery) finish(ev gp.Event, parts ...string) gp.Event {
	ev.ID = d.base + ":" + strings.Join(append([]string{string(ev.Kind), ev.Action}, parts...), ":")
	ev.RawRef = d.base
	return ev
}

// mention reports whether text addresses the identity. Azure DevOps stores a
// mention picked from its list as "@<user id>"; a typed "@account" counts too.
func (d *delivery) mention(text string) (rewritten string, addressed []gp.Addressed) {
	byID := regexp.MustCompile(`(?i)@<` + regexp.QuoteMeta(d.rec.UserID) + `>`)
	found := d.rec.UserID != "" && byID.MatchString(text)
	if found {
		text = byID.ReplaceAllLiteralString(text, "@"+d.rec.Account)
	} else if d.rec.Account != "" {
		found = regexp.MustCompile(`(?i)(?:^|[^\w@])@` + regexp.QuoteMeta(d.rec.Account) + `(?:$|[^\w.-]|\.(?:$|[^\w.-]))`).MatchString(text)
	}
	if found {
		addressed = []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaMention}}
	}
	return text, addressed
}

func (d *delivery) subject(pr hookPR) *gp.EventSubject {
	head := &gp.Branch{Ref: stripRef(pr.SourceRef), SHA: pr.SourceCommit.CommitID}
	if repo, ok := d.repo(pr.Repository); ok {
		head.Repo = repo.FullPath
	}
	if pr.Fork != nil {
		head.FromFork, head.Repo = true, ""
		if repo, ok := d.repo(pr.Fork.Repository); ok {
			head.Repo = repo.FullPath
		}
	}
	s := &gp.EventSubject{
		Kind: gp.SubjectChangeRequest, Number: strconv.Itoa(pr.ID), Base: stripRef(pr.TargetRef), Head: head,
		Draft: pr.IsDraft, Author: pr.CreatedBy.login(),
	}
	if path, ok := splitFullPath(repoPath{d.rec.Org, pr.Repository.Project.Name, pr.Repository.Name}.String()); ok {
		s.URL = webURL(path) + "/pullrequest/" + s.Number
	}
	return s
}

// pr parses a pull request resource into the part every event about it shares.
func (d *delivery) pr(raw json.RawMessage) (hookPR, gp.Event, bool, error) {
	var pr hookPR
	if err := json.Unmarshal(raw, &pr); err != nil {
		return pr, gp.Event{}, false, badPayload()
	}
	repo, ok := d.repo(pr.Repository)
	if !ok || pr.ID <= 0 || pr.CreatedBy.login() == "" {
		return pr, gp.Event{}, false, nil
	}
	return pr, gp.Event{Repo: repo, Subject: d.subject(pr), Actor: d.actor(pr.CreatedBy)}, true, nil
}

// reviewRequest is the event for the identity being a reviewer. Its id names
// the pull request and its head, not the delivery: every later change of the
// reviewer list repeats the fact, and core drops the repeats.
func (d *delivery) reviewRequest(base gp.Event, pr hookPR) (gp.Event, bool) {
	for _, r := range pr.Reviewers {
		if r.Vote == 0 && d.isMe(r) {
			ev := base
			ev.Kind, ev.Action, ev.Text = gp.EventReviewRequest, "requested", pr.Title
			ev.Addressed = []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaReviewRequest}}
			ev.ID = "review_request:" + pr.Repository.ID + ":" + strconv.Itoa(pr.ID) + ":" + pr.SourceCommit.CommitID
			ev.RawRef = d.base
			return ev, true
		}
	}
	return gp.Event{}, false
}

func (d *delivery) pullRequestCreated(raw json.RawMessage) ([]gp.Event, error) {
	pr, base, ok, err := d.pr(raw)
	if !ok {
		return nil, err
	}
	ev := base
	ev.Kind, ev.Action, ev.Text = gp.EventChangeRequest, "opened", pr.Title
	_, ev.Addressed = d.mention(pr.Title + "\n" + pr.Description)
	out := []gp.Event{d.finish(ev)}
	if rr, ok := d.reviewRequest(base, pr); ok {
		out = append(out, rr)
	}
	return out, nil
}

// pullRequestUpdated handles the one event type Azure DevOps sends for every
// change. notification names what changed (a header of Paca's own hooks).
func (d *delivery) pullRequestUpdated(raw json.RawMessage, notification string) ([]gp.Event, error) {
	pr, base, ok, err := d.pr(raw)
	if !ok {
		return nil, err
	}
	change := func(action string, actor hookUser, parts ...string) []gp.Event {
		ev := base
		ev.Kind, ev.Action, ev.Text = gp.EventChangeRequest, action, pr.Title
		if actor.login() != "" {
			ev.Actor = d.actor(actor)
		}
		return []gp.Event{d.finish(ev, parts...)}
	}
	switch notification {
	case "PushNotification":
		return change("synchronized", hookUser{}, pr.SourceCommit.CommitID), nil
	case "ReviewersUpdateNotification":
		if rr, ok := d.reviewRequest(base, pr); ok {
			return []gp.Event{rr}, nil
		}
		return nil, nil
	case "ReviewerVoteNotification":
		return d.vote(base, pr)
	}
	switch pr.Status {
	case "completed":
		return change("merged", pr.ClosedBy), nil
	case "abandoned":
		return change("closed", pr.ClosedBy), nil
	}
	// An active pull request: only the summary tells these apart.
	msg := strings.ToLower(d.message)
	switch {
	case strings.Contains(msg, "reactivated"):
		return change("reopened", hookUser{}), nil
	case notification == "StatusUpdateNotification" && !pr.IsDraft && strings.Contains(msg, "published"):
		return change("ready", hookUser{}), nil
	case notification == "StatusUpdateNotification" && pr.IsDraft:
		return change("draft", hookUser{}), nil
	}
	return change("edited", hookUser{}), nil
}

// vote finds who voted: the payload lists every reviewer's vote and names the
// voter only in its summary. An undecidable delivery is dropped.
func (d *delivery) vote(base gp.Event, pr hookPR) ([]gp.Event, error) {
	var voter *hookUser
	var voted []hookUser
	for i, r := range pr.Reviewers {
		if r.DisplayName != "" && strings.HasPrefix(d.message, r.DisplayName+" ") &&
			(voter == nil || len(r.DisplayName) > len(voter.DisplayName)) {
			voter = &pr.Reviewers[i]
		}
		if r.Vote != 0 {
			voted = append(voted, r)
		}
	}
	if voter == nil && len(voted) == 1 {
		voter = &voted[0]
	}
	if voter == nil || voter.login() == "" {
		return nil, nil
	}
	// The vote was just cast, so it was cast on the head the payload names.
	ev := base
	ev.Kind, ev.Action, ev.Actor, ev.Text = gp.EventReview, "submitted", d.actor(*voter), d.message
	ev.ReviewState, ev.ReviewCommitSHA = reviewState(voter.Vote), pr.SourceCommit.CommitID
	return []gp.Event{d.finish(ev, voter.ID, strconv.Itoa(voter.Vote))}, nil
}

// reviewState maps a reviewer's vote: 10 approved, 5 approved with
// suggestions, -5 waiting for the author, -10 rejected, 0 reset.
func reviewState(vote int) string {
	switch {
	case vote > 0:
		return "approved"
	case vote < 0:
		return "changes_requested"
	}
	return "dismissed"
}

func (d *delivery) comment(raw json.RawMessage) ([]gp.Event, error) {
	var h struct {
		Comment struct {
			ID          int      `json:"id"`
			Content     string   `json:"content"`
			CommentType string   `json:"commentType"`
			Author      hookUser `json:"author"`
			Published   string   `json:"publishedDate"`
			Edited      string   `json:"lastContentUpdatedDate"`
			IsDeleted   bool     `json:"isDeleted"`
			Links       struct {
				Threads struct {
					Href string `json:"href"`
				} `json:"threads"`
				Self struct {
					Href string `json:"href"`
				} `json:"self"`
			} `json:"_links"`
		} `json:"comment"`
		PullRequest json.RawMessage `json:"pullRequest"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, badPayload()
	}
	c := h.Comment
	if c.IsDeleted || c.CommentType == "system" || strings.TrimSpace(c.Content) == "" || c.Author.login() == "" || h.PullRequest == nil {
		return nil, nil
	}
	_, ev, ok, err := d.pr(h.PullRequest)
	if !ok {
		return nil, err
	}
	thread := threadIDFrom(c.Links.Threads.Href)
	if thread == "" {
		thread = threadIDFrom(c.Links.Self.Href)
	}
	if thread == "" || c.ID <= 0 {
		return nil, nil
	}
	ev.Kind, ev.Action, ev.Actor = gp.EventComment, "created", d.actor(c.Author)
	if parseTime(c.Edited).Sub(parseTime(c.Published)) > 0 {
		ev.Action = "edited"
	}
	var addressed []gp.Addressed
	ev.Text, addressed = d.mention(c.Content)
	if ev.Action == "created" {
		ev.Addressed = addressed
	}
	// Comment ids are only unique within their thread.
	ev.Location = &gp.Location{ThreadID: thread, CommentID: commentKey(thread, c.ID)}
	parts := []string{ev.Location.CommentID}
	if ev.Action == "edited" {
		parts = append(parts, c.Edited)
	}
	return []gp.Event{d.finish(ev, parts...)}, nil
}

var threadHrefRe = regexp.MustCompile(`(?i)/threads/([0-9]+)`)

func threadIDFrom(href string) string {
	if m := threadHrefRe.FindStringSubmatch(href); m != nil {
		return m[1]
	}
	return ""
}

func commentKey(thread string, comment int) string { return thread + "." + strconv.Itoa(comment) }

func (d *delivery) push(raw json.RawMessage) ([]gp.Event, error) {
	var h struct {
		RefUpdates []struct {
			Name string `json:"name"`
			Old  string `json:"oldObjectId"`
			New  string `json:"newObjectId"`
		} `json:"refUpdates"`
		Repository hookRepo `json:"repository"`
		PushedBy   hookUser `json:"pushedBy"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, badPayload()
	}
	repo, ok := d.repo(h.Repository)
	if !ok || h.PushedBy.login() == "" {
		return nil, nil
	}
	var out []gp.Event
	for _, u := range h.RefUpdates {
		branch, isBranch := strings.CutPrefix(u.Name, "refs/heads/")
		if !isBranch || branch == "" {
			continue
		}
		created, deleted := strings.Trim(u.Old, "0") == "", strings.Trim(u.New, "0") == ""
		ev := gp.Event{Kind: gp.EventPush, Action: "pushed", Repo: repo, Actor: d.actor(h.PushedBy),
			Push: &gp.PushInfo{Ref: branch, SHA: u.New, Created: created, Deleted: deleted}}
		switch {
		case created:
			ev.Action = "created"
		case deleted:
			ev.Action = "deleted"
		}
		out = append(out, d.finish(ev, branch, u.New))
	}
	return out, nil
}

type adoBuild struct {
	ID            int    `json:"id"`
	Status        string `json:"status"`
	Result        string `json:"result"`
	SourceBranch  string `json:"sourceBranch"`
	SourceVersion string `json:"sourceVersion"`
	Definition    struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"definition"`
	Project      adoProject        `json:"project"`
	Repository   hookRepo          `json:"repository"`
	RequestedFor hookUser          `json:"requestedFor"`
	TriggerInfo  map[string]string `json:"triggerInfo"`
}

// sha is the commit a build tested: for a pull request build the source
// branch's head, not the throw-away merge commit.
func (b adoBuild) sha() string {
	if s := b.TriggerInfo["pr.sourceSha"]; s != "" {
		return s
	}
	return b.SourceVersion
}

var prBranchRe = regexp.MustCompile(`^refs/pull/([0-9]+)/merge$`)

func (d *delivery) build(raw json.RawMessage) ([]gp.Event, error) {
	var b adoBuild
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, badPayload()
	}
	conclusion := map[string]string{"succeeded": "success", "partiallySucceeded": "failure", "failed": "failure", "canceled": "cancelled"}[b.Result]
	// Only Azure Repos builds name a repository Paca can know.
	if conclusion == "" || b.ID <= 0 || b.Repository.Type != "TfsGit" || b.Repository.ID == "" {
		return nil, nil
	}
	r := b.Repository
	r.Project = b.Project
	if r.Name == "" || r.Project.Name == "" {
		var g adoRepo
		err := d.rec.api().get("/_apis/git/repositories/"+seg(r.ID), &g)
		if isCode(err, gp.CodeNotFound, gp.CodeForbidden) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		r.Name, r.Project, r.DefaultBranch = g.Name, g.Project, g.DefaultBranch
	}
	repo, ok := d.repo(r)
	if !ok {
		return nil, nil
	}
	actor := d.actor(b.RequestedFor)
	if actor.Login == "" {
		actor = gp.Actor{Login: "azure-pipelines", Kind: gp.ActorBot}
	}
	ev := gp.Event{Kind: gp.EventCheck, Action: "completed", Repo: repo, Actor: actor,
		Check: &gp.CheckInfo{Name: b.Definition.Name, Conclusion: conclusion, RunID: strconv.Itoa(b.ID), SHA: b.sha()}}
	if ev.Check.Name == "" {
		ev.Check.Name = "pipeline"
	}
	if m := prBranchRe.FindStringSubmatch(b.SourceBranch); m != nil {
		ev.Subject = &gp.EventSubject{Kind: gp.SubjectChangeRequest, Number: m[1],
			Head: &gp.Branch{Ref: stripRef(b.TriggerInfo["pr.sourceBranch"]), SHA: b.sha()}}
	}
	return []gp.Event{d.finish(ev, strconv.Itoa(b.ID), b.Result)}, nil
}
