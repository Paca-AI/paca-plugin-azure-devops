package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// Azure DevOps has no "what may this user do here" call. The answer is computed
// from the Git Repositories security namespace: the access control entries of
// the user and of every group it is in, at the repository, then its project,
// then the organization. At each level a deny beats an allow, and the nearest
// level that decides a permission wins.

const gitNamespace = "2e9eb7ed-3c0a-47d4-87c1-0ffdd275fd87"

const (
	bitAdminister            = 1
	bitRead                  = 2
	bitContribute            = 4
	bitEditPolicies          = 2048
	bitManagePermissions     = 8192
	bitPullRequestContribute = 16384
)

func permissionOf(allowed int) gp.Permission {
	switch {
	case allowed&bitRead == 0:
		return gp.PermissionNone
	case allowed&(bitAdminister|bitManagePermissions) != 0:
		return gp.PermissionAdmin
	case allowed&bitContribute != 0 && allowed&bitEditPolicies != 0:
		return gp.PermissionMaintain
	case allowed&bitContribute != 0:
		return gp.PermissionWrite
	case allowed&bitPullRequestContribute != 0:
		return gp.PermissionTriage
	}
	return gp.PermissionRead
}

// descriptor decodes an identity descriptor given as a string or an object.
type descriptor string

func (d *descriptor) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*d = descriptor(s)
		return nil
	}
	var o struct {
		Type string `json:"identityType"`
		ID   string `json:"identifier"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	*d = descriptor(o.Type + ";" + o.ID)
	return nil
}

type adoIdentity struct {
	ID          string       `json:"id"`
	Descriptor  descriptor   `json:"descriptor"`
	DisplayName string       `json:"providerDisplayName"`
	MemberOf    []descriptor `json:"memberOf"`
	Properties  map[string]struct {
		Value any `json:"$value"`
	} `json:"properties"`
}

func (i adoIdentity) property(name string) string {
	s, _ := i.Properties[name].Value.(string)
	return s
}

// findIdentity looks a sign-in name up; ok is false for one the organization
// does not know.
func findIdentity(api *adoAPI, login string) (adoIdentity, bool, error) {
	var out struct {
		Value []adoIdentity `json:"value"`
	}
	q := url.Values{"searchFilter": {"General"}, "filterValue": {login}, "queryMembership": {"expandedUp"}}
	if err := api.call(request{method: "GET", host: vsspsHost, path: "/_apis/identities?" + q.Encode()}, &out); err != nil {
		return adoIdentity{}, false, err
	}
	// The search is fuzzy: only an exact name is the person.
	for _, i := range out.Value {
		if strings.EqualFold(i.property("Account"), login) || strings.EqualFold(i.property("Mail"), login) || strings.EqualFold(i.ID, login) {
			return i, true, nil
		}
	}
	return adoIdentity{}, false, nil
}

type accessList struct {
	Value []struct {
		Token string `json:"token"`
		Aces  map[string]struct {
			Allow int `json:"allow"`
			Deny  int `json:"deny"`
		} `json:"acesDictionary"`
	} `json:"value"`
}

// GetActorPermission implements gp.Provider. A login the organization does not
// know has no access; that is an answer, not an error. A token that may not
// read permissions is an error: access is never assumed.
func (p *provider) GetActorPermission(_ context.Context, req gp.ActorPermissionRequest) (gp.Permission, error) {
	login := strings.TrimSpace(req.Login)
	if login == "" {
		return gp.PermissionNone, gp.Errorf(gp.CodeValidation, "login is required")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return gp.PermissionNone, err
	}
	g, err := r.info()
	if err != nil {
		return gp.PermissionNone, err
	}
	who, ok, err := findIdentity(r.adoAPI, login)
	if err != nil || !ok || who.Descriptor == "" {
		return gp.PermissionNone, err
	}
	descriptors := []string{string(who.Descriptor)}
	for _, m := range who.MemberOf {
		descriptors = append(descriptors, string(m))
	}
	allowed, decided := 0, 0
	for _, token := range []string{"repoV2/" + g.Project.ID + "/" + g.ID, "repoV2/" + g.Project.ID, "repoV2/"} {
		q := url.Values{"token": {token}, "descriptors": {strings.Join(descriptors, ",")}, "includeExtendedInfo": {"false"}}
		var out accessList
		if err := r.get("/_apis/accesscontrollists/"+gitNamespace+"?"+q.Encode(), &out); err != nil {
			return gp.PermissionNone, err
		}
		allow, deny := 0, 0
		for _, l := range out.Value {
			if !strings.EqualFold(strings.TrimSuffix(l.Token, "/"), strings.TrimSuffix(token, "/")) {
				continue
			}
			for _, ace := range l.Aces {
				allow |= ace.Allow
				deny |= ace.Deny
			}
		}
		allowed |= allow &^ deny &^ decided
		decided |= allow | deny
	}
	return permissionOf(allowed), nil
}

const (
	policyMinReviewers      = "fa4e907d-c16b-4a4c-9dfa-4906e5d171dd"
	policyRequiredReviewers = "fd2167ab-b0be-447a-8ec8-39368250530e"
	policyBuild             = "0609b952-1397-4640-95ec-e00a01b2c241"
	policyStatus            = "cbdc66da-9728-4af8-aada-9a5a32e4a226"
)

// GetBranchProtection implements gp.Provider from the branch policies that
// apply to the branch. Any enabled policy blocks direct pushes.
func (p *provider) GetBranchProtection(_ context.Context, req gp.BranchProtectionRequest) (gp.BranchProtection, error) {
	var none gp.BranchProtection
	if strings.TrimSpace(req.Branch) == "" {
		return none, gp.Errorf(gp.CodeValidation, "branch is required")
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
		Value []struct {
			Enabled  bool `json:"isEnabled"`
			Blocking bool `json:"isBlocking"`
			Deleted  bool `json:"isDeleted"`
			Type     struct {
				ID string `json:"id"`
			} `json:"type"`
		} `json:"value"`
	}
	q := url.Values{"repositoryId": {g.ID}, "refName": {"refs/heads/" + stripRef(req.Branch)}}
	err = r.call(request{method: "GET", path: r.project() + "/_apis/git/policy/configurations?" + q.Encode(), version: "5.0-preview.1"}, &out)
	if err != nil {
		return none, err
	}
	prot := none
	for _, c := range out.Value {
		if !c.Enabled || c.Deleted || !c.Blocking {
			continue
		}
		prot.Protected = true
		switch c.Type.ID {
		case policyMinReviewers, policyRequiredReviewers:
			prot.RequiresReview = true
		case policyBuild, policyStatus:
			prot.RequiresStatusChecks = true
		}
	}
	return prot, nil
}
