package main

// A fake Azure DevOps Services organization behind the plugin's fetch hook. It
// follows the documented request and response shapes; it is not Azure DevOps.

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	plugin "github.com/Paca-AI/plugin-sdk-go"
)

const (
	fakeOrg       = "contoso"
	fakeToken     = "pat-secret-token-value"
	fakeReadToken = "pat-secret-read-value"
	fakeSecret    = "hook-secret-0123456789abcdef"
	fakeIdentity  = "11111111-0000-0000-0000-000000000001"
	botID         = "b0000000-0000-0000-0000-00000000000b"
	botAccount    = "paca-bot@contoso.com"
	aliceID       = "a0000000-0000-0000-0000-00000000000a"
	alice         = "alice@contoso.com"
	carolID       = "c0000000-0000-0000-0000-00000000000c"
	carol         = "carol@contoso.com"
	projectID     = "22222222-0000-0000-0000-000000000002"
	appID         = "33333333-0000-0000-0000-000000000003"
	libID         = "44444444-0000-0000-0000-000000000004"
)

var (
	mainSHA = strings.Repeat("a", 40)
	headSHA = strings.Repeat("b", 40)
)

type obj = map[string]any

type fakeADO struct {
	mu       sync.Mutex
	branches map[string]string
	prs      map[int]obj
	threads  map[int][]obj
	hooks    map[string]obj
	// iterations are the pushes of every pull request.
	iterations []obj
	seq        int
	// calls records "METHOD path" of every request, bodies the request bodies.
	calls  []string
	bodies map[string]string
}

func person(id, account, name string) obj {
	return obj{"id": id, "uniqueName": account, "displayName": name}
}

func newFake(t *testing.T) *fakeADO {
	f := &fakeADO{
		branches: map[string]string{"main": mainSHA, "feature": headSHA, "new-feature": headSHA, "draft-branch": headSHA, "idem-branch": headSHA},
		prs:      map[int]obj{}, threads: map[int][]obj{}, hooks: map[string]obj{}, bodies: map[string]string{}, seq: 100,
	}
	f.prs[1] = f.newPR(1, "Add greeting", "feature", "main", false)
	f.threads[1] = []obj{
		{"id": 10, "status": "active", "threadContext": obj{"filePath": "/src/app.go", "rightFileStart": obj{"line": 2, "offset": 1}},
			"comments": []obj{{"id": 1, "content": "rename this", "commentType": "text", "author": person(aliceID, alice, "Alice"), "publishedDate": "2026-01-02T03:04:05Z"}}},
		{"id": 11, "comments": []obj{{"id": 1, "content": "Alice voted 10", "commentType": "system", "author": person(aliceID, alice, "Alice")}}},
	}
	old := fetch
	fetch = f.fetch
	t.Cleanup(func() { fetch = old })
	return f
}

func (f *fakeADO) newPR(id int, title, head, base string, draft bool) obj {
	return obj{
		"pullRequestId": id, "title": title, "description": "body", "status": "active", "isDraft": draft,
		"sourceRefName": "refs/heads/" + head, "targetRefName": "refs/heads/" + base,
		"createdBy": person(aliceID, alice, "Alice"), "creationDate": "2026-01-01T00:00:00Z",
		"lastMergeSourceCommit": obj{"commitId": headSHA}, "labels": []obj{}, "reviewers": []obj{},
	}
}

func repoJSON(id, name string) obj {
	return obj{"id": id, "name": name, "defaultBranch": "refs/heads/main",
		"project": obj{"id": projectID, "name": "Web", "visibility": "private"}}
}

func reply(status int, v any) (*plugin.FetchResponse, error) {
	body, ok := v.(string)
	if !ok {
		b, _ := json.Marshal(v)
		body = string(b)
	}
	return &plugin.FetchResponse{Status: status, Body: body, Headers: map[string]string{}}, nil
}

func missing() (*plugin.FetchResponse, error) {
	return reply(404, obj{"message": "TF401174: does not exist", "typeKey": "NotFoundException"})
}

func list(v []obj) obj { return obj{"count": len(v), "value": v} }

func (f *fakeADO) fetch(method, raw string, headers map[string]string, body string) (*plugin.FetchResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	auth, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(headers["Authorization"], "Basic "))
	if string(auth) != ":"+fakeToken {
		return reply(203, "<html>Sign in</html>")
	}
	if u.Query().Get("api-version") == "" {
		return reply(400, obj{"message": "api-version is required"})
	}
	path, ok := strings.CutPrefix(u.Path, "/"+fakeOrg)
	if !ok {
		return missing()
	}
	f.calls = append(f.calls, method+" "+path)
	f.bodies[method+" "+path] = body
	q := u.Query()
	var in obj
	_ = json.Unmarshal([]byte(body), &in)
	seg := strings.Split(strings.Trim(path, "/"), "/")

	switch {
	case u.Host == "vssps.dev.azure.com":
		ids := map[string]obj{alice: {"id": aliceID}, carol: {"id": carolID}, botAccount: {"id": botID}}
		login := q.Get("filterValue")
		found := []obj{}
		if i, ok := ids[login]; ok {
			i["descriptor"] = "user;" + login
			i["memberOf"] = []string{"group;readers"}
			i["properties"] = obj{"Account": obj{"$value": login}}
			found = append(found, i)
		}
		return reply(200, list(found))
	case u.Host == "almsearch.dev.azure.com":
		return reply(200, obj{"count": 1, "results": []obj{{"path": "/src/app.go", "repository": obj{"id": appID}}}})
	case path == "/_apis/connectionData":
		return reply(200, obj{"authenticatedUser": obj{"id": botID, "providerDisplayName": "Paca Bot",
			"properties": obj{"Account": obj{"$type": "System.String", "$value": botAccount}}}})
	case strings.HasPrefix(path, "/_apis/accesscontrollists/"):
		aces := obj{}
		if q.Get("token") == "repoV2/"+projectID+"/" {
			return reply(200, list(nil))
		}
		if q.Get("token") == "repoV2/"+projectID {
			descriptors := q.Get("descriptors")
			if strings.Contains(descriptors, "group;readers") {
				aces["group;readers"] = obj{"allow": 2, "deny": 0}
			}
			if strings.Contains(descriptors, "user;"+alice) {
				aces["user;"+alice] = obj{"allow": 4 | 16384, "deny": 0}
			}
		}
		return reply(200, list([]obj{{"token": q.Get("token"), "acesDictionary": aces}}))
	case strings.HasPrefix(path, "/_apis/hooks/subscriptions"):
		return f.serveHooks(method, seg, in)
	case path == "/_apis/git/repositories":
		disabled := repoJSON("55555555-0000-0000-0000-000000000005", "old")
		disabled["isDisabled"] = true
		return reply(200, list([]obj{repoJSON(appID, "app"), repoJSON(libID, "lib"), disabled}))
	case strings.HasPrefix(path, "/_apis/git/repositories/"):
		return f.repository(seg[len(seg)-1])
	}
	if len(seg) < 3 || seg[0] != "Web" || seg[1] != "_apis" {
		return missing()
	}
	switch seg[2] {
	case "git":
		if seg[3] == "policy" {
			return reply(200, list([]obj{
				{"isEnabled": true, "isBlocking": true, "type": obj{"id": policyMinReviewers}},
				{"isEnabled": true, "isBlocking": false, "type": obj{"id": policyBuild}},
			}))
		}
		if len(seg) < 5 || (seg[4] != "app" && seg[4] != appID && seg[4] != "lib" && seg[4] != libID) {
			return missing()
		}
		if len(seg) == 5 {
			return f.repository(seg[4])
		}
		return f.git(method, seg[5:], q, in)
	case "wit":
		if seg[3] == "workitems" {
			if seg[4] != "7" {
				return missing()
			}
			return reply(200, obj{"id": 7, "fields": obj{"System.Title": "Bug", "System.State": "Active", "System.TeamProject": "Web",
				"System.Description": "<div>It <b>breaks</b></div>", "System.Tags": "ui; urgent", "System.CreatedBy": person(aliceID, alice, "Alice")}})
		}
		if method == "POST" {
			return reply(200, obj{"id": 90})
		}
		return reply(200, obj{"comments": []obj{{"id": 5, "text": "<p>seen</p>", "createdBy": person(aliceID, alice, "Alice"), "createdDate": "2026-01-03T00:00:00Z"}}})
	case "search":
		return reply(200, obj{})
	case "build":
		build := obj{"id": 55, "status": "completed", "result": "failed", "sourceVersion": mainSHA, "triggerInfo": obj{"pr.sourceSha": headSHA},
			"definition": obj{"id": 3, "name": "CI"}, "repository": obj{"id": appID, "type": "TfsGit"}}
		switch {
		case len(seg) == 4:
			return reply(200, list([]obj{build}))
		case seg[4] != "55":
			return missing()
		case len(seg) == 5:
			return reply(200, build)
		case seg[5] == "timeline":
			return reply(200, obj{"records": []obj{
				{"name": "Checkout", "type": "Task", "result": "succeeded", "order": 1, "log": obj{"id": 1}},
				{"name": "Test", "type": "Task", "result": "failed", "order": 2, "log": obj{"id": 2}},
			}})
		}
		return reply(200, "\x1b[31mFAIL\x1b[0m greeting_test.go: log "+seg[6]+"\n")
	}
	return missing()
}

func (f *fakeADO) repository(id string) (*plugin.FetchResponse, error) {
	switch id {
	case "app", appID:
		return reply(200, repoJSON(appID, "app"))
	case "lib", libID:
		return reply(200, repoJSON(libID, "lib"))
	}
	return missing()
}

func (f *fakeADO) git(method string, seg []string, q url.Values, in obj) (*plugin.FetchResponse, error) {
	switch seg[0] {
	case "refs":
		if method == "POST" {
			var updates []obj
			_ = json.Unmarshal([]byte(f.lastBody()), &updates)
			name := stripRef(updates[0]["name"].(string))
			f.branches[name] = updates[0]["newObjectId"].(string)
			return reply(200, list([]obj{{"success": true, "updateStatus": "succeeded"}}))
		}
		out := []obj{}
		for name, sha := range f.branches {
			if strings.HasPrefix("heads/"+name, q.Get("filter")) {
				out = append(out, obj{"name": "refs/heads/" + name, "objectId": sha})
			}
		}
		return reply(200, list(out))
	case "blobs":
		return reply(200, map[string]string{
			"old-app": "package app\n\nfunc hi() {}\n", "new-app": "package app\n\nfunc hello() {}\n",
			"new-readme": "# App\n",
		}[seg[1]])
	case "items":
		if q.Get("path") != "/README.md" {
			return missing()
		}
		return reply(200, obj{"objectId": "new-readme", "content": "# App\nhello\n"})
	case "commits":
		if method == "POST" {
			return reply(201, obj{"id": 2})
		}
		return reply(200, list([]obj{
			{"id": 1, "state": "succeeded", "context": obj{"name": "lint", "genre": "ci"}},
			{"id": 2, "state": "pending", "context": obj{"name": "Paca / dev", "genre": "paca"}},
		}))
	case "pullRequests":
		return f.pullRequests(method, seg[1:], q, in)
	}
	return missing()
}

func (f *fakeADO) lastBody() string { return f.bodies[f.calls[len(f.calls)-1]] }

func (f *fakeADO) pullRequests(method string, seg []string, q url.Values, in obj) (*plugin.FetchResponse, error) {
	if len(seg) == 0 {
		source := in["sourceRefName"].(string)
		for _, pr := range f.prs {
			if pr["sourceRefName"] == source && pr["status"] == "active" {
				return reply(409, obj{"message": "TF401179: An active pull request already exists", "typeKey": "GitPullRequestExistsException"})
			}
		}
		f.seq++
		pr := f.newPR(f.seq, in["title"].(string), stripRef(source), stripRef(in["targetRefName"].(string)), in["isDraft"] == true)
		f.prs[f.seq] = pr
		return reply(201, pr)
	}
	id, _ := strconv.Atoi(seg[0])
	pr, ok := f.prs[id]
	if !ok {
		return missing()
	}
	if len(seg) == 1 {
		if method == "PATCH" {
			for k, v := range in {
				pr[k] = v
			}
			pr["lastMergeSourceCommit"] = obj{"commitId": headSHA}
			if in["status"] == "completed" {
				pr["lastMergeCommit"] = obj{"commitId": strings.Repeat("c", 40)}
			}
		}
		return reply(200, pr)
	}
	switch seg[1] {
	case "iterations":
		if len(seg) == 2 {
			if f.iterations != nil {
				return reply(200, list(f.iterations))
			}
			return reply(200, list([]obj{{"id": 1}, {"id": 2}}))
		}
		return reply(200, obj{"nextSkip": 0, "changeEntries": []obj{
			{"changeTrackingId": 1, "changeType": "edit", "item": obj{"path": "/src/app.go", "objectId": "new-app", "originalObjectId": "old-app"}},
			{"changeTrackingId": 2, "changeType": "add", "item": obj{"path": "/README.md", "objectId": "new-readme"}},
		}})
	case "labels":
		pr["labels"] = append(pr["labels"].([]obj), obj{"name": in["name"]})
		return reply(200, obj{})
	case "reviewers":
		return reply(200, obj{})
	case "statuses":
		return reply(200, obj{"id": 1})
	case "threads":
		if len(seg) == 2 {
			if method == "POST" {
				f.seq++
				in["id"] = f.seq
				c := in["comments"].([]any)[0].(map[string]any)
				c["id"], c["commentType"], c["author"] = 1, "text", person(botID, botAccount, "Paca Bot")
				in["comments"] = []any{c}
				delete(in, "threadContext")
				f.threads[id] = append(f.threads[id], in)
				return reply(200, in)
			}
			return reply(200, list(f.threads[id]))
		}
		for _, t := range f.threads[id] {
			if toString(t["id"]) != seg[2] {
				continue
			}
			if len(seg) == 4 {
				return reply(200, obj{"id": 2})
			}
			if method == "PATCH" {
				t["status"] = in["status"]
			}
			return reply(200, t)
		}
		return missing()
	}
	return missing()
}

func toString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (f *fakeADO) serveHooks(method string, seg []string, in obj) (*plugin.FetchResponse, error) {
	if len(seg) == 3 {
		if method == "POST" {
			f.seq++
			in["id"] = "sub-" + strconv.Itoa(f.seq)
			f.hooks[in["id"].(string)] = in
			return reply(200, in)
		}
		var out []obj
		for _, h := range f.hooks {
			out = append(out, h)
		}
		return reply(200, list(out))
	}
	if _, ok := f.hooks[seg[3]]; !ok {
		return missing()
	}
	if method == "DELETE" {
		delete(f.hooks, seg[3])
		return reply(204, "")
	}
	f.hooks[seg[3]] = in
	return reply(200, in)
}

func seeded() identityRecord {
	return identityRecord{
		ID: fakeIdentity, Host: defaultHost, Org: fakeOrg, UserID: botID, Account: botAccount, Name: "Paca Bot",
		Token: fakeToken, WebhookSecret: fakeSecret, ExpiresAt: time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC),
	}
}

type memStore struct {
	mu         sync.Mutex
	identities map[string]identityRecord
	setups     map[string]setupSession
	seq        int
}

func newMemStore() *memStore {
	return &memStore{identities: map[string]identityRecord{fakeIdentity: seeded()}, setups: map[string]setupSession{}}
}

func (m *memStore) loadIdentity(id string) (identityRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.identities[id]
	if !ok {
		return identityRecord{}, errNoSuchIdentity
	}
	return r, nil
}

func (m *memStore) createIdentity(r identityRecord) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	r.ID = "created-" + strconv.Itoa(m.seq)
	m.identities[r.ID] = r
	return r.ID, nil
}

func (m *memStore) deleteIdentity(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.identities, id)
	return nil
}

func (m *memStore) saveSetup(s setupSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setups[s.State] = s
	return nil
}

func (m *memStore) loadSetup(state string) (setupSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[state]
	if !ok {
		return setupSession{}, errNoSuchSetup
	}
	return s, nil
}

func (m *memStore) claimSetup(state string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[state]
	if !ok || s.Completed {
		return false, nil
	}
	s.Completed = true
	m.setups[state] = s
	return true, nil
}
