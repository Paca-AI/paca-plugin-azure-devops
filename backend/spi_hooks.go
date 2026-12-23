package main

import (
	"context"
	"net/url"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// Service hooks are one subscription per event type. Pull request updates get
// one per notification type, each sending a header that names it, because the
// payload does not say what changed. Builds cannot be filtered by repository,
// so one build subscription serves all linked repositories of a project.

type hookSpec struct {
	event        string
	version      string
	notification string
}

var repoHooks = []hookSpec{
	{event: "git.push", version: "2.0"},
	{event: "git.pullrequest.created", version: "2.0"},
	{event: "git.pullrequest.updated", version: "2.0", notification: "PushNotification"},
	{event: "git.pullrequest.updated", version: "2.0", notification: "ReviewersUpdateNotification"},
	{event: "git.pullrequest.updated", version: "2.0", notification: "ReviewerVoteNotification"},
	{event: "git.pullrequest.updated", version: "2.0", notification: "StatusUpdateNotification"},
	{event: "ms.vss-code.git-pullrequest-comment-event", version: "2.0"},
}

var buildHook = hookSpec{event: "build.complete", version: "2.0"}

type subscription struct {
	ID              string            `json:"id,omitempty"`
	PublisherID     string            `json:"publisherId"`
	EventType       string            `json:"eventType"`
	ResourceVersion string            `json:"resourceVersion"`
	ConsumerID      string            `json:"consumerId"`
	ConsumerAction  string            `json:"consumerActionId"`
	PublisherInputs map[string]string `json:"publisherInputs"`
	ConsumerInputs  map[string]string `json:"consumerInputs"`
	Status          string            `json:"status,omitempty"`
}

func (s subscription) url() string        { return s.ConsumerInputs["url"] }
func (s subscription) projectID() string  { return s.PublisherInputs["projectId"] }
func (s subscription) repository() string { return s.PublisherInputs["repository"] }

func (s subscription) is(spec hookSpec, hookURL, projectID, repoID string) bool {
	return s.PublisherID == "tfs" && s.EventType == spec.event && s.url() == hookURL &&
		strings.EqualFold(s.projectID(), projectID) && strings.EqualFold(s.repository(), repoID) &&
		s.PublisherInputs["notificationType"] == spec.notification
}

const hookPermission = "the token's user must be a Project Administrator of the project (it needs Edit subscriptions)"

func hookError(err error) error {
	if isCode(err, gp.CodeForbidden) {
		return gp.Errorf(gp.CodeForbidden, "Azure DevOps refused to manage service hooks: %s", hookPermission)
	}
	return err
}

func listHooks(api *adoAPI) ([]subscription, error) {
	var out struct {
		Value []subscription `json:"value"`
	}
	err := api.get("/_apis/hooks/subscriptions?consumerId=webHooks", &out)
	return out.Value, hookError(err)
}

// EnsureWebhook implements gp.WebhookManager. An existing subscription for the
// same URL is replaced, so its secret is current and it is enabled again.
func (p *provider) EnsureWebhook(_ context.Context, req gp.EnsureWebhookRequest) (gp.WebhookRef, error) {
	var none gp.WebhookRef
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return none, gp.Errorf(gp.CodeValidation, "Azure DevOps service hooks need an https URL: set Paca's PUBLIC_URL to https")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	g, err := r.info()
	if err != nil {
		return none, err
	}
	existing, err := listHooks(r.adoAPI)
	if err != nil {
		return none, err
	}
	var ids []string
	for i, spec := range append(append([]hookSpec{}, repoHooks...), buildHook) {
		repoID := g.ID
		isBuild := i == len(repoHooks)
		if isBuild {
			repoID = ""
		}
		want := subscription{
			PublisherID: "tfs", EventType: spec.event, ResourceVersion: spec.version,
			ConsumerID: "webHooks", ConsumerAction: "httpRequest",
			PublisherInputs: map[string]string{"projectId": g.Project.ID},
			ConsumerInputs: map[string]string{
				"url": u.String(), "basicAuthUsername": hookUsername, "basicAuthPassword": r.rec.WebhookSecret,
				"messagesToSend": "text", "detailedMessagesToSend": "none",
			},
			Status: "enabled",
		}
		if repoID != "" {
			want.PublisherInputs["repository"] = repoID
		}
		if spec.notification != "" {
			want.PublisherInputs["notificationType"] = spec.notification
			want.ConsumerInputs["httpHeaders"] = notificationHeader + ":" + spec.notification
		}
		method, path := "POST", "/_apis/hooks/subscriptions"
		for _, s := range existing {
			if s.is(spec, u.String(), g.Project.ID, repoID) {
				method, path, want.ID = "PUT", path+"/"+seg(s.ID), s.ID
				break
			}
		}
		var made subscription
		if err := r.call(request{method: method, path: path, body: want}, &made); err != nil {
			// Builds are optional: a project without Pipelines still gets the rest.
			if isBuild && !isCode(err, gp.CodeTransient, gp.CodeRateLimited) {
				break
			}
			return none, hookError(err)
		}
		if made.ID == "" {
			return none, gp.Errorf(gp.CodeInternal, "Azure DevOps returned no subscription id")
		}
		if !isBuild {
			ids = append(ids, made.ID)
		}
	}
	return gp.WebhookRef{ID: strings.Join(ids, ",")}, nil
}

// RemoveWebhook implements gp.WebhookManager. Subscriptions already gone are
// not an error. The project's build subscription goes with the last repository
// hooked to the same URL.
func (p *provider) RemoveWebhook(_ context.Context, req gp.RemoveWebhookRequest) (gp.Empty, error) {
	var none gp.Empty
	ids := map[string]bool{}
	for _, id := range strings.Split(req.Webhook.ID, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return none, gp.Errorf(gp.CodeValidation, "webhook id is required")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	existing, err := listHooks(r.adoAPI)
	if err != nil {
		return none, err
	}
	remove := func(id string) error {
		err := r.call(request{method: "DELETE", path: "/_apis/hooks/subscriptions/" + seg(id)}, nil)
		if isCode(err, gp.CodeNotFound) {
			return nil
		}
		return hookError(err)
	}
	type scope struct{ url, project string }
	removed := map[scope]bool{}
	for _, s := range existing {
		if ids[s.ID] {
			if err := remove(s.ID); err != nil {
				return none, err
			}
			removed[scope{s.url(), s.projectID()}] = true
		}
	}
	for sc := range removed {
		var builds []string
		inUse := false
		for _, s := range existing {
			if ids[s.ID] || s.url() != sc.url || s.projectID() != sc.project {
				continue
			}
			if s.EventType == buildHook.event {
				builds = append(builds, s.ID)
			} else if s.repository() != "" {
				inUse = true
			}
		}
		if !inUse {
			for _, id := range builds {
				if err := remove(id); err != nil {
					return none, err
				}
			}
		}
	}
	return none, nil
}
