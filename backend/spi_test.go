package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

var bg = context.Background()

func setup(t *testing.T) (*fakeADO, *provider, gp.Target) {
	f := newFake(t)
	return f, newProvider(newMemStore()), gp.Target{Identity: identityRef, Repo: appRepo}
}

func TestEnsureAndRemoveWebhook(t *testing.T) {
	f, p, tg := setup(t)
	const hookURL = "https://paca.test/git/webhooks/k"
	app, err := p.EnsureWebhook(bg, gp.EnsureWebhookRequest{Target: tg, URL: hookURL})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.hooks) != 8 || len(strings.Split(app.ID, ",")) != 7 {
		t.Fatalf("hooks=%d ref=%q, want 7 repository hooks and 1 build hook", len(f.hooks), app.ID)
	}
	notifications := map[string]bool{}
	for _, h := range f.hooks {
		in := h["consumerInputs"].(map[string]any)
		if in["basicAuthPassword"] != fakeSecret || in["url"] != hookURL {
			t.Errorf("hook inputs: %v", in)
		}
		pub := h["publisherInputs"].(map[string]any)
		if n, _ := pub["notificationType"].(string); n != "" {
			notifications[n] = true
			if in["httpHeaders"] != notificationHeader+":"+n {
				t.Errorf("header for %s: %v", n, in["httpHeaders"])
			}
		}
		if (h["eventType"] == "build.complete") != (pub["repository"] == nil) {
			t.Errorf("only the build hook is project-wide: %v %v", h["eventType"], pub)
		}
	}
	if len(notifications) != 4 {
		t.Errorf("notification types: %v", notifications)
	}

	lib := tg
	lib.Repo = gp.RepoRef{Host: defaultHost, FullPath: "contoso/Web/lib", ExternalID: libID}
	libRef, err := p.EnsureWebhook(bg, gp.EnsureWebhookRequest{Target: lib, URL: hookURL})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.hooks) != 15 {
		t.Fatalf("hooks=%d, want the build hook shared", len(f.hooks))
	}
	if _, err := p.RemoveWebhook(bg, gp.RemoveWebhookRequest{Target: tg, Webhook: app}); err != nil {
		t.Fatal(err)
	}
	if len(f.hooks) != 8 {
		t.Fatalf("hooks=%d, the build hook must stay while lib is linked", len(f.hooks))
	}
	if _, err := p.RemoveWebhook(bg, gp.RemoveWebhookRequest{Target: lib, Webhook: libRef}); err != nil {
		t.Fatal(err)
	}
	if len(f.hooks) != 0 {
		t.Fatalf("hooks=%d, want none", len(f.hooks))
	}
}

func TestWebhookNeedsHTTPS(t *testing.T) {
	_, p, tg := setup(t)
	_, err := p.EnsureWebhook(bg, gp.EnsureWebhookRequest{Target: tg, URL: "http://paca.test/hook"})
	if !isCode(err, gp.CodeValidation) {
		t.Fatalf("err = %v", err)
	}
}

func TestWebhookRejectsMissingOrBearerCredentials(t *testing.T) {
	_, p, _ := setup(t)
	for _, header := range []string{"", "Bearer " + fakeSecret, "Basic !!!", basic("")} {
		req := hook("x", "git.push", obj{})
		req.Headers = map[string]string{"authorization": header}
		if _, err := p.VerifyAndParseWebhook(bg, req); !isCode(err, gp.CodeInvalidSignature) {
			t.Errorf("%q: %v", header, err)
		}
	}
}

func TestWebhookEvents(t *testing.T) {
	_, p, _ := setup(t)
	parse := func(req gp.WebhookRequest) []gp.Event {
		t.Helper()
		evs, err := p.VerifyAndParseWebhook(bg, req)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}

	ev := parse(hook("c1", "ms.vss-code.git-pullrequest-comment-event",
		commentResource("@<"+strings.ToUpper(botID)+"> go", alice, "2026-01-02T00:00:00Z")))[0]
	if ev.Text != "@"+botAccount+" go" || ev.Location.CommentID != "10.2" || ev.Location.ThreadID != "10" {
		t.Errorf("comment: %q %+v", ev.Text, ev.Location)
	}
	if ev.Subject.URL != "https://dev.azure.com/contoso/Web/_git/app/pullrequest/1" {
		t.Errorf("url %q", ev.Subject.URL)
	}

	ev = parse(hook("c2", "ms.vss-code.git-pullrequest-comment-event", commentResource("mail x@"+botAccount, alice, "")))[0]
	if len(ev.Addressed) != 0 {
		t.Errorf("an address inside a word is not a mention: %+v", ev.Addressed)
	}
	ev = parse(hook("c3", "ms.vss-code.git-pullrequest-comment-event", commentResource("@"+botAccount+" hi", alice, "2026-01-05T00:00:00Z")))[0]
	if ev.Action != "edited" || len(ev.Addressed) != 0 {
		t.Errorf("an edit addresses nobody: %q %+v", ev.Action, ev.Addressed)
	}
	ev = parse(hook("c4", "ms.vss-code.git-pullrequest-comment-event", commentResource("done", botAccount, "")))[0]
	if ev.Actor.Kind != gp.ActorBot {
		t.Errorf("own comment: %q", ev.Actor.Kind)
	}

	// A repeated reviewer-list change is the same review request.
	a := parse(hook("r1", "git.pullrequest.updated", prResource(), "ReviewersUpdateNotification"))
	b := parse(hook("r2", "git.pullrequest.updated", prResource(), "ReviewersUpdateNotification"))
	if a[0].ID != b[0].ID {
		t.Errorf("review request ids differ: %q %q", a[0].ID, b[0].ID)
	}

	// With several votes and no name in the summary the voter is unknown.
	two := prResource(func(pr obj) {
		pr["reviewers"] = []obj{{"id": aliceID, "displayName": "Alice", "vote": 10}, {"id": carolID, "displayName": "Carol", "vote": -5}}
	})
	if got := parse(hook("v1", "git.pullrequest.updated", two, "ReviewerVoteNotification")); len(got) != 0 {
		t.Errorf("guessed a voter: %+v", got)
	}

	// A hook without the notification header still reports closing and merging.
	got := parse(hook("h1", "git.pullrequest.updated", prResource(func(pr obj) { pr["status"] = "abandoned" })))
	if got[0].Action != "closed" {
		t.Errorf("action %q", got[0].Action)
	}

	fork := prResource(func(pr obj) {
		pr["forkSource"] = obj{"name": "refs/heads/feature", "repository": repoJSON(libID, "lib")}
	})
	got = parse(hook("f1", "git.pullrequest.created", fork))
	if h := got[0].Subject.Head; !h.FromFork || h.Repo != "contoso/Web/lib" {
		t.Errorf("fork head: %+v", h)
	}
}

func TestParseRepoInput(t *testing.T) {
	for in, want := range map[string]string{
		"contoso/Web/app": "contoso/Web/app",
		"https://dev.azure.com/contoso/Web/_git/app":                      "contoso/Web/app",
		"https://contoso@dev.azure.com/contoso/My%20Web/_git/My%20App":    "contoso/My Web/My App",
		"https://dev.azure.com/contoso/Web/_git/app/pullrequest/4":        "contoso/Web/app",
		"https://dev.azure.com/contoso/_git/app":                          "contoso/app/app",
		"https://contoso.visualstudio.com/Web/_git/app":                   "contoso/Web/app",
		"https://contoso.visualstudio.com/DefaultCollection/Web/_git/app": "contoso/Web/app",
		"git@ssh.dev.azure.com:v3/contoso/My%20Web/app":                   "contoso/My Web/app",
		"ssh://git@ssh.dev.azure.com/v3/contoso/Web/app":                  "contoso/Web/app",
	} {
		got, err := parseRepoInput(in)
		if err != nil || got.String() != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "contoso/app", "a/b/c/d", "https://github.com/a/b", "https://dev.azure.com/contoso/Web/_git", "contoso/../app"} {
		if _, err := parseRepoInput(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestCloneURL(t *testing.T) {
	if got := cloneURL(repoPath{"c", "Web", "app"}, projectID, appID); got != "https://dev.azure.com/c/Web/_git/app" {
		t.Error(got)
	}
	if got, want := cloneURL(repoPath{"c", "My Web", "app"}, projectID, appID), "https://dev.azure.com/c/"+projectID+"/_git/"+appID; got != want {
		t.Error(got)
	}
}

// git itself must apply the computed diff: that is what proves it is one.
func TestHunksApply(t *testing.T) {
	long := strings.Repeat("same\n", 20)
	cases := [][2]string{
		{"a\nb\nc\n", "a\nB\nc\n"},
		{"one\n" + long + "two\n", "ONE\n" + long + "TWO\nthree\n"},
		{"x\ny", "x\ny\n"},
		{"x\ny\n", "x\ny"},
		{"", "new\nfile\n"},
		{"gone\n", ""},
		{"a\nb\nc\nd\ne\nf\ng\nh\n", "h\na\nc\nb\ne\nd\ng\n"},
		{strings.Repeat("o\n", 2000), strings.Repeat("n\n", 2000)},
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for i, c := range cases {
		dir := t.TempDir()
		file := filepath.Join(dir, "f")
		if err := os.WriteFile(file, []byte(c[0]), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "apply", "--whitespace=nowarn", "-")
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader("--- a/f\n+++ b/f\n" + hunks(c[0], c[1]))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("case %d: %v: %s\n%s", i, err, out, hunks(c[0], c[1]))
		}
		got, err := os.ReadFile(file)
		if err != nil || string(got) != c[1] {
			t.Errorf("case %d: applied to %q, want %q (%v)", i, got, c[1], err)
		}
	}
}

func TestDiffAndChecks(t *testing.T) {
	_, p, tg := setup(t)
	d, err := p.GetDiff(bg, gp.DiffRequest{Target: tg, Number: "1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"diff --git a/src/app.go b/src/app.go", "-func hi() {}", "+func hello() {}", "--- /dev/null\n+++ b/README.md", "+# App"} {
		if !strings.Contains(d.Text, want) {
			t.Errorf("diff lacks %q:\n%s", want, d.Text)
		}
	}
	threads, err := p.ListThreads(bg, gp.PagedCRRequest{Target: tg, Number: "1"})
	if err != nil || len(threads.Items) != 1 || threads.Items[0].Path != "src/app.go" || threads.Items[0].Line != 2 {
		t.Errorf("system threads must be left out: %+v %v", threads, err)
	}
	checks, err := p.GetChecks(bg, gp.ChecksRequest{Target: tg, Ref: "feature"})
	if err != nil || len(checks) != 2 || checks[0].ID != "build:55" || checks[1].Name != "ci/lint" {
		t.Errorf("Paca's own status must be left out: %+v %v", checks, err)
	}
	logs, err := p.GetCheckLogs(bg, gp.CheckLogsRequest{Target: tg, CheckID: "build:55"})
	if err != nil || !strings.Contains(logs.Text, "== Test ==\nFAIL") || strings.Contains(logs.Text, "Checkout") {
		t.Errorf("logs: %q %v", logs.Text, err)
	}
}

func TestProtectionPermissionAndIssue(t *testing.T) {
	_, p, tg := setup(t)
	prot, err := p.GetBranchProtection(bg, gp.BranchProtectionRequest{Target: tg, Branch: "main"})
	if err != nil || prot != (gp.BranchProtection{Protected: true, RequiresReview: true}) {
		t.Errorf("optional policies do not count: %+v %v", prot, err)
	}
	for bits, want := range map[int]gp.Permission{
		0: gp.PermissionNone, 4: gp.PermissionNone, 2: gp.PermissionRead, 2 | 16384: gp.PermissionTriage,
		2 | 4: gp.PermissionWrite, 2 | 4 | 2048: gp.PermissionMaintain, 2 | 8192: gp.PermissionAdmin,
	} {
		if got := permissionOf(bits); got != want {
			t.Errorf("permissionOf(%d) = %s, want %s", bits, got, want)
		}
	}
	issue, err := p.GetIssue(bg, gp.IssueRequest{Target: tg, Number: "7"})
	if err != nil || issue.Body != "It breaks" || issue.State != "open" || len(issue.Labels) != 2 {
		t.Errorf("issue: %+v %v", issue, err)
	}
}

func TestMergeAndReviewBodies(t *testing.T) {
	f, p, tg := setup(t)
	if _, err := p.SubmitReview(bg, gp.SubmitReviewRequest{Target: tg, Number: "1", Verdict: gp.VerdictRequestChanges, Summary: "no",
		Comments: []gp.InlineComment{{Path: "src/app.go", Line: 3, Body: "why"}}}); err != nil {
		t.Fatal(err)
	}
	if body := f.bodies["PUT /Web/_apis/git/repositories/"+appID+"/pullRequests/1/reviewers/"+botID]; !strings.Contains(body, `"vote":-5`) {
		t.Errorf("vote body %q", body)
	}
	if _, err := p.MergeChangeRequest(bg, gp.MergeRequest{Target: tg, Number: "1", ExpectedHeadSHA: headSHA, Method: "squash"}); err != nil {
		t.Fatal(err)
	}
	body := f.bodies["PATCH /Web/_apis/git/repositories/"+appID+"/pullRequests/1"]
	for _, want := range []string{`"status":"completed"`, `"mergeStrategy":"squash"`, `"commitId":"` + headSHA} {
		if !strings.Contains(body, want) {
			t.Errorf("merge body lacks %s: %s", want, body)
		}
	}
}

func TestRejectedTokenAndOtherOrganization(t *testing.T) {
	_, p, tg := setup(t)
	bad := p.store.(*memStore)
	rec := seeded()
	rec.Token = "expired"
	bad.identities[fakeIdentity] = rec
	// The fake answers a sign-in page with status 203, as Azure DevOps can.
	if _, err := p.MintCredential(bg, gp.MintRequest{Target: tg, Access: gp.AccessRead}); !isCode(err, gp.CodeForbidden) {
		t.Errorf("expired token: %v", err)
	}
	_, err := p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: "fabrikam/Web/app", Candidates: []gp.IdentityRef{identityRef}})
	if !isCode(err, gp.CodeForbidden) || !strings.Contains(err.Error(), "fabrikam") {
		t.Errorf("other organization: %v", err)
	}
}

func TestReadToken(t *testing.T) {
	_, p, tg := setup(t)
	rec := seeded()
	rec.ReadToken = fakeReadToken
	p.store.(*memStore).identities[fakeIdentity] = rec
	read, err := p.MintCredential(bg, gp.MintRequest{Target: tg, Access: gp.AccessRead})
	if err != nil || read.Secret != fakeReadToken {
		t.Errorf("read: %v", err)
	}
	write, err := p.MintCredential(bg, gp.MintRequest{Target: tg, Access: gp.AccessWrite})
	if err != nil || write.Secret != fakeToken {
		t.Errorf("write: %v", err)
	}
}

func TestVoteStates(t *testing.T) {
	_, p, _ := setup(t)
	for vote, want := range map[int]string{10: "approved", 5: "approved", -5: "changes_requested", -10: "changes_requested", 0: "dismissed"} {
		pr := prResource(func(pr obj) {
			pr["reviewers"] = []obj{{"id": aliceID, "uniqueName": alice, "displayName": "Alice", "vote": vote}}
		})
		evs, err := p.VerifyAndParseWebhook(bg, hook("s", "git.pullrequest.updated", pr, "ReviewerVoteNotification", "Alice updated pull request 1"))
		if err != nil || len(evs) != 1 || evs[0].ReviewState != want || evs[0].ReviewCommitSHA != headSHA {
			t.Errorf("vote %d: %+v %v, want %s", vote, evs, err, want)
		}
	}
}

func TestListReviews(t *testing.T) {
	f, p, tg := setup(t)
	first := strings.Repeat("d", 40)
	f.iterations = []obj{
		{"id": 1, "createdDate": "2026-01-01T00:00:00Z", "sourceRefCommit": obj{"commitId": first}},
		{"id": 2, "createdDate": "2026-01-03T00:00:00Z", "sourceRefCommit": obj{"commitId": headSHA}},
	}
	f.prs[1]["reviewers"] = []obj{
		{"id": aliceID, "uniqueName": alice, "displayName": "Alice", "vote": 10},
		{"id": carolID, "uniqueName": carol, "displayName": "Carol", "vote": -5},
		{"id": botID, "uniqueName": botAccount, "displayName": "Paca Bot", "vote": 0},
		{"id": "group", "displayName": "Team", "vote": 10, "isContainer": true},
	}
	f.threads[1] = append(f.threads[1], obj{"id": 20, "comments": []obj{{"id": 1, "commentType": "system",
		"content": "Alice voted 10", "author": person(aliceID, alice, "Alice"), "publishedDate": "2026-01-02T00:00:00Z"}}})
	page, err := p.ListReviews(bg, gp.PagedCRRequest{Target: tg, Number: "1"})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("%+v %v", page, err)
	}
	// Carol has no activity entry: neither time nor commit is made up.
	if c := page.Items[0]; c.Author != carol || c.State != "changes_requested" || c.CommitSHA != "" || !c.SubmittedAt.IsZero() {
		t.Errorf("carol: %+v", c)
	}
	if a := page.Items[1]; a.Author != alice || a.State != "approved" || a.CommitSHA != first {
		t.Errorf("alice approved before the second push: %+v", a)
	}
	_, err = p.ListReviews(bg, gp.PagedCRRequest{Target: tg, Number: "999"})
	if !isCode(err, gp.CodeNotFound) {
		t.Errorf("missing pull request: %v", err)
	}
}
