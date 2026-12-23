package main

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
	"github.com/Paca-AI/plugin-sdk-go/gitprovider/conformance"
)

var identityRef = gp.IdentityRef{ID: fakeIdentity, Handle: botAccount}

var appRepo = gp.RepoRef{Host: defaultHost, FullPath: "contoso/Web/app", ExternalID: appID, DefaultBranch: "main",
	CloneURL: "https://dev.azure.com/contoso/Web/_git/app"}

func basic(secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("paca:"+secret))
}

func hook(id, eventType string, resource obj, extra ...string) gp.WebhookRequest {
	payload := obj{"id": id, "eventType": eventType, "resource": resource}
	headers := map[string]string{"authorization": basic(fakeSecret)}
	if len(extra) > 0 {
		headers["x-paca-notification"] = extra[0]
	}
	if len(extra) > 1 {
		payload["message"] = obj{"text": extra[1]}
	}
	body, _ := json.Marshal(payload)
	return gp.WebhookRequest{Identity: identityRef, Method: "POST", Headers: headers, Body: body}
}

func prResource(change ...func(obj)) obj {
	pr := obj{
		"repository": repoJSON(appID, "app"), "pullRequestId": 1, "status": "active", "title": "Add greeting",
		"description": "please look @<" + botID + ">", "sourceRefName": "refs/heads/feature", "targetRefName": "refs/heads/main",
		"createdBy": person(aliceID, alice, "Alice"), "lastMergeSourceCommit": obj{"commitId": headSHA},
		"reviewers": []obj{{"id": botID, "uniqueName": botAccount, "displayName": "Paca Bot", "vote": 0}},
	}
	for _, c := range change {
		c(pr)
	}
	return pr
}

func commentResource(content, author, edited string) obj {
	id := aliceID
	if author == botAccount {
		id = botID
	}
	return obj{
		"comment": obj{"id": 2, "content": content, "commentType": "text", "author": person(id, author, author),
			"publishedDate": "2026-01-02T00:00:00Z", "lastContentUpdatedDate": edited,
			"_links": obj{"threads": obj{"href": "https://dev.azure.com/contoso/_apis/git/repositories/" + appID + "/pullRequests/1/threads/10"}}},
		"pullRequest": prResource(),
	}
}

func buildResource(result string) obj {
	return obj{"id": 55, "status": "completed", "result": result, "sourceBranch": "refs/pull/1/merge", "sourceVersion": mainSHA,
		"triggerInfo": obj{"pr.sourceSha": headSHA, "pr.sourceBranch": "refs/heads/feature"},
		"definition":  obj{"id": 3, "name": "CI"}, "project": obj{"id": projectID, "name": "Web"},
		"repository":   obj{"id": appID, "name": "app", "type": "TfsGit"},
		"requestedFor": person(aliceID, alice, "Alice")}
}

func want(kind gp.EventKind, action string, via ...gp.AddressVia) conformance.Want {
	return conformance.Want{Kind: kind, Action: action, RepoPath: "contoso/Web/app", SubjectKind: gp.SubjectChangeRequest,
		SubjectNumber: "1", ActorLogin: alice, ActorKind: gp.ActorUser, Addressed: via}
}

func webhookCases() []conformance.WebhookCase {
	review := want(gp.EventReview, "submitted")
	review.ReviewState, review.ReviewCommitSHA = "changes_requested", headSHA
	push := want(gp.EventPush, "pushed")
	push.SubjectKind, push.SubjectNumber = "", ""
	check := want(gp.EventCheck, "completed")
	check.CheckConclusion = "failure"
	return []conformance.WebhookCase{
		{Name: "pull request opened", Request: hook("e1", "git.pullrequest.created", prResource()), Want: []conformance.Want{
			want(gp.EventChangeRequest, "opened", gp.ViaMention), want(gp.EventReviewRequest, "requested", gp.ViaReviewRequest)}},
		{Name: "source branch updated", Request: hook("e2", "git.pullrequest.updated", prResource(), "PushNotification"),
			Want: []conformance.Want{want(gp.EventChangeRequest, "synchronized")}},
		{Name: "review requested", Request: hook("e3", "git.pullrequest.updated", prResource(), "ReviewersUpdateNotification"),
			Want: []conformance.Want{want(gp.EventReviewRequest, "requested", gp.ViaReviewRequest)}},
		{Name: "vote", Request: hook("e4", "git.pullrequest.updated", prResource(func(p obj) {
			p["reviewers"] = []obj{{"id": aliceID, "uniqueName": alice, "displayName": "Alice", "vote": -10}}
		}), "ReviewerVoteNotification", "Alice rejected pull request 1"), Want: []conformance.Want{review}},
		{Name: "merged", Request: hook("e5", "git.pullrequest.updated", prResource(func(p obj) {
			p["status"], p["closedBy"] = "completed", person(aliceID, alice, "Alice")
		}), "StatusUpdateNotification"), Want: []conformance.Want{want(gp.EventChangeRequest, "merged")}},
		{Name: "comment with mention", Request: hook("e6", "ms.vss-code.git-pullrequest-comment-event",
			commentResource("@<"+botID+"> fix this", alice, "2026-01-02T00:00:00Z")),
			Want: []conformance.Want{want(gp.EventComment, "created", gp.ViaMention)}},
		{Name: "push", Request: hook("e7", "git.push", obj{
			"refUpdates": []obj{{"name": "refs/heads/feature", "oldObjectId": mainSHA, "newObjectId": headSHA}, {"name": "refs/tags/v1", "newObjectId": headSHA}},
			"repository": repoJSON(appID, "app"), "pushedBy": person(aliceID, alice, "Alice")}), Want: []conformance.Want{push}},
		{Name: "build failed", Request: hook("e8", "build.complete", buildResource("failed")), Want: []conformance.Want{check}},
		{Name: "merge attempt is dropped", Request: hook("e9", "git.pullrequest.merged", prResource())},
		{Name: "work item is dropped", Request: hook("e10", "workitem.commented", obj{"id": 7})},
	}
}

func TestConformance(t *testing.T) {
	bad := hook("e0", "git.pullrequest.created", prResource())
	bad.Headers = map[string]string{"authorization": basic("wrong")}
	f := conformance.Fixtures{
		Identity:          identityRef,
		Repo:              appRepo,
		InvisibleRepo:     gp.RepoRef{Host: defaultHost, FullPath: "contoso/Web/secret"},
		RepoURL:           "https://contoso@dev.azure.com/contoso/Web/_git/app",
		Candidates:        []gp.IdentityRef{identityRef},
		ExpectedRepoPaths: []string{"contoso/Web/app", "contoso/Web/lib"},
		ChangeRequest:     "1", MissingCR: "999",
		ChangedFiles: []string{"src/app.go", "README.md"},
		HeadSHA:      headSHA, FailingCheckID: "build:55", IssueNumber: "7", ThreadID: "10",
		Actors:       map[string]gp.Permission{alice: gp.PermissionWrite, carol: gp.PermissionRead},
		Webhooks:     webhookCases(),
		BadSignature: bad,
		Secrets:      []string{fakeToken, fakeReadToken, fakeSecret},
		SetupHost:    defaultHost, SetupCompleteParams: map[string]string{"organization": fakeOrg, "token": fakeToken},
		MutationsAllowed: true, NewBranchHead: "new-feature", BaseBranch: "main",
		SearchQuery: "hello", Reviewer: alice,
	}
	f.File.Ref, f.File.Path = "main", "README.md"
	conformance.Run(t, conformance.Harness{
		New: func(t *testing.T) gp.Provider {
			newFake(t)
			return newProvider(newMemStore())
		},
		Fixtures: f,
	})
}
