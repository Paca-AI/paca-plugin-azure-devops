package main

import (
	"context"
	"html"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	maxDescription = 4000
	zeroSHA        = "0000000000000000000000000000000000000000"
	commentText    = 1 // CommentType.text
	voteApproved   = 10
	voteWaiting    = -5 // "waiting for the author", what a request for changes is
)

// ── pull requests ────────────────────────────────────────────────────────────

func checkDescription(body string) error {
	if len([]rune(body)) > maxDescription {
		return gp.Errorf(gp.CodeValidation, "Azure DevOps limits a pull request description to %d characters", maxDescription)
	}
	return nil
}

// OpenChangeRequest implements gp.Provider. Labels and reviewers are applied
// after the pull request exists, so failing at them does not fail the call.
func (p *provider) OpenChangeRequest(_ context.Context, req gp.OpenCRRequest) (gp.ChangeRequest, error) {
	var none gp.ChangeRequest
	title, head, base := strings.TrimSpace(req.Title), stripRef(req.Head), stripRef(req.Base)
	if title == "" || head == "" || base == "" || head == base {
		return none, gp.Errorf(gp.CodeValidation, "title, head and base are required, and head must differ from base")
	}
	if err := checkDescription(req.Body); err != nil {
		return none, err
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	body := map[string]any{
		"title": title, "description": req.Body, "isDraft": req.Draft,
		"sourceRefName": "refs/heads/" + head, "targetRefName": "refs/heads/" + base,
	}
	var x adoPR
	if err := r.call(request{method: "POST", path: r.base + "/pullRequests", body: body}, &x); err != nil {
		return none, err
	}
	cr := r.changeRequest(x)
	path := r.base + "/pullRequests/" + cr.Number
	for _, l := range req.Labels {
		if r.addLabel(path, l) == nil {
			cr.Labels = append(cr.Labels, l)
		}
	}
	for _, login := range req.Reviewers {
		if r.addReviewer(path, login) == nil {
			cr.Reviewers = append(cr.Reviewers, login)
		}
	}
	return cr, nil
}

// UpdateChangeRequest implements gp.Provider.
func (p *provider) UpdateChangeRequest(_ context.Context, req gp.UpdateCRRequest) (gp.ChangeRequest, error) {
	var none gp.ChangeRequest
	body := map[string]any{}
	if req.Title != nil {
		if strings.TrimSpace(*req.Title) == "" {
			return none, gp.Errorf(gp.CodeValidation, "the title cannot be empty")
		}
		body["title"] = *req.Title
	}
	if req.Body != nil {
		if err := checkDescription(*req.Body); err != nil {
			return none, err
		}
		body["description"] = *req.Body
	}
	if req.Draft != nil {
		body["isDraft"] = *req.Draft
	}
	if req.State != nil {
		switch *req.State {
		case gp.CROpen:
			body["status"] = "active"
		case gp.CRClosed:
			body["status"] = "abandoned"
		default:
			return none, gp.Errorf(gp.CodeValidation, "state must be open or closed: merging is a separate operation")
		}
	}
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	if len(body) > 0 {
		if err := r.call(request{method: "PATCH", path: path, body: body}, nil); err != nil {
			return none, err
		}
	}
	x, err := r.pr(path)
	if err != nil {
		return none, err
	}
	return r.changeRequest(x), nil
}

// MergeChangeRequest implements gp.Merger. Completing a pull request is
// asynchronous on Azure DevOps, so it is read back a few times.
func (p *provider) MergeChangeRequest(_ context.Context, req gp.MergeRequest) (gp.MergeResult, error) {
	var none gp.MergeResult
	strategy := map[string]string{"": "noFastForward", "merge": "noFastForward", "squash": "squash", "rebase": "rebase"}[req.Method]
	if strings.TrimSpace(req.ExpectedHeadSHA) == "" || strategy == "" {
		return none, gp.Errorf(gp.CodeValidation, "expected_head_sha is required and method must be merge, squash or rebase")
	}
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	x, err := r.pr(path)
	if err != nil {
		return none, err
	}
	if x.Status != "active" || !strings.EqualFold(x.SourceCommit.CommitID, req.ExpectedHeadSHA) {
		return none, gp.Errorf(gp.CodeConflict, "the pull request is not open at the expected commit")
	}
	body := map[string]any{
		"status":                "completed",
		"lastMergeSourceCommit": map[string]string{"commitId": x.SourceCommit.CommitID},
		"completionOptions":     map[string]any{"mergeStrategy": strategy},
	}
	if err := r.call(request{method: "PATCH", path: path, body: body}, &x); err != nil {
		return none, err
	}
	for attempt := 0; ; attempt++ {
		switch {
		case x.Status == "completed":
			return gp.MergeResult{SHA: x.LastMerge.CommitID}, nil
		case x.MergeStatus == "conflicts":
			return none, gp.Errorf(gp.CodeConflict, "the pull request has merge conflicts")
		case x.MergeStatus == "rejectedByPolicy":
			return none, gp.Errorf(gp.CodeConflict, "a branch policy refused the merge")
		case attempt == 5:
			return none, gp.Errorf(gp.CodeTransient, "Azure DevOps accepted the merge but has not finished it: check the pull request")
		}
		if x, err = r.pr(path); err != nil {
			return none, err
		}
	}
}

// ── comments and reviews ─────────────────────────────────────────────────────

func newComment(parent int, body string) map[string]any {
	return map[string]any{"parentCommentId": parent, "content": body, "commentType": commentText}
}

// newThread posts a thread and returns its first comment's key.
func (r repoAPI) newThread(prPath string, thread map[string]any) (string, int, error) {
	var out adoThread
	if err := r.call(request{method: "POST", path: prPath + "/threads", body: thread}, &out); err != nil {
		return "", 0, err
	}
	if out.ID == 0 || len(out.Comments) == 0 {
		return "", 0, gp.Errorf(gp.CodeInternal, "Azure DevOps returned an incomplete thread")
	}
	return commentKey(strconv.Itoa(out.ID), out.Comments[0].ID), out.ID, nil
}

// Comment implements gp.Provider. A pull request comment is a thread without a
// status, so it does not count against a "resolve all comments" policy.
func (p *provider) Comment(_ context.Context, req gp.CommentRequest) (gp.CommentResult, error) {
	var none gp.CommentResult
	if strings.TrimSpace(req.Body) == "" {
		return none, gp.Errorf(gp.CodeValidation, "body is required")
	}
	switch req.Subject.Kind {
	case gp.SubjectChangeRequest:
		r, path, err := p.prAPI(req.Target, req.Subject.Number)
		if err != nil {
			return none, err
		}
		id, thread, err := r.newThread(path, map[string]any{"comments": []any{newComment(0, req.Body)}})
		if err != nil {
			return none, err
		}
		return gp.CommentResult{ID: id, URL: webURL(r.path) + "/pullrequest/" + req.Subject.Number + "?discussionId=" + strconv.Itoa(thread)}, nil
	case gp.SubjectIssue:
		r, w, err := p.workItem(req.Target, req.Subject.Number)
		if err != nil {
			return none, err
		}
		var out struct {
			ID int `json:"id"`
		}
		text := strings.ReplaceAll(html.EscapeString(req.Body), "\n", "<br>")
		err = r.call(request{method: "POST", path: r.commentsPath(w), version: commentsVersion, body: map[string]string{"text": text}}, &out)
		if err != nil {
			return none, err
		}
		if out.ID == 0 {
			return none, gp.Errorf(gp.CodeInternal, "Azure DevOps returned no comment id")
		}
		return gp.CommentResult{ID: "wi." + strconv.Itoa(out.ID)}, nil
	}
	return none, gp.Errorf(gp.CodeValidation, "subject kind must be issue or change_request")
}

// threadPath finds an existing thread of a pull request.
func (p *provider) threadPath(t gp.Target, num, thread string) (repoAPI, string, error) {
	r, path, err := p.prAPI(t, num)
	if err != nil {
		return repoAPI{}, "", err
	}
	n, err := number(thread)
	if err != nil {
		return repoAPI{}, "", gp.Errorf(gp.CodeNotFound, "thread not found")
	}
	path += "/threads/" + strconv.Itoa(n)
	var x adoThread
	if err := r.get(path, &x); err != nil {
		return repoAPI{}, "", err
	}
	return r, path, nil
}

// ReplyThread implements gp.Provider.
func (p *provider) ReplyThread(_ context.Context, req gp.ReplyThreadRequest) (gp.CommentResult, error) {
	var none gp.CommentResult
	if strings.TrimSpace(req.Body) == "" {
		return none, gp.Errorf(gp.CodeValidation, "body is required")
	}
	r, path, err := p.threadPath(req.Target, req.Number, req.ThreadID)
	if err != nil {
		return none, err
	}
	var out adoComment
	if err := r.call(request{method: "POST", path: path + "/comments", body: newComment(1, req.Body)}, &out); err != nil {
		return none, err
	}
	if out.ID == 0 {
		return none, gp.Errorf(gp.CodeInternal, "Azure DevOps returned no comment id")
	}
	return gp.CommentResult{ID: commentKey(req.ThreadID, out.ID), URL: webURL(r.path) + "/pullrequest/" + req.Number + "?discussionId=" + req.ThreadID}, nil
}

// ResolveThread implements gp.ThreadResolver.
func (p *provider) ResolveThread(_ context.Context, req gp.ResolveThreadRequest) (gp.Empty, error) {
	r, path, err := p.threadPath(req.Target, req.Number, req.ThreadID)
	if err != nil {
		return gp.Empty{}, err
	}
	status := "active"
	if req.Resolved {
		status = "fixed"
	}
	return gp.Empty{}, r.call(request{method: "PATCH", path: path, body: map[string]string{"status": status}}, nil)
}

// SubmitReview implements gp.Provider, emulating a batch review: a thread per
// inline comment, then the vote, then the summary.
func (p *provider) SubmitReview(_ context.Context, req gp.SubmitReviewRequest) (gp.ReviewResult, error) {
	var none gp.ReviewResult
	vote := 0
	switch req.Verdict {
	case gp.VerdictComment:
	case gp.VerdictApprove:
		vote = voteApproved
	case gp.VerdictRequestChanges:
		vote = voteWaiting
	default:
		return none, gp.Errorf(gp.CodeValidation, "verdict must be comment, approve or request_changes")
	}
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	if _, err := r.pr(path); err != nil {
		return none, err
	}
	// Everything is checked before anything is posted.
	var threads []map[string]any
	if len(req.Comments) > 0 {
		changes, iteration, _, err := r.allChanges(path)
		if err != nil {
			return none, err
		}
		byPath := map[string]adoChange{}
		for _, c := range changes {
			byPath[c.path()] = c
		}
		for _, c := range req.Comments {
			change, ok := byPath[relPath(c.Path)]
			if !ok || c.Line <= 0 || strings.TrimSpace(c.Body) == "" || (c.Side != "" && c.Side != "new" && c.Side != "old") {
				return none, gp.Errorf(gp.CodeValidation, "every comment needs a body, a line and a file the pull request changes (%s)", c.Path)
			}
			side, file := "right", "/"+change.path()
			if c.Side == "old" {
				side = "left"
				if change.OriginalPath != "" {
					file = "/" + relPath(change.OriginalPath)
				}
			}
			at := map[string]int{"line": c.Line, "offset": 1}
			threads = append(threads, map[string]any{
				"comments":      []any{newComment(0, c.Body)},
				"status":        "active",
				"threadContext": map[string]any{"filePath": file, side + "FileStart": at, side + "FileEnd": at},
				"pullRequestThreadContext": map[string]any{
					"changeTrackingId": change.TrackingID,
					"iterationContext": map[string]int{"firstComparingIteration": 1, "secondComparingIteration": iteration},
				},
			})
		}
	}
	res := gp.ReviewResult{Emulated: true, URL: webURL(r.path) + "/pullrequest/" + req.Number}
	for _, t := range threads {
		if _, _, err := r.newThread(path, t); err != nil {
			e := gp.AsError(err)
			return none, gp.Errorf(e.Code, "%d of %d inline comments were posted: %s", res.Posted, len(threads), e.Message)
		}
		res.Posted++
	}
	if vote != 0 {
		body := map[string]any{"id": r.rec.UserID, "vote": vote}
		if err := r.call(request{method: "PUT", path: path + "/reviewers/" + seg(r.rec.UserID), body: body}, nil); err != nil {
			return none, err
		}
	}
	summary := strings.TrimSpace(req.Summary)
	if req.Verdict == gp.VerdictRequestChanges {
		summary = strings.TrimSpace("**Changes requested**\n\n" + summary)
	}
	if summary != "" {
		id, _, err := r.newThread(path, map[string]any{"comments": []any{newComment(0, summary)}})
		if err != nil {
			return none, err
		}
		res.ID = id
	}
	return res, nil
}

// ── statuses ─────────────────────────────────────────────────────────────────

// SetStatus implements gp.Provider: a pull request status on a pull request,
// else a commit status. Posting the same context again replaces what is shown.
func (p *provider) SetStatus(_ context.Context, req gp.SetStatusRequest) (gp.StatusResult, error) {
	var none gp.StatusResult
	state := map[gp.RunState]string{
		gp.RunQueued: "pending", gp.RunInProgress: "pending", gp.RunSuccess: "succeeded",
		gp.RunFailure: "failed", gp.RunCancelled: "error",
	}[req.State]
	name := strings.TrimSpace(req.Title)
	if state == "" || name == "" {
		return none, gp.Errorf(gp.CodeValidation, "state and title are required")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	var path string
	switch {
	case req.Subject.Kind == gp.SubjectChangeRequest && req.Subject.Number != "":
		n, err := number(req.Subject.Number)
		if err != nil {
			return none, err
		}
		path = r.base + "/pullRequests/" + strconv.Itoa(n) + "/statuses"
	case shaRe.MatchString(req.SHA):
		path = r.base + "/commits/" + req.SHA + "/statuses"
	default:
		return none, gp.Errorf(gp.CodeValidation, "a commit or pull request is required")
	}
	description, _ := cutHead(req.Summary, 400)
	if description == "" {
		description = name
	}
	body := map[string]any{"state": state, "description": description, "context": map[string]string{"name": name, "genre": statusGenre}}
	if req.URL != "" {
		body["targetUrl"] = req.URL
	}
	if err := r.call(request{method: "POST", path: path, body: body}, nil); err != nil {
		return none, err
	}
	return gp.StatusResult{StatusRef: statusGenre + "/" + name}, nil
}

// ── labels, reviewers, builds ────────────────────────────────────────────────

func (r repoAPI) addLabel(prPath, name string) error {
	return r.call(request{method: "POST", path: prPath + "/labels", body: map[string]string{"name": name}}, nil)
}

func (r repoAPI) addReviewer(prPath, login string) error {
	who, ok, err := findIdentity(r.adoAPI, login)
	if err != nil {
		return err
	}
	if !ok {
		return gp.Errorf(gp.CodeValidation, "unknown user %q", login)
	}
	return r.call(request{method: "PUT", path: prPath + "/reviewers/" + seg(who.ID), body: map[string]any{"id": who.ID, "vote": 0}}, nil)
}

// AddLabels implements gp.LabelManager for pull requests.
func (p *provider) AddLabels(_ context.Context, req gp.LabelsRequest) (gp.Empty, error) {
	if req.Subject.Kind != gp.SubjectChangeRequest {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "labels can only be added to pull requests")
	}
	if len(req.Labels) == 0 {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "labels are required")
	}
	r, path, err := p.prAPI(req.Target, req.Subject.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	for _, l := range req.Labels {
		if err := r.addLabel(path, l); err != nil {
			return gp.Empty{}, err
		}
	}
	return gp.Empty{}, nil
}

// RequestReviewers implements gp.ReviewerRequester.
func (p *provider) RequestReviewers(_ context.Context, req gp.PeopleRequest) (gp.Empty, error) {
	if req.Subject.Kind != gp.SubjectChangeRequest || len(req.Logins) == 0 {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "a pull request and reviewers are required")
	}
	r, path, err := p.prAPI(req.Target, req.Subject.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	for _, login := range req.Logins {
		if err := r.addReviewer(path, login); err != nil {
			return gp.Empty{}, err
		}
	}
	return gp.Empty{}, nil
}

// RerunChecks implements gp.CheckRerunner: it retries the failed jobs of the
// commit's builds.
func (p *provider) RerunChecks(_ context.Context, req gp.RerunRequest) (gp.Empty, error) {
	var none gp.Empty
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	g, err := r.info()
	if err != nil {
		return none, err
	}
	sha, err := r.commitOf(req.Ref)
	if err != nil {
		return none, err
	}
	builds, err := r.buildsOf(g.ID, sha)
	if err != nil {
		return none, err
	}
	matched := req.CheckID == ""
	for _, b := range builds {
		if req.CheckID != "" && req.CheckID != "build:"+strconv.Itoa(b.ID) {
			continue
		}
		matched = true
		if s := buildState(b); s != gp.CheckFailure && s != gp.CheckCancelled {
			continue
		}
		path := r.project() + "/_apis/build/builds/" + strconv.Itoa(b.ID) + "?retry=true"
		if err := r.call(request{method: "PATCH", path: path, body: map[string]any{}}, nil); err != nil {
			return none, err
		}
	}
	if !matched {
		return none, gp.Errorf(gp.CodeNotFound, "check not found")
	}
	return none, nil
}
