package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// provider is the Azure DevOps Repos implementation of gitprovider.v1.
type provider struct {
	store store
	now   func() time.Time
}

func newProvider(s store) *provider { return &provider{store: s, now: time.Now} }

// Describe implements gp.Provider. Capabilities left false are things Azure
// DevOps cannot do the way the SPI asks:
//   - labels trigger: service hooks have no "label added to a pull request" event;
//   - assignment trigger and assignees: pull requests have no assignees;
//   - reactions: a like addresses a comment through its pull request and thread,
//     and the request names neither;
//   - issue_list: work items belong to a project, not to a repository;
//   - batch_review: there is no review object, only threads and a vote.
func (p *provider) Describe() gp.Info {
	return gp.Info{
		SPIVersion:  gp.SPIVersion,
		ID:          pluginID,
		DisplayName: "Azure DevOps",
		Icon:        "azure-devops",
		Hosts:       []string{defaultHost},
		Terms:       gp.Terms{ChangeRequest: "Pull request", ChangeRequestPlural: "Pull requests", Repository: "Repository"},
		Capabilities: gp.Capabilities{
			IdentityKinds:   []gp.IdentityKind{gp.IdentityToken},
			CredentialModel: gp.CredentialStatic,
			WebhookScope:    gp.WebhookRepo,
			StatusKind:      gp.StatusCommitStatus,
			Triggers: []gp.TriggerKind{gp.TriggerMention, gp.TriggerReviewRequest, gp.TriggerCIFailure,
				gp.TriggerOwnCRFeedback, gp.TriggerAutoReview},
			MultipleIdentities: true,

			ReviewList:          true,
			ResolveThreads:      true,
			FileRead:            true,
			CodeSearch:          true,
			Labels:              true,
			ReviewerRequests:    true,
			Merge:               true,
			RerunChecks:         true,
			WebhookManagement:   true,
			IdentityDeletion:    true,
			IdentityDescription: true,
			Branches:            true,

			HiddenMarkers:       true,
			ForkChangeRequests:  true,
			DraftChangeRequests: true,
			NestedPaths:         true,
			CIConfigGlobs:       []string{"azure-pipelines*.yml", "**/azure-pipelines*.yml", ".azure-pipelines/**", ".azuredevops/**"},
		},
	}
}

// ── identities ───────────────────────────────────────────────────────────────

func notFoundIdentity() error {
	return gp.Errorf(gp.CodeNotFound, "the Azure DevOps identity does not exist")
}

func (p *provider) loadIdentity(id string) (identityRecord, error) {
	if strings.TrimSpace(id) == "" {
		return identityRecord{}, notFoundIdentity()
	}
	rec, err := p.store.loadIdentity(id)
	switch {
	case err == nil:
		return rec, nil
	case errors.Is(err, errNoSuchIdentity):
		return identityRecord{}, notFoundIdentity()
	case errors.Is(err, errUndecryptable):
		return identityRecord{}, gp.Errorf(gp.CodeInternal,
			"the stored Azure DevOps token cannot be decrypted: restore the ENCRYPTION_KEY it was stored with, or connect again")
	}
	return identityRecord{}, gp.Errorf(gp.CodeInternal, "could not load the Azure DevOps identity")
}

func (p *provider) repoFor(t gp.Target) (repoAPI, error) {
	path, ok := splitFullPath(t.Repo.FullPath)
	if !ok {
		return repoAPI{}, gp.Errorf(gp.CodeValidation, "repository must be organization/project/repository")
	}
	rec, err := p.loadIdentity(t.Identity.ID)
	if err != nil {
		return repoAPI{}, err
	}
	if t.Repo.Host != "" && !strings.EqualFold(t.Repo.Host, rec.Host) {
		return repoAPI{}, gp.Errorf(gp.CodeValidation, "the repository is on %s but the identity belongs to %s", t.Repo.Host, rec.Host)
	}
	if !strings.EqualFold(path.Org, rec.Org) {
		return repoAPI{}, gp.Errorf(gp.CodeForbidden, "the connection is for the organization %s, not %s", rec.Org, path.Org)
	}
	id := path.Repo
	if guidRe.MatchString(t.Repo.ExternalID) {
		id = t.Repo.ExternalID // survives a rename
	}
	return repoAPI{adoAPI: rec.api(), rec: rec, path: path, base: "/" + seg(path.Project) + "/_apis/git/repositories/" + seg(id)}, nil
}

// ── repositories ─────────────────────────────────────────────────────────────

func repoRefOf(path repoPath, g adoRepo) gp.RepoRef {
	ref, _ := json.Marshal(repoProviderRef{ProjectID: g.Project.ID})
	return gp.RepoRef{
		Host: defaultHost, FullPath: path.String(), ExternalID: g.ID, DefaultBranch: stripRef(g.DefaultBranch),
		CloneURL: cloneURL(path, g.Project.ID, g.ID), ProviderRef: ref,
	}
}

func repositoryOf(org string, g adoRepo) gp.Repository {
	return gp.Repository{Ref: repoRefOf(g.path(org), g), Private: g.Project.Visibility != "public"}
}

// ListRepositories implements gp.Provider. Azure DevOps returns all of an
// organization's repositories at once, so they are filtered, sorted and paged
// here; the cursor is an offset.
func (p *provider) ListRepositories(_ context.Context, req gp.ListReposRequest) (gp.RepositoryPage, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return gp.RepositoryPage{}, err
	}
	offset, err := cursorOffset(req.Cursor)
	if err != nil {
		return gp.RepositoryPage{}, err
	}
	var out struct {
		Value []adoRepo `json:"value"`
	}
	if err := rec.api().get("/_apis/git/repositories", &out); err != nil {
		return gp.RepositoryPage{}, err
	}
	query := strings.ToLower(strings.TrimSpace(req.Query))
	var all []gp.Repository
	for _, g := range out.Value {
		if !g.IsDisabled && strings.Contains(strings.ToLower(g.path(rec.Org).String()), query) {
			all = append(all, repositoryOf(rec.Org, g))
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Ref.FullPath < all[j].Ref.FullPath })
	size := req.PageSize
	if size <= 0 || size > 100 {
		size = 30
	}
	items, next := slicePage(all, offset, size)
	return gp.RepositoryPage{Items: items, NextCursor: next}, nil
}

func cursorOffset(c string) (int, error) {
	if c == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(c)
	if err != nil || n < 0 {
		return 0, gp.Errorf(gp.CodeValidation, "invalid cursor")
	}
	return n, nil
}

func slicePage[T any](all []T, offset, size int) ([]T, string) {
	if offset >= len(all) {
		return []T{}, ""
	}
	if end := offset + size; end < len(all) {
		return all[offset:end], strconv.Itoa(end)
	}
	return all[offset:], ""
}

// parseRepoInput accepts organization/project/repository and the HTTPS and SSH
// addresses Azure DevOps hands out, including pull request pages and the old
// {organization}.visualstudio.com form. organization/_git/repository means the
// repository in the project of the same name.
func parseRepoInput(in string) (repoPath, error) {
	bad := gp.Errorf(gp.CodeNotFound, "not an Azure DevOps repository: use organization/project/repository or its URL")
	s := strings.TrimSpace(in)
	if s == "" {
		return repoPath{}, gp.Errorf(gp.CodeValidation, "a repository is required")
	}
	var parts []string
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil {
			return repoPath{}, bad
		}
		host := strings.ToLower(u.Hostname())
		parts = strings.Split(strings.Trim(u.Path, "/"), "/")
		switch {
		case host == defaultHost:
		case host == "ssh.dev.azure.com" && len(parts) > 0 && parts[0] == "v3":
			parts = parts[1:]
		case strings.HasSuffix(host, ".visualstudio.com"):
			if len(parts) > 0 && strings.EqualFold(parts[0], "DefaultCollection") {
				parts = parts[1:]
			}
			parts = append([]string{strings.TrimSuffix(host, ".visualstudio.com")}, parts...)
		default:
			return repoPath{}, gp.Errorf(gp.CodeValidation, "the URL does not point at Azure DevOps Services")
		}
	case strings.HasPrefix(s, "git@ssh.dev.azure.com:v3/"):
		parts = strings.Split(strings.TrimPrefix(s, "git@ssh.dev.azure.com:v3/"), "/")
		for i, v := range parts {
			if d, err := url.PathUnescape(v); err == nil {
				parts[i] = d
			}
		}
	default:
		parts = strings.Split(strings.Trim(s, "/"), "/")
	}
	for i, v := range parts {
		if v != "_git" {
			continue
		}
		if i+1 >= len(parts) {
			return repoPath{}, bad
		}
		if i == 1 { // org/_git/repo
			parts = []string{parts[0], parts[i+1], parts[i+1]}
		} else {
			parts = append(parts[:i:i], parts[i+1])
		}
		break
	}
	path, ok := splitFullPath(strings.Join(parts, "/"))
	if !ok {
		return repoPath{}, bad
	}
	return path, nil
}

// ResolveRepository implements gp.Provider: the first candidate connected to
// the repository's organization that can see it wins.
func (p *provider) ResolveRepository(_ context.Context, req gp.ResolveRepoRequest) (gp.ResolvedRepository, error) {
	var none gp.ResolvedRepository
	path, err := parseRepoInput(req.PathOrURL)
	if err != nil {
		return none, err
	}
	if len(req.Candidates) == 0 {
		return none, gp.Errorf(gp.CodeForbidden, "no Azure DevOps identity is available to look this repository up")
	}
	var last error
	var others []string
	for _, c := range req.Candidates {
		rec, err := p.loadIdentity(c.ID)
		if err != nil {
			if isCode(err, gp.CodeNotFound) {
				last = err
				continue
			}
			return none, err
		}
		if !strings.EqualFold(rec.Org, path.Org) {
			others = append(others, rec.Org)
			continue
		}
		var g adoRepo
		err = rec.api().get("/"+seg(path.Project)+"/_apis/git/repositories/"+seg(path.Repo), &g)
		if isCode(err, gp.CodeNotFound, gp.CodeForbidden) {
			last = err
			continue
		}
		if err != nil {
			return none, err
		}
		if g.IsDisabled {
			return none, gp.Errorf(gp.CodeForbidden, "the repository %s is disabled in Azure DevOps", path)
		}
		return gp.ResolvedRepository{
			Repository: repositoryOf(rec.Org, g),
			Identity:   gp.IdentityRef{ID: rec.ID, Handle: rec.Account},
		}, nil
	}
	if isCode(last, gp.CodeForbidden) {
		return none, last
	}
	if last == nil && len(others) > 0 {
		return none, gp.Errorf(gp.CodeForbidden, "no connection is for the organization %s (connected: %s): add one with a token of that organization", path.Org, strings.Join(others, ", "))
	}
	return none, gp.Errorf(gp.CodeNotFound, "no identity can see %s", path)
}

// MintCredential implements gp.Provider. A personal access token cannot be
// narrowed, so the credential is the stored token: the read-only one for read
// access when the identity has one.
func (p *provider) MintCredential(_ context.Context, req gp.MintRequest) (gp.Credential, error) {
	if req.Access != gp.AccessRead && req.Access != gp.AccessWrite {
		return gp.Credential{}, gp.Errorf(gp.CodeValidation, "access must be read or write")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return gp.Credential{}, err
	}
	if _, err := r.info(); err != nil {
		return gp.Credential{}, err
	}
	secret := r.rec.Token
	if req.Access == gp.AccessRead && r.rec.ReadToken != "" {
		secret = r.rec.ReadToken
	}
	return gp.Credential{Username: credUsername, Secret: secret, ExpiresAt: r.rec.ExpiresAt}, nil
}
