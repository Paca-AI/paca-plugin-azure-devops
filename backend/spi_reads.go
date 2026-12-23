package main

import (
	"context"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	listPerPage  = 30
	maxDiffFiles = 100
	// maxDiffFileSize skips the diff of a file too large to compare.
	maxDiffFileSize = 1 << 20
	maxChangePages  = 20
)

func number(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, gp.Errorf(gp.CodeNotFound, "there is no number %q", s)
	}
	return n, nil
}

// prAPI returns the repository view plus the pull request's base path.
func (p *provider) prAPI(t gp.Target, num string) (repoAPI, string, error) {
	r, err := p.repoFor(t)
	if err != nil {
		return repoAPI{}, "", err
	}
	n, err := number(num)
	if err != nil {
		return repoAPI{}, "", err
	}
	return r, r.base + "/pullRequests/" + strconv.Itoa(n), nil
}

// ── pull requests ────────────────────────────────────────────────────────────

type adoPR struct {
	hookPR
	Created     string    `json:"creationDate"`
	Closed      string    `json:"closedDate"`
	MergeStatus string    `json:"mergeStatus"`
	LastMerge   adoCommit `json:"lastMergeCommit"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (r repoAPI) changeRequest(x adoPR) gp.ChangeRequest {
	state := gp.CROpen
	switch x.Status {
	case "completed":
		state = gp.CRMerged
	case "abandoned":
		state = gp.CRClosed
	}
	cr := gp.ChangeRequest{
		Number: strconv.Itoa(x.ID), Title: x.Title, Body: x.Description, State: state, Draft: x.IsDraft,
		Head:   gp.Branch{Ref: stripRef(x.SourceRef), SHA: x.SourceCommit.CommitID, Repo: r.path.String()},
		Base:   gp.Branch{Ref: stripRef(x.TargetRef), Repo: r.path.String()},
		Author: x.CreatedBy.login(), URL: webURL(r.path) + "/pullrequest/" + strconv.Itoa(x.ID),
		UpdatedAt: parseTime(x.Closed),
	}
	if cr.UpdatedAt.IsZero() {
		cr.UpdatedAt = parseTime(x.Created)
	}
	if f := x.Fork; f != nil {
		cr.Head.FromFork = true
		cr.Head.Repo = repoPath{r.path.Org, f.Repository.Project.Name, f.Repository.Name}.String()
	}
	for _, l := range x.Labels {
		cr.Labels = append(cr.Labels, l.Name)
	}
	for _, v := range x.Reviewers {
		cr.Reviewers = append(cr.Reviewers, v.login())
	}
	return cr
}

func (r repoAPI) pr(path string) (adoPR, error) {
	var x adoPR
	if err := r.get(path, &x); err != nil {
		return x, err
	}
	if x.ID == 0 {
		return x, gp.Errorf(gp.CodeNotFound, "pull request not found")
	}
	return x, nil
}

// GetChangeRequest implements gp.Provider.
func (p *provider) GetChangeRequest(_ context.Context, req gp.CRRequest) (gp.ChangeRequest, error) {
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	x, err := r.pr(path)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	return r.changeRequest(x), nil
}

// ── changes and diffs ────────────────────────────────────────────────────────

type adoChange struct {
	TrackingID   int    `json:"changeTrackingId"`
	ChangeType   string `json:"changeType"`
	OriginalPath string `json:"originalPath"`
	Item         struct {
		Path             string `json:"path"`
		ObjectID         string `json:"objectId"`
		OriginalObjectID string `json:"originalObjectId"`
		IsFolder         bool   `json:"isFolder"`
	} `json:"item"`
}

func relPath(p string) string { return strings.TrimPrefix(p, "/") }

func (c adoChange) path() string {
	if c.Item.Path != "" {
		return relPath(c.Item.Path)
	}
	return relPath(c.OriginalPath) // a deleted file may only be named here
}

func (c adoChange) has(kind string) bool {
	for _, t := range strings.Split(c.ChangeType, ",") {
		if strings.TrimSpace(t) == kind {
			return true
		}
	}
	return false
}

func (c adoChange) status() string {
	switch {
	case c.has("delete"):
		return "removed"
	case c.has("add") || c.has("undelete"):
		return "added"
	case c.has("rename"):
		return "renamed"
	}
	return "modified"
}

// latestIteration is the newest push of a pull request.
func (r repoAPI) latestIteration(prPath string) (int, error) {
	var out struct {
		Value []struct {
			ID int `json:"id"`
		} `json:"value"`
	}
	if err := r.get(prPath+"/iterations", &out); err != nil {
		return 0, err
	}
	last := 0
	for _, i := range out.Value {
		last = max(last, i.ID)
	}
	return last, nil
}

// changes returns one page of the files changed against the merge base, and the
// offset of the next page (0: none).
func (r repoAPI) changes(prPath string, iteration, skip int) ([]adoChange, int, error) {
	if iteration == 0 {
		return nil, 0, nil
	}
	var out struct {
		Entries  []adoChange `json:"changeEntries"`
		NextSkip int         `json:"nextSkip"`
	}
	path := prPath + "/iterations/" + strconv.Itoa(iteration) + "/changes?$top=100&$skip=" + strconv.Itoa(skip)
	if err := r.get(path, &out); err != nil {
		return nil, 0, err
	}
	files := out.Entries[:0]
	for _, c := range out.Entries {
		if !c.Item.IsFolder && c.path() != "" {
			files = append(files, c)
		}
	}
	return files, out.NextSkip, nil
}

// allChanges returns every changed file; truncated is true past the page cap.
func (r repoAPI) allChanges(prPath string) (all []adoChange, iteration int, truncated bool, err error) {
	if iteration, err = r.latestIteration(prPath); err != nil {
		return nil, 0, false, err
	}
	skip := 0
	for page := 0; page < maxChangePages; page++ {
		batch, next, err := r.changes(prPath, iteration, skip)
		if err != nil {
			return nil, 0, false, err
		}
		all = append(all, batch...)
		if next <= skip {
			return all, iteration, false, nil
		}
		skip = next
	}
	return all, iteration, true, nil
}

// ListChangedFiles implements gp.Provider. Azure DevOps does not count changed
// lines, so Additions and Deletions are left 0 rather than fetching every file.
func (p *provider) ListChangedFiles(_ context.Context, req gp.PagedCRRequest) (gp.ChangedFilePage, error) {
	var none gp.ChangedFilePage
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	skip, err := cursorOffset(req.Cursor)
	if err != nil {
		return none, err
	}
	iteration, err := r.latestIteration(path)
	if err != nil {
		return none, err
	}
	batch, next, err := r.changes(path, iteration, skip)
	if err != nil {
		return none, err
	}
	out := gp.ChangedFilePage{Items: []gp.ChangedFile{}}
	for _, c := range batch {
		f := gp.ChangedFile{Path: c.path(), Status: c.status()}
		if f.Status == "renamed" {
			f.OldPath = relPath(c.OriginalPath)
		}
		out.Items = append(out.Items, f)
	}
	if next > skip {
		out.NextCursor = strconv.Itoa(next)
	}
	return out, nil
}

func (r repoAPI) blob(id string) (string, error) {
	if id == "" || strings.Trim(id, "0") == "" {
		return "", nil
	}
	return r.do(request{method: "GET", path: r.base + "/blobs/" + seg(id) + "?$format=octetstream", accept: "application/octet-stream"})
}

// isBinary also catches bytes that are not UTF-8, which reach the plugin as
// replacement characters.
func isBinary(s string) bool { return strings.ContainsAny(s, "\x00\ufffd") }

func (r repoAPI) fileDiff(c adoChange) (text string, truncated bool, err error) {
	newPath, oldPath, status := c.path(), c.path(), c.status()
	if status == "renamed" && c.OriginalPath != "" {
		oldPath = relPath(c.OriginalPath)
	}
	oldID, newID := c.Item.OriginalObjectID, c.Item.ObjectID
	if status == "added" {
		oldID = ""
	}
	if status == "removed" {
		if oldID == "" {
			oldID = newID
		}
		newID = ""
	}
	head := "diff --git a/" + oldPath + " b/" + newPath + "\n"
	if status == "renamed" {
		head += "rename from " + oldPath + "\nrename to " + newPath + "\n"
		if oldID == "" {
			oldID = newID // a pure rename
		}
	}
	from, to := "a/"+oldPath, "b/"+newPath
	switch status {
	case "added":
		head, from = head+"new file mode 100644\n", "/dev/null"
	case "removed":
		head, to = head+"deleted file mode 100644\n", "/dev/null"
	}
	if oldID == newID {
		return head, false, nil
	}
	oldText, err := r.blob(oldID)
	if err != nil {
		return "", false, err
	}
	newText, err := r.blob(newID)
	if err != nil {
		return "", false, err
	}
	switch {
	case isBinary(oldText) || isBinary(newText):
		return head + "Binary files " + from + " and " + to + " differ\n", false, nil
	case len(oldText) > maxDiffFileSize || len(newText) > maxDiffFileSize:
		return head + "File too large to compare\n", true, nil
	}
	body := hunks(oldText, newText)
	if body == "" {
		return head, false, nil
	}
	return head + "--- " + from + "\n+++ " + to + "\n" + body, false, nil
}

// GetDiff implements gp.Provider.
func (p *provider) GetDiff(_ context.Context, req gp.DiffRequest) (gp.Diff, error) {
	var none gp.Diff
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	changes, _, truncated, err := r.allChanges(path)
	if err != nil {
		return none, err
	}
	if req.Path != "" {
		for _, c := range changes {
			if c.path() == relPath(req.Path) {
				changes, truncated = []adoChange{c}, false
				goto render
			}
		}
		return none, gp.Errorf(gp.CodeNotFound, "the pull request does not change that file")
	}
render:
	if len(changes) > maxDiffFiles {
		changes, truncated = changes[:maxDiffFiles], true
	}
	var b strings.Builder
	for _, c := range changes {
		text, cut, err := r.fileDiff(c)
		if err != nil {
			return none, err
		}
		b.WriteString(text)
		truncated = truncated || cut
		if req.MaxBytes > 0 && b.Len() > req.MaxBytes {
			break
		}
	}
	text, cut := cutHead(b.String(), req.MaxBytes)
	return gp.Diff{Text: text, Truncated: truncated || cut}, nil
}

// ── threads, comments and work items ─────────────────────────────────────────

type adoComment struct {
	ID      int      `json:"id"`
	Author  hookUser `json:"author"`
	Content string   `json:"content"`
	Type    string   `json:"commentType"`
	Created string   `json:"publishedDate"`
	Deleted bool     `json:"isDeleted"`
}

type adoPosition struct {
	Line int `json:"line"`
}

type adoThread struct {
	ID       int          `json:"id"`
	Status   string       `json:"status"`
	Deleted  bool         `json:"isDeleted"`
	Comments []adoComment `json:"comments"`
	Context  *struct {
		Path  string       `json:"filePath"`
		Right *adoPosition `json:"rightFileStart"`
		Left  *adoPosition `json:"leftFileStart"`
	} `json:"threadContext"`
}

func isResolved(status string) bool {
	switch status {
	case "fixed", "wontFix", "closed", "byDesign":
		return true
	}
	return false
}

func (r repoAPI) comment(num string, thread int, c adoComment) gp.Comment {
	kind := gp.ActorUser
	if strings.EqualFold(c.Author.ID, r.rec.UserID) || strings.Contains(c.Author.DisplayName, "Build Service") {
		kind = gp.ActorBot
	}
	author := c.Author.login()
	if author == "" {
		author = c.Author.DisplayName
	}
	return gp.Comment{
		ID: commentKey(strconv.Itoa(thread), c.ID), Author: author, AuthorKind: kind, Body: c.Content,
		URL:       webURL(r.path) + "/pullrequest/" + num + "?discussionId=" + strconv.Itoa(thread),
		CreatedAt: parseTime(c.Created),
	}
}

// threads returns the pull request's discussions, without Azure DevOps' own
// activity entries.
func (r repoAPI) threads(prPath, num string) ([]gp.Thread, error) {
	var out struct {
		Value []adoThread `json:"value"`
	}
	if err := r.get(prPath+"/threads", &out); err != nil {
		return nil, err
	}
	res := []gp.Thread{}
	for _, t := range out.Value {
		th := gp.Thread{ID: strconv.Itoa(t.ID), Resolved: isResolved(t.Status)}
		for _, c := range t.Comments {
			if !c.Deleted && c.Type != "system" && c.Content != "" {
				th.Comments = append(th.Comments, r.comment(num, t.ID, c))
			}
		}
		if t.Deleted || len(th.Comments) == 0 {
			continue
		}
		if x := t.Context; x != nil {
			th.Path = relPath(x.Path)
			if x.Right != nil {
				th.Line = x.Right.Line
			} else if x.Left != nil {
				th.Line = x.Left.Line
			}
		}
		res = append(res, th)
	}
	return res, nil
}

// ListThreads implements gp.Provider.
func (p *provider) ListThreads(_ context.Context, req gp.PagedCRRequest) (gp.ThreadPage, error) {
	var none gp.ThreadPage
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	offset, err := cursorOffset(req.Cursor)
	if err != nil {
		return none, err
	}
	all, err := r.threads(path, req.Number)
	if err != nil {
		return none, err
	}
	items, next := slicePage(all, offset, listPerPage)
	return gp.ThreadPage{Items: items, NextCursor: next}, nil
}

// ListComments implements gp.Provider.
func (p *provider) ListComments(_ context.Context, req gp.ListCommentsRequest) (gp.CommentPage, error) {
	var none gp.CommentPage
	offset, err := cursorOffset(req.Cursor)
	if err != nil {
		return none, err
	}
	var all []gp.Comment
	switch req.Subject.Kind {
	case gp.SubjectChangeRequest:
		r, path, err := p.prAPI(req.Target, req.Subject.Number)
		if err != nil {
			return none, err
		}
		threads, err := r.threads(path, req.Subject.Number)
		if err != nil {
			return none, err
		}
		for _, t := range threads {
			all = append(all, t.Comments...)
		}
	case gp.SubjectIssue:
		r, item, err := p.workItem(req.Target, req.Subject.Number)
		if err != nil {
			return none, err
		}
		if all, err = r.workItemComments(item); err != nil {
			return none, err
		}
	default:
		return none, gp.Errorf(gp.CodeValidation, "subject kind must be issue or change_request")
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].CreatedAt.Before(all[j].CreatedAt) })
	items, next := slicePage(all, offset, listPerPage)
	return gp.CommentPage{Items: items, NextCursor: next}, nil
}

// An "issue" is an Azure Boards work item of the repository's project.

const commentsVersion = "7.1-preview.4"

type adoWorkItem struct {
	ID     int                        `json:"id"`
	Fields map[string]json.RawMessage `json:"fields"`
}

func (w adoWorkItem) str(name string) string {
	var s string
	_ = json.Unmarshal(w.Fields[name], &s)
	return s
}

func (w adoWorkItem) user(name string) string {
	var u hookUser
	_ = json.Unmarshal(w.Fields[name], &u)
	return u.login()
}

func (p *provider) workItem(t gp.Target, num string) (repoAPI, adoWorkItem, error) {
	var w adoWorkItem
	r, err := p.repoFor(t)
	if err != nil {
		return r, w, err
	}
	n, err := number(num)
	if err != nil {
		return r, w, err
	}
	// Proves the identity can see the repository the question is asked about.
	g, err := r.info()
	if err != nil {
		return r, w, err
	}
	if err := r.get(r.project()+"/_apis/wit/workitems/"+strconv.Itoa(n), &w); err != nil {
		return r, w, err
	}
	// Work item ids are unique in the organization, so one of another project
	// would otherwise be answered too.
	if w.ID == 0 || !strings.EqualFold(w.str("System.TeamProject"), g.Project.Name) {
		return r, w, gp.Errorf(gp.CodeNotFound, "work item %d is not in this project", n)
	}
	return r, w, nil
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)
var htmlBreakRe = regexp.MustCompile(`(?i)<br\s*/?>|</(?:div|p|li|h[1-6]|tr)>`)

// plainText strips the HTML work item fields are stored in.
func plainText(s string) string {
	s = htmlBreakRe.ReplaceAllString(s, "\n")
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

// GetIssue implements gp.Provider.
func (p *provider) GetIssue(_ context.Context, req gp.IssueRequest) (gp.Issue, error) {
	r, w, err := p.workItem(req.Target, req.Number)
	if err != nil {
		return gp.Issue{}, err
	}
	state := "open"
	switch w.str("System.State") {
	case "Closed", "Done", "Removed", "Completed":
		state = "closed"
	}
	issue := gp.Issue{
		Number: strconv.Itoa(w.ID), Title: w.str("System.Title"), Body: plainText(w.str("System.Description")), State: state,
		Author: w.user("System.CreatedBy"),
		URL:    "https://" + defaultHost + "/" + r.path.Org + "/" + url.PathEscape(r.path.Project) + "/_workitems/edit/" + strconv.Itoa(w.ID),
	}
	if a := w.user("System.AssignedTo"); a != "" {
		issue.Assignees = []string{a}
	}
	for _, tag := range strings.Split(w.str("System.Tags"), ";") {
		if tag = strings.TrimSpace(tag); tag != "" {
			issue.Labels = append(issue.Labels, tag)
		}
	}
	return issue, nil
}

func (r repoAPI) commentsPath(w adoWorkItem) string {
	return r.project() + "/_apis/wit/workItems/" + strconv.Itoa(w.ID) + "/comments"
}

func (r repoAPI) workItemComments(w adoWorkItem) ([]gp.Comment, error) {
	var out struct {
		Comments []struct {
			ID        int      `json:"id"`
			Text      string   `json:"text"`
			CreatedBy hookUser `json:"createdBy"`
			Created   string   `json:"createdDate"`
		} `json:"comments"`
	}
	if err := r.call(request{method: "GET", path: r.commentsPath(w) + "?$top=200", version: commentsVersion}, &out); err != nil {
		return nil, err
	}
	var res []gp.Comment
	for _, c := range out.Comments {
		kind := gp.ActorUser
		if strings.EqualFold(c.CreatedBy.ID, r.rec.UserID) {
			kind = gp.ActorBot
		}
		res = append(res, gp.Comment{ID: "wi." + strconv.Itoa(c.ID), Author: c.CreatedBy.login(), AuthorKind: kind,
			Body: plainText(c.Text), CreatedAt: parseTime(c.Created)})
	}
	return res, nil
}

// ── reviews ──────────────────────────────────────────────────────────────────

// Azure DevOps has no review object: a review is a reviewer's vote, and what
// they wrote is in the pull request's threads. So a listed review has no body.
// The vote itself carries no time or commit. Both are taken from the activity
// entry Azure DevOps adds for it ("Jo voted 10") and the pushes before it, and
// left empty when there is no such entry.

// voteTimes returns, per reviewer id and vote, when it was last cast.
func (r repoAPI) voteTimes(prPath string) (map[string]time.Time, error) {
	var out struct {
		Value []adoThread `json:"value"`
	}
	if err := r.get(prPath+"/threads", &out); err != nil {
		return nil, err
	}
	res := map[string]time.Time{}
	for _, t := range out.Value {
		for _, c := range t.Comments {
			m := votedRe.FindStringSubmatch(c.Content)
			if c.Type != "system" || m == nil {
				continue
			}
			key := strings.ToLower(c.Author.ID) + " " + m[1]
			if at := parseTime(c.Created); at.After(res[key]) {
				res[key] = at
			}
		}
	}
	return res, nil
}

var votedRe = regexp.MustCompile(`voted (-?[0-9]+)\.?$`)

type adoIteration struct {
	ID      int       `json:"id"`
	Created string    `json:"createdDate"`
	Source  adoCommit `json:"sourceRefCommit"`
}

// headAt is the source commit of the newest push made before t.
func headAt(iterations []adoIteration, t time.Time) string {
	sha, newest := "", time.Time{}
	for _, i := range iterations {
		at := parseTime(i.Created)
		if !at.IsZero() && !at.After(t) && !at.Before(newest) {
			sha, newest = i.Source.CommitID, at
		}
	}
	return sha
}

// ListReviews implements gp.ReviewLister.
func (p *provider) ListReviews(_ context.Context, req gp.PagedCRRequest) (gp.ReviewPage, error) {
	var none gp.ReviewPage
	r, path, err := p.prAPI(req.Target, req.Number)
	if err != nil {
		return none, err
	}
	offset, err := cursorOffset(req.Cursor)
	if err != nil {
		return none, err
	}
	x, err := r.pr(path)
	if err != nil {
		return none, err
	}
	var voters []hookUser
	for _, v := range x.Reviewers {
		// A group's vote repeats the vote of one of its members.
		if v.Vote != 0 && !v.IsContainer {
			voters = append(voters, v)
		}
	}
	if len(voters) == 0 {
		return gp.ReviewPage{Items: []gp.Review{}}, nil
	}
	times, err := r.voteTimes(path)
	if err != nil {
		return none, err
	}
	var iterations struct {
		Value []adoIteration `json:"value"`
	}
	if err := r.get(path+"/iterations", &iterations); err != nil {
		return none, err
	}
	var all []gp.Review
	for _, v := range voters {
		kind := gp.ActorUser
		if strings.EqualFold(v.ID, r.rec.UserID) || strings.Contains(v.DisplayName, "Build Service") {
			kind = gp.ActorBot
		}
		review := gp.Review{
			ID: v.ID, Author: v.login(), AuthorKind: kind, State: reviewState(v.Vote),
			URL:         webURL(r.path) + "/pullrequest/" + strconv.Itoa(x.ID),
			SubmittedAt: times[strings.ToLower(v.ID)+" "+strconv.Itoa(v.Vote)],
		}
		if !review.SubmittedAt.IsZero() {
			review.CommitSHA = headAt(iterations.Value, review.SubmittedAt)
		}
		all = append(all, review)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].SubmittedAt.Before(all[j].SubmittedAt) })
	items, next := slicePage(all, offset, listPerPage)
	return gp.ReviewPage{Items: items, NextCursor: next}, nil
}

// ── CI ───────────────────────────────────────────────────────────────────────

// commitOf resolves a ref (a commit id or a branch name) to a commit id.
func (r repoAPI) commitOf(ref string) (string, error) {
	if shaRe.MatchString(ref) {
		return ref, nil
	}
	b, err := r.branch(stripRef(ref))
	return b.ObjectID, err
}

type adoStatus struct {
	ID          int    `json:"id"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	Context     struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
}

// statusGenre marks the statuses Paca posts, so they are not read back as CI.
const statusGenre = "paca"

func (r repoAPI) commitStatuses(sha string) ([]adoStatus, error) {
	var out struct {
		Value []adoStatus `json:"value"`
	}
	err := r.get(r.base+"/commits/"+seg(sha)+"/statuses?latestOnly=true&top=1000", &out)
	return out.Value, err
}

// buildsOf returns the newest build of each pipeline for a commit. A token
// without the Build scope, or a project without Pipelines, has none.
func (r repoAPI) buildsOf(repoID, sha string) ([]adoBuild, error) {
	var out struct {
		Value []adoBuild `json:"value"`
	}
	path := r.project() + "/_apis/build/builds?repositoryId=" + url.QueryEscape(repoID) +
		"&repositoryType=TfsGit&queryOrder=queueTimeDescending&$top=200"
	if err := r.get(path, &out); err != nil {
		if isCode(err, gp.CodeForbidden, gp.CodeNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var res []adoBuild
	seen := map[int]bool{}
	for _, b := range out.Value {
		if strings.EqualFold(b.sha(), sha) && !seen[b.Definition.ID] {
			seen[b.Definition.ID] = true
			res = append(res, b)
		}
	}
	return res, nil
}

func buildState(b adoBuild) gp.CheckState {
	if b.Status != "completed" {
		return gp.CheckPending
	}
	switch b.Result {
	case "succeeded":
		return gp.CheckSuccess
	case "canceled":
		return gp.CheckCancelled
	}
	return gp.CheckFailure
}

func (r repoAPI) buildURL(id int) string {
	return "https://" + defaultHost + "/" + r.path.Org + "/" + url.PathEscape(r.path.Project) + "/_build/results?buildId=" + strconv.Itoa(id)
}

// GetChecks implements gp.Provider: pipeline builds and commit statuses.
func (p *provider) GetChecks(_ context.Context, req gp.ChecksRequest) ([]gp.Check, error) {
	if strings.TrimSpace(req.Ref) == "" {
		return nil, gp.Errorf(gp.CodeValidation, "ref is required")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return nil, err
	}
	g, err := r.info()
	if err != nil {
		return nil, err
	}
	sha, err := r.commitOf(req.Ref)
	if err != nil {
		return nil, err
	}
	builds, err := r.buildsOf(g.ID, sha)
	if err != nil {
		return nil, err
	}
	statuses, err := r.commitStatuses(sha)
	if err != nil {
		return nil, err
	}
	out := []gp.Check{}
	for _, b := range builds {
		out = append(out, gp.Check{ID: "build:" + strconv.Itoa(b.ID), Name: b.Definition.Name, State: buildState(b), URL: r.buildURL(b.ID), Summary: b.Result})
	}
	for _, s := range statuses {
		if s.Context.Genre == statusGenre || s.State == "notApplicable" {
			continue
		}
		state := gp.CheckPending
		switch s.State {
		case "succeeded":
			state = gp.CheckSuccess
		case "failed", "error":
			state = gp.CheckFailure
		}
		name := s.Context.Name
		if s.Context.Genre != "" {
			name = s.Context.Genre + "/" + name
		}
		out = append(out, gp.Check{ID: "status:" + sha + ":" + strconv.Itoa(s.ID), Name: name, State: state, URL: s.TargetURL, Summary: s.Description})
	}
	return out, nil
}

type timelineRecord struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Result string `json:"result"`
	Order  int    `json:"order"`
	Log    *struct {
		ID int `json:"id"`
	} `json:"log"`
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

const maxLogSteps = 10

// GetCheckLogs implements gp.Provider: the logs of a build's failed steps (of
// all steps when none failed). A commit status has no log, only its summary.
func (p *provider) GetCheckLogs(_ context.Context, req gp.CheckLogsRequest) (gp.Logs, error) {
	var none gp.Logs
	missing := gp.Errorf(gp.CodeNotFound, "check not found")
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	g, err := r.info()
	if err != nil {
		return none, err
	}
	if rest, ok := strings.CutPrefix(req.CheckID, "status:"); ok {
		sha, id, ok := strings.Cut(rest, ":")
		if !ok || !shaRe.MatchString(sha) {
			return none, missing
		}
		statuses, err := r.commitStatuses(sha)
		if err != nil {
			return none, err
		}
		for _, s := range statuses {
			if strconv.Itoa(s.ID) == id {
				text, cut := cutTail(strings.TrimSpace(s.Description+"\n"+s.TargetURL), req.TailBytes)
				return gp.Logs{Text: text, Truncated: cut}, nil
			}
		}
		return none, missing
	}
	id, ok := strings.CutPrefix(req.CheckID, "build:")
	n, err := strconv.Atoi(id)
	if !ok || err != nil || n <= 0 {
		return none, missing
	}
	base := r.project() + "/_apis/build/builds/" + strconv.Itoa(n)
	var b adoBuild
	if err := r.get(base, &b); err != nil {
		return none, err
	}
	if !strings.EqualFold(b.Repository.ID, g.ID) {
		return none, missing
	}
	var tl struct {
		Records []timelineRecord `json:"records"`
	}
	if err := r.get(base+"/timeline", &tl); err != nil {
		return none, err
	}
	sort.SliceStable(tl.Records, func(i, j int) bool { return tl.Records[i].Order < tl.Records[j].Order })
	var failed, all []timelineRecord
	for _, rec := range tl.Records {
		if rec.Log == nil || rec.Type != "Task" {
			continue
		}
		all = append(all, rec)
		if rec.Result == "failed" {
			failed = append(failed, rec)
		}
	}
	if len(failed) > 0 {
		all = failed
	}
	truncated := false
	if len(all) > maxLogSteps {
		all, truncated = all[len(all)-maxLogSteps:], true
	}
	var sb strings.Builder
	for _, rec := range all {
		text, err := r.do(request{method: "GET", path: base + "/logs/" + strconv.Itoa(rec.Log.ID), accept: "text/plain"})
		if err != nil {
			return none, err
		}
		sb.WriteString("== " + rec.Name + " ==\n" + ansiRe.ReplaceAllString(text, "") + "\n")
	}
	text, cut := cutTail(sb.String(), req.TailBytes)
	return gp.Logs{Text: text, Truncated: cut || truncated}, nil
}

// ── files and search ─────────────────────────────────────────────────────────

// GetFile implements gp.FileReader. Azure DevOps files are read as text, so a
// binary file is refused rather than returned damaged.
func (p *provider) GetFile(_ context.Context, req gp.FileRequest) (gp.File, error) {
	var none gp.File
	if strings.TrimSpace(req.Path) == "" {
		return none, gp.Errorf(gp.CodeValidation, "path is required")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	q := url.Values{"path": {"/" + relPath(req.Path)}, "includeContent": {"true"}, "$format": {"json"}}
	if ref := req.Ref; ref != "" {
		kind := "branch"
		if shaRe.MatchString(ref) {
			kind = "commit"
		}
		q.Set("versionDescriptor.version", stripRef(ref))
		q.Set("versionDescriptor.versionType", kind)
	}
	var out struct {
		ObjectID string `json:"objectId"`
		IsFolder bool   `json:"isFolder"`
		Content  string `json:"content"`
	}
	if err := r.get(r.base+"/items?"+q.Encode(), &out); err != nil {
		return none, err
	}
	if out.IsFolder {
		return none, gp.Errorf(gp.CodeNotFound, "%s is a directory", req.Path)
	}
	if isBinary(out.Content) {
		return none, gp.Errorf(gp.CodeValidation, "%s is a binary file", req.Path)
	}
	content, truncated := out.Content, false
	if req.MaxBytes > 0 && len(content) > req.MaxBytes {
		content, truncated = content[:req.MaxBytes], true
	}
	return gp.File{Path: relPath(req.Path), Content: []byte(content), SHA: out.ObjectID, Truncated: truncated}, nil
}

// SearchCode implements gp.CodeSearcher. Azure DevOps reports which files
// match, not the lines, and indexes the default branch.
func (p *provider) SearchCode(_ context.Context, req gp.CodeSearchRequest) (gp.CodeHits, error) {
	var none gp.CodeHits
	if strings.TrimSpace(req.Query) == "" {
		return none, gp.Errorf(gp.CodeValidation, "query is required")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	g, err := r.info()
	if err != nil {
		return none, err
	}
	var out struct {
		Results []struct {
			Path       string `json:"path"`
			Repository struct {
				ID string `json:"id"`
			} `json:"repository"`
		} `json:"results"`
	}
	body := map[string]any{
		"searchText": req.Query, "$skip": 0, "$top": listPerPage,
		"filters": map[string][]string{"Project": {g.Project.Name}, "Repository": {g.Name}},
	}
	if err := r.call(request{method: "POST", host: searchHost, path: r.project() + "/_apis/search/codesearchresults", body: body}, &out); err != nil {
		return none, err
	}
	hits := gp.CodeHits{Items: []gp.CodeHit{}}
	for _, h := range out.Results {
		if h.Repository.ID == "" || strings.EqualFold(h.Repository.ID, g.ID) {
			hits.Items = append(hits.Items, gp.CodeHit{Path: relPath(h.Path)})
		}
	}
	return hits, nil
}
