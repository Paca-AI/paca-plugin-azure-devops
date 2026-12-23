package main

import (
	"context"
	"net/url"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// Identity setup is a token form: the user names the organization and pastes a
// personal access token scoped to it.

const (
	fieldOrganization = "organization"
	fieldToken        = "token"
	fieldReadToken    = "read_token"
	fieldExpiresOn    = "expires_on"
)

const requiredScopes = "Code (Read & write), Code (Status), Build (Read & execute), Work Items (Read & write), " +
	"Identity (Read) and Security (Manage, used only to read permissions)"

// BeginIdentitySetup implements gp.Provider.
func (p *provider) BeginIdentitySetup(_ context.Context, req gp.BeginSetupRequest) (gp.SetupStep, error) {
	host := strings.ToLower(strings.TrimSpace(req.Host))
	if host != defaultHost {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "unknown host %q: only Azure DevOps Services (%s) is supported", req.Host, defaultHost)
	}
	if req.Scope != gp.SetupShared && req.Scope != gp.SetupAgent {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "scope must be shared or agent")
	}
	state, err := randomHex(24)
	if err != nil {
		return gp.SetupStep{}, gp.Errorf(gp.CodeInternal, "could not generate state")
	}
	if err := p.store.saveSetup(setupSession{
		State: state, Scope: string(req.Scope), AgentID: req.AgentID, Host: host, ExpiresAt: p.now().Add(setupSessionLife),
	}); err != nil {
		return gp.SetupStep{}, gp.Errorf(gp.CodeInternal, "could not start setup")
	}
	return gp.SetupStep{
		Kind:  gp.StepTokenForm,
		State: state,
		Prompt: "In Azure DevOps, create a personal access token for one organization (not \"all accessible organizations\") with: " +
			requiredScopes + ". The token acts as its user, so use a dedicated account. That user needs to be a Project Administrator " +
			"for Paca to create the service hooks.",
		Form: []gp.FormField{
			{Name: fieldOrganization, Label: "Organization", Required: true, Help: "The name in https://dev.azure.com/{organization}"},
			{Name: fieldToken, Label: "Personal access token", Secret: true, Required: true, Help: "Scopes: " + requiredScopes},
			{Name: fieldReadToken, Label: "Read-only token (optional)", Secret: true, Help: "Scope: Code (Read). Used for read-only git access."},
			{Name: fieldExpiresOn, Label: "Token expiry date (optional)", Help: "YYYY-MM-DD. Azure DevOps does not report it, so enter it to be warned in time."},
		},
	}, nil
}

// parseOrganization accepts a name or the organization's URL.
func parseOrganization(in string) (string, bool) {
	s := strings.TrimSpace(in)
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", false
		}
		host := strings.ToLower(u.Hostname())
		switch {
		case host == defaultHost:
			s, _, _ = strings.Cut(strings.Trim(u.Path, "/"), "/")
		case strings.HasSuffix(host, ".visualstudio.com"):
			s = strings.TrimSuffix(host, ".visualstudio.com")
		default:
			return "", false
		}
	}
	return s, orgRe.MatchString(s)
}

type connectionData struct {
	AuthenticatedUser struct {
		ID          string `json:"id"`
		DisplayName string `json:"providerDisplayName"`
		Properties  map[string]struct {
			Value any `json:"$value"`
		} `json:"properties"`
	} `json:"authenticatedUser"`
}

const anonymousUserID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

// whoAmI asks the organization whose token this is.
func whoAmI(api *adoAPI) (id, account, name string, err error) {
	var cd connectionData
	if err := api.call(request{method: "GET", path: "/_apis/connectionData", version: "7.1-preview.1"}, &cd); err != nil {
		return "", "", "", err
	}
	u := cd.AuthenticatedUser
	if u.ID == "" || u.ID == anonymousUserID {
		return "", "", "", gp.Errorf(gp.CodeForbidden, "Azure DevOps does not recognise the token")
	}
	account, _ = u.Properties["Account"].Value.(string)
	if account == "" {
		account = u.DisplayName
	}
	return u.ID, account, u.DisplayName, nil
}

// CompleteIdentitySetup implements gp.Provider.
func (p *provider) CompleteIdentitySetup(_ context.Context, req gp.CompleteSetupRequest) (gp.Identity, error) {
	var none gp.Identity
	token := strings.TrimSpace(req.Params[fieldToken])
	org, ok := parseOrganization(req.Params[fieldOrganization])
	if strings.TrimSpace(req.State) == "" || token == "" {
		return none, gp.Errorf(gp.CodeValidation, "state and token are required")
	}
	if !ok {
		return none, gp.Errorf(gp.CodeValidation, "enter the organization name, as in https://dev.azure.com/{organization}")
	}
	var expires time.Time
	if v := strings.TrimSpace(req.Params[fieldExpiresOn]); v != "" {
		d, err := time.Parse("2006-01-02", v)
		if err != nil {
			return none, gp.Errorf(gp.CodeValidation, "the expiry date must be YYYY-MM-DD")
		}
		expires = d.Add(24*time.Hour - time.Second)
	}
	s, err := p.store.loadSetup(req.State)
	if err != nil || s.Completed || !p.now().Before(s.ExpiresAt) {
		return none, gp.Errorf(gp.CodeForbidden, "unknown or expired setup state")
	}
	id, account, name, err := whoAmI(&adoAPI{org: org, token: token})
	if err != nil {
		if isCode(err, gp.CodeForbidden, gp.CodeNotFound) {
			return none, gp.Errorf(gp.CodeValidation,
				"Azure DevOps rejected the token for the organization %s. Check the organization name, that the token is unexpired and that it was created for this organization", org)
		}
		return none, err
	}
	secret, err := randomHex(32)
	if err != nil {
		return none, gp.Errorf(gp.CodeInternal, "could not generate a webhook secret")
	}
	rec := identityRecord{
		Host: s.Host, Org: org, UserID: id, Account: account, Name: name, Token: token,
		ReadToken: strings.TrimSpace(req.Params[fieldReadToken]), WebhookSecret: secret, ExpiresAt: expires,
	}
	claimed, err := p.store.claimSetup(s.State)
	if err != nil {
		return none, gp.Errorf(gp.CodeInternal, "could not record setup progress")
	}
	if !claimed {
		return none, gp.Errorf(gp.CodeForbidden, "this setup was already completed")
	}
	if rec.ID, err = p.store.createIdentity(rec); err != nil {
		return none, gp.Errorf(gp.CodeInternal, "could not store the Azure DevOps identity")
	}
	return identityOf(rec), nil
}

func identityOf(rec identityRecord) gp.Identity {
	return gp.Identity{
		Ref:         gp.IdentityRef{ID: rec.ID, Handle: rec.Account},
		Host:        rec.Host,
		Kind:        gp.IdentityToken,
		DisplayName: rec.Account + " · " + rec.Org,
		ExpiresAt:   rec.ExpiresAt,
	}
}

// DescribeIdentity implements gp.IdentityDescriber.
func (p *provider) DescribeIdentity(_ context.Context, req gp.DescribeIdentityRequest) (gp.Identity, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return gp.Identity{}, err
	}
	if _, account, _, err := whoAmI(rec.api()); err != nil {
		return gp.Identity{}, err
	} else {
		rec.Account = account
	}
	return identityOf(rec), nil
}

// DeleteIdentity implements gp.IdentityDeleter: forget the tokens locally. The
// token stays valid on Azure DevOps until revoked there.
func (p *provider) DeleteIdentity(_ context.Context, req gp.DeleteIdentityRequest) (gp.Empty, error) {
	if err := p.store.deleteIdentity(req.Identity.ID); err != nil {
		return gp.Empty{}, gp.Errorf(gp.CodeInternal, "could not delete the identity")
	}
	return gp.Empty{}, nil
}
